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
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/pathglob"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	precedentsSubdir  = "precedents"
	candidatesSubdir  = "candidates"
	repoWideScopeGlob = "**"
	maxUnpromotedIDs  = 5
)

var (
	// ErrInvalidID indicates a Precedent ID failed safe identifier validation.
	ErrInvalidID = errors.New("invalid precedent id")
	// ErrInvalidFrontmatter indicates missing or malformed Precedent YAML frontmatter.
	ErrInvalidFrontmatter = errors.New("invalid precedent frontmatter")
	// ErrPrecedentExists indicates an accepted Precedent with the same ID already exists.
	ErrPrecedentExists = errors.New("precedent already exists")
	// ErrPrecedentNotFound indicates the requested active Precedent does not exist.
	ErrPrecedentNotFound = errors.New("precedent not found")
	// ErrCandidateNotFound indicates the requested candidate draft does not exist.
	ErrCandidateNotFound = errors.New("candidate precedent not found")
)

var (
	validIDPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	scopeLineAnchorRE   = regexp.MustCompile(`^(.*):(\d+)(?:-(\d+))?$`)
	scopeLineAnchorBody = regexp.MustCompile(`(?i)\blines?\s+(\d+)(?:\s*[-–]\s*(\d+))?`)
)

// Precedent represents a scoped rule or exemption stored under CR_HOME precedents/
// or drafted as a candidate under candidates/.
type Precedent struct {
	ID              string                   `json:"id"`
	Kind            protocol.PrecedentKind   `json:"kind"`
	Scope           []string                 `json:"scope"`
	LineStart       int                      `json:"line_start,omitempty"`
	LineEnd         int                      `json:"line_end,omitempty"`
	Source          string                   `json:"source"`
	CreatedAt       string                   `json:"created_at"`
	EnforcementHint protocol.EnforcementHint `json:"enforcement_hint,omitempty"`
	GoodExample     string                   `json:"good_example,omitempty"`
	Body            string                   `json:"body"`
	FilePath        string                   `json:"file_path"`
	Orphan          bool                     `json:"orphan"`
}

// RemoveOptions controls active Precedent deletion via RemovePrecedents.
// ID, Orphans, and All are mutually exclusive and at least one must be set.
type RemoveOptions struct {
	ID      string
	Orphans bool
	All     bool
	DryRun  bool
}

// RemoveResult reports active Precedent IDs removed (or previewed in DryRun) and missing.
type RemoveResult struct {
	RemovedIDs []string `json:"removed_ids"`
	MissingIDs []string `json:"missing_ids"`
}

