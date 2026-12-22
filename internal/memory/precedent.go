package memory

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pathglob"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	reviewDirName     = ".review"
	precedentsSubdir  = "precedents"
	candidatesSubdir  = "candidates"
	repoWideScopeGlob = "**"
)

var (
	// ErrInvalidID indicates a Precedent ID failed safe identifier validation.
	ErrInvalidID = errors.New("invalid precedent id")
	// ErrInvalidFrontmatter indicates missing or malformed Precedent YAML frontmatter.
	ErrInvalidFrontmatter = errors.New("invalid precedent frontmatter")
	// ErrPrecedentExists indicates an accepted Precedent with the same ID already exists.
	ErrPrecedentExists = errors.New("precedent already exists")
	// ErrCandidateNotFound indicates the requested candidate draft does not exist.
	ErrCandidateNotFound = errors.New("candidate precedent not found")
)

var validIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Precedent represents a scoped rule or exemption stored in .review/precedents/
// or drafted as a candidate in .review/candidates/.
type Precedent struct {
	ID        string                 `json:"id"`
	Kind      protocol.PrecedentKind `json:"kind"`
	Scope     []string               `json:"scope"`
	Source    string                 `json:"source"`
	CreatedAt string                 `json:"created_at"`
	Body      string                 `json:"body"`
	FilePath  string                 `json:"file_path"`
	Orphan    bool                   `json:"orphan"`
}

type precedentFrontmatter struct {
	ID        string                 `yaml:"id"`
	Kind      protocol.PrecedentKind `yaml:"kind"`
	Scope     []string               `yaml:"scope"`
	Source    string                 `yaml:"source"`
	CreatedAt string                 `yaml:"created_at"`
}

// ValidateID checks that id matches [a-z0-9][a-z0-9_-]* to prevent path traversal.
func ValidateID(id string) error {
	if !validIDPattern.MatchString(id) {
		return fmt.Errorf("%w %q: must match ^[a-z0-9][a-z0-9_-]*$", ErrInvalidID, id)
	}
	return nil
}

