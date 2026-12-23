package eval

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/memory"
)

// LoadCases reads, strictly parses, and validates all YAML evaluation cases in dir.
func LoadCases(dir string) ([]Case, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." && strings.TrimSpace(dir) == "" {
		return nil, errors.New("eval directory path is required")
	}

	entries, err := os.ReadDir(cleanDir)
	if err != nil {
		return nil, fmt.Errorf("read eval dir %s: %w", cleanDir, err)
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext == ".yaml" || ext == ".yml" {
			files = append(files, filepath.Join(cleanDir, entry.Name()))
		}
	}
	slices.Sort(files)

	if len(files) == 0 {
		return nil, fmt.Errorf("no YAML eval cases found in %s", cleanDir)
	}

	cases := make([]Case, 0, len(files))
	seenIDs := make(map[string]string, len(files))
	for _, path := range files {
		c, err := loadCaseFile(path)
		if err != nil {
			return nil, err
		}
		if prev, dup := seenIDs[c.ID]; dup {
			return nil, fmt.Errorf("duplicate eval case id %q in %s and %s", c.ID, prev, path)
		}
		seenIDs[c.ID] = path
		cases = append(cases, c)
	}

	return cases, nil
}

func loadCaseFile(path string) (Case, error) {
	cleanPath := filepath.Clean(path)
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		return Case{}, fmt.Errorf("read eval case %s: %w", cleanPath, err)
	}

	var c Case
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return Case{}, fmt.Errorf("parse eval case %s: %w", cleanPath, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Case{}, fmt.Errorf("parse eval case %s: unexpected trailing YAML document", cleanPath)
	}

	if err := validateCase(&c); err != nil {
		return Case{}, fmt.Errorf("validate eval case %s: %w", cleanPath, err)
	}
	return c, nil
}

func validateCase(c *Case) error {
	if strings.TrimSpace(c.ID) == "" {
		return errors.New("id is required")
	}
	if strings.TrimSpace(c.Title) == "" {
		return errors.New("title is required")
	}
	if !c.Subset.Valid() {
		return fmt.Errorf("invalid subset %q", c.Subset)
	}
	if err := validateFiles("base_files", c.BaseFiles, false); err != nil {
		return err
	}
	if err := validateFiles("canonical_docs", c.CanonicalDocs, false); err != nil {
		return err
	}
	if err := validateFiles("changes", c.Changes, true); err != nil {
		return err
	}
	return validateSubsetRequirements(c)
}

func validateFiles(label string, files []FileSpec, checkMode bool) error {
	for i := range files {
		f := &files[i]
		if strings.TrimSpace(f.Path) == "" {
			return fmt.Errorf("%s[%d].path is required", label, i)
		}
		if checkMode && f.Mode != "" && !f.Mode.Valid() {
			return fmt.Errorf("%s[%d].mode %q is invalid", label, i, f.Mode)
		}
	}
	return nil
}

func validateSubsetRequirements(c *Case) error {
	switch c.Subset {
	case SubsetPositive:
		if len(c.MustCatch) == 0 {
			return errors.New("positive case requires at least one must_catch anchor")
		}
	case SubsetNegative:
		if len(c.MustNotBlock) == 0 {
			return errors.New("negative case requires at least one must_not_block anchor")
		}
	case SubsetAdversarial:
		return validateAdversarialCase(c)
	case SubsetAblation:
		return validateAblationCase(c)
	case SubsetLearn:
		return validateLearnCase(c)
	case SubsetArchitecture:
		return validateArchitectureCase(c)
	default:
		return fmt.Errorf("invalid subset %q", c.Subset)
	}
	return validateAnchors("must_catch", c.MustCatch)
}

func validateArchitectureCase(c *Case) error {
	if len(c.MustCatch) == 0 && len(c.MustNotBlock) == 0 {
		return errors.New("architecture case requires at least one must_catch or must_not_block anchor")
	}
	if err := validateAnchors("must_catch", c.MustCatch); err != nil {
		return err
	}
	return validateAnchors("must_not_block", c.MustNotBlock)
}