type precedentFrontmatter struct {
	ID              string                   `yaml:"id"`
	Kind            protocol.PrecedentKind   `yaml:"kind"`
	Scope           []string                 `yaml:"scope"`
	LineStart       int                      `yaml:"line_start,omitempty"`
	LineEnd         int                      `yaml:"line_end,omitempty"`
	Source          string                   `yaml:"source"`
	CreatedAt       string                   `yaml:"created_at"`
	EnforcementHint protocol.EnforcementHint `yaml:"enforcement_hint,omitempty"`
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

	trimmedBody := strings.TrimSpace(body)
	p := Precedent{
		ID:              strings.TrimSpace(fm.ID),
		Kind:            fm.Kind,
		Scope:           normalizeScopes(fm.Scope),
		LineStart:       fm.LineStart,
		LineEnd:         fm.LineEnd,
		Source:          strings.TrimSpace(fm.Source),
		CreatedAt:       strings.TrimSpace(fm.CreatedAt),
		EnforcementHint: fm.EnforcementHint,
		GoodExample:     extractGoodExample(trimmedBody),
		Body:            trimmedBody,
		FilePath:        filePath,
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
	normalized.GoodExample = strings.TrimSpace(normalized.GoodExample)
	normalized.Body = strings.TrimSpace(normalized.Body)
	if normalized.GoodExample != "" && !strings.Contains(normalized.Body, "## Good Example") {
		if normalized.Body != "" {
			normalized.Body += "\n\n"
		}
		normalized.Body += "## Good Example\n\n" + normalized.GoodExample
	}

	if err := validatePrecedent(&normalized); err != nil {
		return nil, err
	}

	fm := precedentFrontmatter{
		ID:              normalized.ID,
		Kind:            normalized.Kind,
		Scope:           normalized.Scope,
		LineStart:       normalized.LineStart,
		LineEnd:         normalized.LineEnd,
		Source:          normalized.Source,
		CreatedAt:       normalized.CreatedAt,
		EnforcementHint: normalized.EnforcementHint,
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

// LoadPrecedents reads only accepted Precedents from <repo_state_dir>/precedents/*.md,
// strictly ignoring candidates/. It flags any Precedent whose scope static
// prefixes are all missing from repoRoot as Orphan and emits orphan_precedent_scope warnings.
func LoadPrecedents(root *statefs.RepoRoot, repoRoot string) ([]Precedent, []protocol.Warning, error) {
	if root == nil {
		return make([]Precedent, 0), make([]protocol.Warning, 0), nil
	}
	precedents, err := loadPrecedentsFromDir(root, precedentsSubdir)
	if err != nil {
		return nil, nil, err
	}

	warnings := make([]protocol.Warning, 0)
	cleanRepo := filepath.Clean(repoRoot)
	for i := range precedents {
		if hasExistingStaticPrefix(cleanRepo, precedents[i].Scope) {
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

// LoadCandidates reads drafted candidate Precedents from <repo_state_dir>/candidates/*.md.
func LoadCandidates(root *statefs.RepoRoot) ([]Precedent, error) {
	if root == nil {
		return make([]Precedent, 0), nil
	}
	return loadPrecedentsFromDir(root, candidatesSubdir)
}

// UnpromotedWarning returns a non-blocking warning when one or more local
// Precedents remain active in precedents/ awaiting promotion to canonical docs or linters.
func UnpromotedWarning(precedents []Precedent) *protocol.Warning {
	if len(precedents) == 0 {
		return nil
	}
	limit := min(len(precedents), maxUnpromotedIDs)
	ids := make([]string, 0, limit)
	for i := range limit {
		ids = append(ids, precedents[i].ID)
	}
	idList := strings.Join(ids, ", ")
	if len(precedents) > maxUnpromotedIDs {
		idList += fmt.Sprintf(", ... (+%d more)", len(precedents)-maxUnpromotedIDs)
	}
	return &protocol.Warning{
		Code: protocol.WarningUnpromotedPrecedents,
		Message: fmt.Sprintf(
			"%d active local precedent(s) pending promotion (%s); codify mechanical rules into linters/tests and semantic rules/exemptions into CODING_STANDARDS.md, GLOSSARY.md, or docs/adr/, then clear with 'cr learn rm <id>'",
			len(precedents), idList,
		),
	}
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

// DraftCandidate atomically writes p to <repo_state_dir>/candidates/<id>.md.
func DraftCandidate(root *statefs.RepoRoot, p Precedent) (string, error) { //nolint:gocritic // value param matches requested public API signature
	if root == nil {
		return "", errors.New("statefs repo root is required")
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

	relPath := path.Join(candidatesSubdir, strings.TrimSpace(p.ID)+".md")
	if err := root.WriteFileAtomic(relPath, data, 0o600); err != nil {
		return "", fmt.Errorf("write candidate %s: %w", relPath, err)
	}
	return filepath.Join(root.Layout().RepoStateDir, filepath.FromSlash(relPath)), nil
}

// AcceptCandidate validates candidate id, checks ID uniqueness against accepted
// Precedents, applies optional kind/scope overrides, and atomically promotes the
// candidate into <repo_state_dir>/precedents/<id>.md.
func AcceptCandidate(root *statefs.RepoRoot, repoRoot, id string, overrideKind protocol.PrecedentKind, overrideScope []string) (Precedent, error) {
	if root == nil {
		return Precedent{}, errors.New("statefs repo root is required")
	}
	if err := ValidateID(id); err != nil {
		return Precedent{}, err
	}

	candRel := path.Join(candidatesSubdir, id+".md")
	candAbs := filepath.Join(root.Layout().RepoStateDir, filepath.FromSlash(candRel))
	raw, err := root.ReadFile(candRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Precedent{}, fmt.Errorf("%w: %s", ErrCandidateNotFound, id)
		}
		return Precedent{}, fmt.Errorf("read candidate %s: %w", candAbs, err)
	}

	cand, err := ParsePrecedent(raw, candAbs)
	if err != nil {
		return Precedent{}, err
	}
	if overrideKind != "" {
		cand.Kind = overrideKind
	}
	if len(overrideScope) > 0 {
		cand.Scope = normalizeScopes(overrideScope)
	}

	destRel := path.Join(precedentsSubdir, id+".md")
	if uniqErr := ensurePrecedentIDUnique(root, id, cand.ID, destRel); uniqErr != nil {
		return Precedent{}, uniqErr
	}

	data, err := FormatPrecedent(&cand)
	if err != nil {
		return Precedent{}, err
	}
	if err := root.WriteFileAtomic(destRel, data, 0o600); err != nil {
		return Precedent{}, fmt.Errorf("write precedent %s: %w", destRel, err)
	}
	if err := root.Remove(candRel); err != nil {
		return Precedent{}, fmt.Errorf("remove accepted candidate %s: %w", candAbs, err)
	}

	cand.FilePath = filepath.Join(root.Layout().RepoStateDir, filepath.FromSlash(destRel))
	cand.Orphan = !hasExistingStaticPrefix(filepath.Clean(repoRoot), cand.Scope)
	return cand, nil
}

// RejectCandidate removes <repo_state_dir>/candidates/<id>.md after validating id.
func RejectCandidate(root *statefs.RepoRoot, id string) error {
	if root == nil {
		return errors.New("statefs repo root is required")
	}
	if err := ValidateID(id); err != nil {
		return err
	}

	candRel := path.Join(candidatesSubdir, id+".md")
	if err := root.Remove(candRel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrCandidateNotFound, id)
		}
		return fmt.Errorf("remove candidate %s: %w", candRel, err)
	}
	return nil
}

// RemovePrecedents removes active Precedents by exact ID, orphan status, or all.
// When opts.DryRun is true, matching IDs are reported without deleting files.
func RemovePrecedents(root *statefs.RepoRoot, repoRoot string, opts RemoveOptions) (RemoveResult, error) {
	res := RemoveResult{
		RemovedIDs: make([]string, 0),
		MissingIDs: make([]string, 0),
	}
	modes := 0
	if strings.TrimSpace(opts.ID) != "" {
		modes++
	}
	if opts.Orphans {
		modes++
	}
	if opts.All {
		modes++
	}
	if modes != 1 {
		return res, errors.New("specify exactly one of <id>, --orphans, or --all")
	}
	if root == nil {
		if id := strings.TrimSpace(opts.ID); id != "" {
			res.MissingIDs = append(res.MissingIDs, id)
			return res, fmt.Errorf("%w: %s", ErrPrecedentNotFound, id)
		}
		return res, nil
	}

	if id := strings.TrimSpace(opts.ID); id != "" {
		return removeOnePrecedent(root, id, opts.DryRun)
	}

	precedents, _, err := LoadPrecedents(root, repoRoot)
	if err != nil {
		return res, err
	}
	for i := range precedents {
		p := &precedents[i]
		if opts.Orphans && !p.Orphan {
			continue
		}
		if !opts.DryRun {
			if err := root.Remove(path.Join(precedentsSubdir, filepath.Base(p.FilePath))); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					res.MissingIDs = append(res.MissingIDs, p.ID)
					continue
				}
				return res, fmt.Errorf("remove precedent %s: %w", p.ID, err)
			}
		}
		res.RemovedIDs = append(res.RemovedIDs, p.ID)
	}
	return res, nil
}

func removeOnePrecedent(root *statefs.RepoRoot, id string, dryRun bool) (RemoveResult, error) {
	res := RemoveResult{
		RemovedIDs: make([]string, 0),
		MissingIDs: make([]string, 0),
	}
	if err := ValidateID(id); err != nil {
		return res, err
	}
	rel := path.Join(precedentsSubdir, id+".md")
	if dryRun {
		if _, err := root.Stat(rel); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				res.MissingIDs = append(res.MissingIDs, id)
				return res, fmt.Errorf("%w: %s", ErrPrecedentNotFound, id)
			}
			return res, fmt.Errorf("stat precedent %s: %w", id, err)
		}
		res.RemovedIDs = append(res.RemovedIDs, id)
		return res, nil
	}
	if err := root.Remove(rel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res.MissingIDs = append(res.MissingIDs, id)
			return res, fmt.Errorf("%w: %s", ErrPrecedentNotFound, id)
		}
		return res, fmt.Errorf("remove precedent %s: %w", id, err)
	}
	res.RemovedIDs = append(res.RemovedIDs, id)
	return res, nil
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
		"precedent %q uses repo-wide scope %q; consider promoting it into GLOSSARY.md, CODING_STANDARDS.md, or docs/adr/ and clearing it with 'cr learn rm %s'",
		p.ID, repoWideScopeGlob, p.ID,
	)
}