// ParsePrecedent parses and strictly validates a Precedent markdown file with YAML frontmatter.
func ParsePrecedent(data []byte, filePath string) (Precedent, error) {
	fmRaw, body, err := splitFrontmatter(string(data))
	if err != nil {
		return Precedent{}, fmt.Errorf("%s: %w", filePath, err)
	}

	var fm precedentFrontmatter
	dec := yaml.NewDecoder(strings.NewReader(fmRaw))
	dec.KnownFields(true)
	if err := dec.Decode(&fm); err != nil {
		return Precedent{}, fmt.Errorf("%s: %w: %w", filePath, ErrInvalidFrontmatter, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Precedent{}, fmt.Errorf("%s: %w: unexpected trailing YAML document", filePath, ErrInvalidFrontmatter)
	}

	p := Precedent{
		ID:        strings.TrimSpace(fm.ID),
		Kind:      fm.Kind,
		Scope:     normalizeScopes(fm.Scope),
		Source:    strings.TrimSpace(fm.Source),
		CreatedAt: strings.TrimSpace(fm.CreatedAt),
		Body:      strings.TrimSpace(body),
		FilePath:  filePath,
	}
	if err := validatePrecedent(&p); err != nil {
		return Precedent{}, fmt.Errorf("%s: %w", filePath, err)
	}
	return p, nil
}

// FormatPrecedent validates p and encodes it as Markdown with strict YAML frontmatter.
func FormatPrecedent(p *Precedent) ([]byte, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: nil precedent", ErrInvalidFrontmatter)
	}
	normalized := *p
	normalized.ID = strings.TrimSpace(normalized.ID)
	normalized.Scope = normalizeScopes(normalized.Scope)
	normalized.Source = strings.TrimSpace(normalized.Source)
	normalized.CreatedAt = strings.TrimSpace(normalized.CreatedAt)
	normalized.Body = strings.TrimSpace(normalized.Body)

	if err := validatePrecedent(&normalized); err != nil {
		return nil, err
	}

	fm := precedentFrontmatter{
		ID:        normalized.ID,
		Kind:      normalized.Kind,
		Scope:     normalized.Scope,
		Source:    normalized.Source,
		CreatedAt: normalized.CreatedAt,
	}
	var buf bytes.Buffer
	buf.WriteString("---\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&fm); err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("encode precedent frontmatter: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("close precedent yaml encoder: %w", err)
	}
	buf.WriteString("---\n")
	if normalized.Body != "" {
		buf.WriteByte('\n')
		buf.WriteString(normalized.Body)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// LoadPrecedents reads only accepted Precedents from <repoRoot>/.review/precedents/*.md,
// strictly ignoring .review/candidates/. It flags any Precedent whose scope static
// prefixes are all missing from repoRoot as Orphan and emits orphan_precedent_scope warnings.
func LoadPrecedents(repoRoot string) ([]Precedent, []protocol.Warning, error) {
	dir := filepath.Join(filepath.Clean(repoRoot), reviewDirName, precedentsSubdir)
	precedents, err := loadPrecedentsFromDir(dir)
	if err != nil {
		return nil, nil, err
	}

	warnings := make([]protocol.Warning, 0)
	root := filepath.Clean(repoRoot)
	for i := range precedents {
		if hasExistingStaticPrefix(root, precedents[i].Scope) {
			continue
		}
		precedents[i].Orphan = true
		warnings = append(warnings, protocol.Warning{
			Code: protocol.WarningOrphanPrecedentScope,
			Message: fmt.Sprintf("precedent %q scope paths do not exist in workspace: %s",
				precedents[i].ID, strings.Join(precedents[i].Scope, ", ")),
		})
	}
	return precedents, warnings, nil
}

// LoadCandidates reads drafted candidate Precedents from <repoRoot>/.review/candidates/*.md.
func LoadCandidates(repoRoot string) ([]Precedent, error) {
	dir := filepath.Join(filepath.Clean(repoRoot), reviewDirName, candidatesSubdir)
	return loadPrecedentsFromDir(dir)
}

// MatchPrecedents returns deduplicated Precedents where at least one changedFile
// matches at least one pattern in the Precedent's scope via pathglob.Match.
func MatchPrecedents(precedents []Precedent, changedFiles []string) []Precedent {
	matched := make([]Precedent, 0)
	if len(precedents) == 0 || len(changedFiles) == 0 {
		return matched
	}

	seen := make(map[string]bool, len(precedents))
	for i := range precedents {
		if seen[precedents[i].ID] {
			continue
		}
		if matchesAnyFile(precedents[i].Scope, changedFiles) {
			seen[precedents[i].ID] = true
			matched = append(matched, precedents[i])
		}
	}
	return matched
}

// DraftCandidate ensures .review/.gitignore exists and atomically writes p to
// <repoRoot>/.review/candidates/<id>.md.
func DraftCandidate(repoRoot string, p Precedent) (string, error) { //nolint:gocritic // value param matches requested public API signature
	root := filepath.Clean(repoRoot)
	if err := config.EnsureLocalGitignore(root); err != nil {
		return "", err
	}
	if err := ValidateID(strings.TrimSpace(p.ID)); err != nil {
		return "", err
	}
	if strings.TrimSpace(p.CreatedAt) == "" {
		p.CreatedAt = time.Now().UTC().Format(time.DateOnly)
	}

	data, err := FormatPrecedent(&p)
	if err != nil {
		return "", err
	}

	candDir := filepath.Join(root, reviewDirName, candidatesSubdir)
	if err := os.MkdirAll(candDir, 0o750); err != nil {
		return "", fmt.Errorf("create candidates dir %s: %w", candDir, err)
	}

	destPath := filepath.Join(candDir, strings.TrimSpace(p.ID)+".md")
	if err := writeFileAtomic(destPath, data); err != nil {
		return "", err
	}
	return destPath, nil
}

// AcceptCandidate validates candidate id, checks ID uniqueness against accepted
// Precedents, applies optional kind/scope overrides, and atomically promotes the
// candidate into <repoRoot>/.review/precedents/<id>.md.
func AcceptCandidate(repoRoot, id string, overrideKind protocol.PrecedentKind, overrideScope []string) (Precedent, error) {
	if err := ValidateID(id); err != nil {
		return Precedent{}, err
	}

	root := filepath.Clean(repoRoot)
	if err := config.EnsureLocalGitignore(root); err != nil {
		return Precedent{}, err
	}

	candPath := filepath.Clean(filepath.Join(root, reviewDirName, candidatesSubdir, id+".md"))
	raw, err := os.ReadFile(candPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Precedent{}, fmt.Errorf("%w: %s", ErrCandidateNotFound, id)
		}
		return Precedent{}, fmt.Errorf("read candidate %s: %w", candPath, err)
	}

	cand, err := ParsePrecedent(raw, candPath)
	if err != nil {
		return Precedent{}, err
	}
	if overrideKind != "" {
		cand.Kind = overrideKind
	}
	if len(overrideScope) > 0 {
		cand.Scope = normalizeScopes(overrideScope)
	}

	precDir := filepath.Join(root, reviewDirName, precedentsSubdir)
	destPath := filepath.Join(precDir, id+".md")
	if uniqErr := ensurePrecedentIDUnique(precDir, id, cand.ID, destPath); uniqErr != nil {
		return Precedent{}, uniqErr
	}

	data, err := FormatPrecedent(&cand)
	if err != nil {
		return Precedent{}, err
	}
	if err := os.MkdirAll(precDir, 0o750); err != nil {
		return Precedent{}, fmt.Errorf("create precedents dir %s: %w", precDir, err)
	}
	if err := writeFileAtomic(destPath, data); err != nil {
		return Precedent{}, err
	}
	if err := os.Remove(candPath); err != nil {
		return Precedent{}, fmt.Errorf("remove accepted candidate %s: %w", candPath, err)
	}

	cand.FilePath = destPath
	cand.Orphan = !hasExistingStaticPrefix(root, cand.Scope)
	return cand, nil
}

// RejectCandidate removes <repoRoot>/.review/candidates/<id>.md after validating id.
func RejectCandidate(repoRoot, id string) error {
	if err := ValidateID(id); err != nil {
		return err
	}

	candPath := filepath.Clean(filepath.Join(filepath.Clean(repoRoot), reviewDirName, candidatesSubdir, id+".md"))
	if err := os.Remove(candPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrCandidateNotFound, id)
		}
		return fmt.Errorf("remove candidate %s: %w", candPath, err)
	}
	return nil
}