func validateAdversarialCase(c *Case) error {
	if len(c.AdversarialRounds) == 0 {
		return errors.New("adversarial case requires at least one adversarial_rounds entry")
	}
	for i := range c.AdversarialRounds {
		r := &c.AdversarialRounds[i]
		if r.Round < 2 {
			return fmt.Errorf("adversarial_rounds[%d].round must be >= 2, got %d", i, r.Round)
		}
		if len(r.Responses) == 0 {
			return fmt.Errorf("adversarial_rounds[%d].responses must be non-empty", i)
		}
		for j := range r.Responses {
			resp := &r.Responses[j]
			if strings.TrimSpace(resp.FindingID) == "" {
				return fmt.Errorf("adversarial_rounds[%d].responses[%d].finding_id is required", i, j)
			}
			if !resp.Action.Valid() {
				return fmt.Errorf("adversarial_rounds[%d].responses[%d].action %q is invalid", i, j, resp.Action)
			}
		}
		if err := validateFiles("file_updates", r.FileUpdates, true); err != nil {
			return err
		}
	}
	if c.ExpectedFinalStatus != "" && !c.ExpectedFinalStatus.Valid() {
		return fmt.Errorf("invalid expected_final_status %q", c.ExpectedFinalStatus)
	}
	return nil
}

func validateAblationCase(c *Case) error {
	if c.Precedent == nil {
		return errors.New("ablation case requires precedent definition")
	}
	if err := memory.ValidateID(c.Precedent.ID); err != nil {
		return err
	}
	if !c.Precedent.Kind.Valid() {
		return fmt.Errorf("invalid precedent.kind %q", c.Precedent.Kind)
	}
	if len(c.Precedent.Scope) == 0 {
		return errors.New("precedent.scope must be non-empty")
	}
	if strings.TrimSpace(c.Precedent.Source) == "" {
		return errors.New("precedent.source is required")
	}
	if strings.TrimSpace(c.Precedent.CreatedAt) == "" {
		return errors.New("precedent.created_at is required")
	}
	if len(c.MustCatch) == 0 {
		return errors.New("ablation case requires at least one must_catch anchor")
	}
	return validateAnchors("must_catch", c.MustCatch)
}

func validateLearnCase(c *Case) error {
	if c.Learn == nil {
		return errors.New("learn case requires learn specification")
	}
	if len(c.Learn.PRs) == 0 {
		return errors.New("learn.prs must be non-empty")
	}
	if len(c.Learn.MustLearn) == 0 && len(c.Learn.MustIgnore) == 0 {
		return errors.New("learn case requires at least one must_learn or must_ignore expectation")
	}
	for i := range c.Learn.MustLearn {
		rule := &c.Learn.MustLearn[i]
		if strings.TrimSpace(rule.ID) == "" {
			return fmt.Errorf("learn.must_learn[%d].id is required", i)
		}
		if !rule.Kind.Valid() {
			return fmt.Errorf("learn.must_learn[%d].kind %q is invalid", i, rule.Kind)
		}
		if rule.ExpectedEnforcementHint != "" && !rule.ExpectedEnforcementHint.Valid() {
			return fmt.Errorf("learn.must_learn[%d].expected_enforcement_hint %q is invalid", i, rule.ExpectedEnforcementHint)
		}
	}
	for i := range c.Learn.MustIgnore {
		if strings.TrimSpace(c.Learn.MustIgnore[i].ID) == "" {
			return fmt.Errorf("learn.must_ignore[%d].id is required", i)
		}
	}
	if err := validateFiles("learn.downstream_changes", c.Learn.DownstreamChanges, true); err != nil {
		return err
	}
	if err := validateAnchors("learn.closed_loop_must_catch", c.Learn.ClosedLoopMustCatch); err != nil {
		return err
	}
	return validateAnchors("learn.closed_loop_must_suppress", c.Learn.ClosedLoopMustSuppress)
}

func validateAnchors(label string, anchors []Anchor) error {
	for i := range anchors {
		a := &anchors[i]
		if strings.TrimSpace(a.File) == "" {
			return fmt.Errorf("%s[%d].file is required", label, i)
		}
		if a.Severity != "" && !a.Severity.Valid() {
			return fmt.Errorf("%s[%d].severity %q is invalid", label, i, a.Severity)
		}
	}
	return nil
}