func loadPrecedentsFromDir(root *statefs.RepoRoot, subdir string) ([]Precedent, error) {
	entries, err := root.ReadDir(subdir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make([]Precedent, 0), nil
		}
		return nil, fmt.Errorf("read directory %s: %w", subdir, err)
	}

	out := make([]Precedent, 0, len(entries))
	seenIDs := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		relPath := path.Join(subdir, entry.Name())
		absPath := filepath.Join(root.Layout().RepoStateDir, filepath.FromSlash(relPath))
		raw, err := root.ReadFile(relPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", absPath, err)
		}
		p, err := ParsePrecedent(raw, absPath)
		if err != nil {
			return nil, err
		}
		if prev, dup := seenIDs[p.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate id %q in %s and %s", ErrPrecedentExists, p.ID, prev, absPath)
		}
		seenIDs[p.ID] = absPath
		out = append(out, p)
	}

	slices.SortFunc(out, func(a, b Precedent) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

func ensurePrecedentIDUnique(root *statefs.RepoRoot, fileID, frontmatterID, destRel string) error {
	if _, err := root.Stat(destRel); err == nil {
		return fmt.Errorf("%w: %s", ErrPrecedentExists, fileID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", destRel, err)
	}

	existing, err := loadPrecedentsFromDir(root, precedentsSubdir)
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
		pathPattern := stripScopeLineAnchor(pat)
		if _, err := pathglob.Match(pathPattern, "probe"); err != nil {
			return fmt.Errorf("%w: invalid scope glob %q: %w", ErrInvalidFrontmatter, pat, err)
		}
	}
	if p.LineStart < 0 || p.LineEnd < 0 {
		return fmt.Errorf("%w: line anchors must be non-negative", ErrInvalidFrontmatter)
	}
	if p.LineStart > 0 && p.LineEnd > 0 && p.LineEnd < p.LineStart {
		return fmt.Errorf("%w: line_end %d precedes line_start %d", ErrInvalidFrontmatter, p.LineEnd, p.LineStart)
	}
	if p.Source == "" {
		return fmt.Errorf("%w: source is required", ErrInvalidFrontmatter)
	}
	if !isValidCreatedAt(p.CreatedAt) {
		return fmt.Errorf("%w: invalid created_at %q (expected YYYY-MM-DD or RFC3339)", ErrInvalidFrontmatter, p.CreatedAt)
	}
	if p.EnforcementHint != "" && !p.EnforcementHint.Valid() {
		return fmt.Errorf("%w: invalid enforcement_hint %q", ErrInvalidFrontmatter, p.EnforcementHint)
	}
	return nil
}

func extractGoodExample(body string) string {
	const header = "## Good Example"
	_, rest, found := strings.Cut(body, header)
	if !found {
		return ""
	}
	if nextSec, _, hasNext := strings.Cut(rest, "\n## "); hasNext {
		rest = nextSec
	}
	return strings.TrimSpace(rest)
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
			pathPattern := stripScopeLineAnchor(pat)
			ok, err := pathglob.Match(pathPattern, file)
			if err == nil && ok {
				return true
			}
		}
	}
	return false
}