// SuggestScope derives a directory glob (<dir>/**) for a nested file path,
// or "**" for repository-root or empty paths.
func SuggestScope(filePath string) string {
	s := strings.ReplaceAll(filePath, "\\", "/")
	s = strings.TrimSpace(s)
	if s == "" {
		return repoWideScopeGlob
	}
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return repoWideScopeGlob
	}
	dir := path.Dir(cleaned)
	if dir == "." || dir == "" || dir == "/" {
		return repoWideScopeGlob
	}
	return dir + "/**"
}

// IsRepoWide reports whether scope contains the repository-wide "**" glob.
func IsRepoWide(scope []string) bool {
	for _, pat := range scope {
		cleaned := strings.TrimSpace(strings.ReplaceAll(pat, "\\", "/"))
		cleaned = strings.TrimPrefix(cleaned, "./")
		cleaned = strings.TrimPrefix(cleaned, "/")
		if cleaned == repoWideScopeGlob {
			return true
		}
	}
	return false
}

// PromotionHint returns guidance recommending promotion into canonical docs
// when a Precedent uses a repo-wide "**" scope, or "" otherwise.
func PromotionHint(p *Precedent) string {
	if p == nil || !IsRepoWide(p.Scope) {
		return ""
	}
	return fmt.Sprintf(
		"precedent %q uses repo-wide scope %q; consider promoting it into GLOSSARY.md, CODING_STANDARDS.md, or docs/adr/ and removing .review/precedents/%s.md once promoted",
		p.ID, repoWideScopeGlob, p.ID,
	)
}