func hasExistingStaticPrefix(repoRoot string, scope []string) bool {
	for _, pat := range scope {
		prefix := pathglob.StaticPrefix(stripScopeLineAnchor(pat))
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

// SplitScopeLineAnchor separates an optional `:start-end` or `:line` line
// anchor suffix from a scope glob pattern. It returns the bare path glob and
// the normalized 1-based line window when present.
func SplitScopeLineAnchor(pattern string) (pathPattern string, start, end int, hasAnchor bool) {
	trimmed := strings.TrimSpace(pattern)
	m := scopeLineAnchorRE.FindStringSubmatch(trimmed)
	if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
		return trimmed, 0, 0, false
	}
	start, errStart := strconv.Atoi(m[2])
	if errStart != nil || start <= 0 {
		return trimmed, 0, 0, false
	}
	end = start
	if m[3] != "" {
		parsedEnd, errEnd := strconv.Atoi(m[3])
		if errEnd != nil || parsedEnd < start {
			return trimmed, 0, 0, false
		}
		end = parsedEnd
	}
	return strings.TrimSpace(m[1]), start, end, true
}

func stripScopeLineAnchor(pattern string) string {
	bare, _, _, ok := SplitScopeLineAnchor(pattern)
	if !ok {
		return strings.TrimSpace(pattern)
	}
	return bare
}

// MatchPrecedentLineWindow reports whether file matches the Precedent scope and
// returns the line-anchor coverage window when the Precedent is line-scoped.
// A path-only exemption yields matched=true with hasWindow=false (whole-file
// coverage). Scope entries may carry a `:start-end` suffix; explicit
// LineStart/LineEnd fields apply to any matched scope path.
func MatchPrecedentLineWindow(p *Precedent, file string) (start, end int, hasWindow, matched bool) {
	if p == nil || strings.TrimSpace(file) == "" {
		return 0, 0, false, false
	}
	if p.LineStart > 0 || p.LineEnd > 0 {
		ws, we := p.LineStart, p.LineEnd
		if ws <= 0 {
			ws = we
		}
		if we <= 0 || we < ws {
			we = ws
		}
		if matchesAnyFile(p.Scope, []string{file}) {
			return ws, we, true, true
		}
		return 0, 0, false, false
	}
	var (
		found      bool
		windowSet  bool
		windowFrom = 0
		windowTo   = 0
	)
	for _, pat := range p.Scope {
		pathPattern, ws, we, anchored := SplitScopeLineAnchor(pat)
		ok, err := pathglob.Match(pathPattern, file)
		if err != nil || !ok {
			continue
		}
		found = true
		if !anchored {
			return 0, 0, false, true
		}
		if !windowSet {
			windowSet, windowFrom, windowTo = true, ws, we
			continue
		}
		windowFrom = min(windowFrom, ws)
		windowTo = max(windowTo, we)
	}
	if !found {
		return 0, 0, false, false
	}
	if !windowSet {
		return 0, 0, false, true
	}
	return windowFrom, windowTo, true, true
}

// LineAnchorFromBody extracts a simple `line N` / `lines N-M` reference from
// the Precedent body when no structured line window was supplied.
func LineAnchorFromBody(body string) (start, end int, ok bool) {
	m := scopeLineAnchorBody.FindStringSubmatch(strings.TrimSpace(body))
	if m == nil {
		return 0, 0, false
	}
	start, err := strconv.Atoi(m[1])
	if err != nil || start <= 0 {
		return 0, 0, false
	}
	end = start
	if m[2] != "" {
		parsed, errEnd := strconv.Atoi(m[2])
		if errEnd == nil && parsed >= start {
			end = parsed
		}
	}
	return start, end, true
}