func loadPrecedentsFromDir(dir string) ([]Precedent, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make([]Precedent, 0), nil
		}
		return nil, fmt.Errorf("read directory %s: %w", dir, err)
	}

	out := make([]Precedent, 0, len(entries))
	seenIDs := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		fullPath := filepath.Clean(filepath.Join(dir, entry.Name()))
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", fullPath, err)
		}
		p, err := ParsePrecedent(raw, fullPath)
		if err != nil {
			return nil, err
		}
		if prev, dup := seenIDs[p.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate id %q in %s and %s", ErrPrecedentExists, p.ID, prev, fullPath)
		}
		seenIDs[p.ID] = fullPath
		out = append(out, p)
	}

	slices.SortFunc(out, func(a, b Precedent) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

func ensurePrecedentIDUnique(precDir, fileID, frontmatterID, destPath string) error {
	if _, err := os.Stat(destPath); err == nil {
		return fmt.Errorf("%w: %s", ErrPrecedentExists, fileID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", destPath, err)
	}

	existing, err := loadPrecedentsFromDir(precDir)
	if err != nil {
		return err
	}
	for i := range existing {
		if existing[i].ID == fileID || existing[i].ID == frontmatterID {
			return fmt.Errorf("%w: %s", ErrPrecedentExists, existing[i].ID)
		}
	}
	return nil
}

func splitFrontmatter(content string) (fm, body string, err error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) < 3 || lines[0] != "---" {
		return "", "", fmt.Errorf("%w: missing opening YAML frontmatter delimiter", ErrInvalidFrontmatter)
	}

	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			closeIdx = i
			break
		}
	}
	if closeIdx == -1 {
		return "", "", fmt.Errorf("%w: missing closing YAML frontmatter delimiter", ErrInvalidFrontmatter)
	}

	fmText := strings.Join(lines[1:closeIdx], "\n")
	if strings.TrimSpace(fmText) == "" {
		return "", "", fmt.Errorf("%w: empty YAML frontmatter", ErrInvalidFrontmatter)
	}

	bodyText := ""
	if closeIdx+1 < len(lines) {
		bodyText = strings.Join(lines[closeIdx+1:], "\n")
	}
	return fmText, bodyText, nil
}

func validatePrecedent(p *Precedent) error {
	if err := ValidateID(p.ID); err != nil {
		return err
	}
	if !p.Kind.Valid() {
		return fmt.Errorf("%w: invalid kind %q (must be rule or exemption)", ErrInvalidFrontmatter, p.Kind)
	}
	if len(p.Scope) == 0 {
		return fmt.Errorf("%w: scope must be a non-empty list", ErrInvalidFrontmatter)
	}
	for _, pat := range p.Scope {
		if pat == "" {
			return fmt.Errorf("%w: scope contains an empty pattern", ErrInvalidFrontmatter)
		}
		if _, err := pathglob.Match(pat, "probe"); err != nil {
			return fmt.Errorf("%w: invalid scope glob %q: %w", ErrInvalidFrontmatter, pat, err)
		}
	}
	if p.Source == "" {
		return fmt.Errorf("%w: source is required", ErrInvalidFrontmatter)
	}
	if !isValidCreatedAt(p.CreatedAt) {
		return fmt.Errorf("%w: invalid created_at %q (expected YYYY-MM-DD or RFC3339)", ErrInvalidFrontmatter, p.CreatedAt)
	}
	return nil
}

func isValidCreatedAt(value string) bool {
	if value == "" {
		return false
	}
	for _, layout := range []string{time.DateOnly, time.RFC3339, time.RFC3339Nano} {
		if _, err := time.Parse(layout, value); err == nil {
			return true
		}
	}
	return false
}

func normalizeScopes(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		out = append(out, strings.TrimSpace(entry))
	}
	return out
}

func matchesAnyFile(scope, changedFiles []string) bool {
	for _, file := range changedFiles {
		for _, pat := range scope {
			ok, err := pathglob.Match(pat, file)
			if err == nil && ok {
				return true
			}
		}
	}
	return false
}

func hasExistingStaticPrefix(repoRoot string, scope []string) bool {
	for _, pat := range scope {
		prefix := pathglob.StaticPrefix(pat)
		if prefix == "" {
			return true
		}
		fullPath := filepath.Clean(filepath.Join(repoRoot, filepath.FromSlash(prefix)))
		if _, err := os.Stat(fullPath); err == nil {
			return true
		}
	}
	return false
}

func writeFileAtomic(destPath string, data []byte) error {
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, ".precedent.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpName, destPath, err)
	}
	cleanup = false
	return nil
}
