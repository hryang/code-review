package memory

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

func newTestRepoState(t *testing.T) (string, *statefs.RepoRoot) {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	crHome := filepath.Join(base, "cr-home")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), "git", "init", "-b", "main")
	cmd.Dir = repoDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git init: %v: %s", err, stderr.String())
	}
	layout, err := statefs.ResolveLayout(t.Context(), crHome, repoDir)
	if err != nil {
		t.Fatalf("ResolveLayout: %v", err)
	}
	rr, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		t.Fatalf("OpenRepoRoot: %v", err)
	}
	t.Cleanup(func() { _ = rr.Close() })
	return repoDir, rr
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestDiscoverCanonicalDocs(t *testing.T) {
	t.Run("empty repo silently returns zero value", func(t *testing.T) {
		root := t.TempDir()
		docs := DiscoverCanonicalDocs(root)
		if len(docs.All()) != 0 {
			t.Fatalf("expected no canonical docs, got %v", docs.All())
		}
		if docs.ADRs != nil {
			t.Fatalf("expected nil ADRs slice, got %v", docs.ADRs)
		}
	})

	t.Run("empty root path returns zero value", func(t *testing.T) {
		docs := DiscoverCanonicalDocs("")
		if len(docs.All()) != 0 {
			t.Fatalf("expected no canonical docs, got %v", docs.All())
		}
	})

	t.Run("discovers partial set and sorted ADRs", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, root, "GLOSSARY.md", "# Glossary\n")
		writeTestFile(t, root, "CODING_STANDARDS.md", "# Standards\n")
		writeTestFile(t, root, "AGENTS.md", "# Agents\n")
		writeTestFile(t, root, "README.md", "# Readme\n")
		writeTestFile(t, root, "docs/architecture-blueprint.md", "# Blueprint\n")
		writeTestFile(t, root, "docs/adr/0002-second.md", "# ADR 2\n")
		writeTestFile(t, root, "docs/adr/0001-first.md", "# ADR 1\n")
		writeTestFile(t, root, "docs/adr/notes.txt", "ignored\n")
		if err := os.MkdirAll(filepath.Join(root, "docs", "adr", "subdir.md"), 0o750); err != nil {
			t.Fatalf("mkdir subdir.md: %v", err)
		}

		docs := DiscoverCanonicalDocs(root)
		if docs.Glossary != "GLOSSARY.md" {
			t.Errorf("Glossary = %q", docs.Glossary)
		}
		if docs.CodingStandards != "CODING_STANDARDS.md" {
			t.Errorf("CodingStandards = %q", docs.CodingStandards)
		}
		if docs.Contributing != "" || docs.Claude != "" {
			t.Errorf("missing docs should be empty: %+v", docs)
		}
		if docs.Agents != "AGENTS.md" || docs.Readme != "README.md" || docs.ArchitectureBlueprint != "docs/architecture-blueprint.md" {
			t.Errorf("unexpected docs: %+v", docs)
		}
		wantADRs := []string{"docs/adr/0001-first.md", "docs/adr/0002-second.md"}
		if !reflect.DeepEqual(docs.ADRs, wantADRs) {
			t.Errorf("ADRs = %v, want %v", docs.ADRs, wantADRs)
		}
		wantAll := []string{
			"GLOSSARY.md",
			"CODING_STANDARDS.md",
			"AGENTS.md",
			"docs/architecture-blueprint.md",
			"docs/adr/0001-first.md",
			"docs/adr/0002-second.md",
			"README.md",
		}
		if !reflect.DeepEqual(docs.All(), wantAll) {
			t.Errorf("All() = %v, want %v", docs.All(), wantAll)
		}
	})
}

func TestParseAndValidatePrecedent(t *testing.T) {
	valid := `---
id: hot-path-sql
kind: exemption
scope:
  - "src/hot-path/**"
source: "sess_01/F-002"
created_at: 2026-12-22
enforcement_hint: judgment_rule
---

Allow parameterized SQL on the batch hot path.

## Good Example

` + "```go\ndb.QueryContext(ctx, sqlText, args...)\n```" + `
`
	p, err := ParsePrecedent([]byte(valid), "hot-path-sql.md")
	if err != nil {
		t.Fatalf("ParsePrecedent valid failed: %v", err)
	}
	if p.ID != "hot-path-sql" || p.Kind != protocol.PrecedentKindExemption {
		t.Fatalf("unexpected parsed precedent: %+v", p)
	}
	if p.EnforcementHint != protocol.EnforcementJudgmentRule {
		t.Fatalf("EnforcementHint = %q, want judgment_rule", p.EnforcementHint)
	}
	if !strings.Contains(p.GoodExample, "db.QueryContext") {
		t.Fatalf("GoodExample not parsed: %q", p.GoodExample)
	}
	if !reflect.DeepEqual(p.Scope, []string{"src/hot-path/**"}) {
		t.Fatalf("Scope = %v", p.Scope)
	}
	if p.CreatedAt != "2026-12-22" {
		t.Fatalf("CreatedAt = %q, want 2026-12-22", p.CreatedAt)
	}
	if !strings.Contains(p.Body, "Allow parameterized SQL on the batch hot path.") {
		t.Fatalf("Body = %q", p.Body)
	}

	// Round-trip via FormatPrecedent.
	rendered, err := FormatPrecedent(&p)
	if err != nil {
		t.Fatalf("FormatPrecedent failed: %v", err)
	}
	roundTrip, err := ParsePrecedent(rendered, "roundtrip.md")
	if err != nil {
		t.Fatalf("round-trip ParsePrecedent failed: %v\nraw:\n%s", err, rendered)
	}
	if roundTrip.ID != p.ID || roundTrip.Kind != p.Kind || roundTrip.EnforcementHint != p.EnforcementHint || roundTrip.GoodExample != p.GoodExample || !reflect.DeepEqual(roundTrip.Scope, p.Scope) || roundTrip.Body != p.Body {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", roundTrip, p)
	}

	// CRLF and RFC3339 support.
	crlf := strings.ReplaceAll(valid, "\n", "\r\n")
	crlf = strings.Replace(crlf, "2026-12-22", "2026-12-22T05:00:00Z", 1)
	if _, err := ParsePrecedent([]byte(crlf), "crlf.md"); err != nil {
		t.Fatalf("expected CRLF + RFC3339 to parse, got %v", err)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"missing opening delimiter", "id: a\n---\nbody"},
		{"missing closing delimiter", "---\nid: a\nkind: rule\n"},
		{"empty frontmatter", "---\n\n---\nbody"},
		{"unknown field", "---\nid: a\nkind: rule\nscope: ['**']\nsource: s\ncreated_at: 2026-12-22\nextra: 1\n---\n"},
		{"invalid id traversal", "---\nid: ../escape\nkind: rule\nscope: ['**']\nsource: s\ncreated_at: 2026-12-22\n---\n"},
		{"invalid id uppercase", "---\nid: BadID\nkind: rule\nscope: ['**']\nsource: s\ncreated_at: 2026-12-22\n---\n"},
		{"invalid kind", "---\nid: ok\nkind: note\nscope: ['**']\nsource: s\ncreated_at: 2026-12-22\n---\n"},
		{"empty scope", "---\nid: ok\nkind: rule\nscope: []\nsource: s\ncreated_at: 2026-12-22\n---\n"},
		{"empty scope element", "---\nid: ok\nkind: rule\nscope: ['']\nsource: s\ncreated_at: 2026-12-22\n---\n"},
		{"invalid glob", "---\nid: ok\nkind: rule\nscope: ['src/[unclosed']\nsource: s\ncreated_at: 2026-12-22\n---\n"},
		{"missing source", "---\nid: ok\nkind: rule\nscope: ['**']\ncreated_at: 2026-12-22\n---\n"},
		{"invalid created_at", "---\nid: ok\nkind: rule\nscope: ['**']\nsource: s\ncreated_at: yesterday\n---\n"},
		{"invalid enforcement_hint", "---\nid: ok\nkind: rule\nscope: ['**']\nsource: s\ncreated_at: 2026-12-22\nenforcement_hint: bogus\n---\n"},
		{"trailing yaml doc", "---\nid: ok\nkind: rule\nscope: ['**']\nsource: s\ncreated_at: 2026-12-22\n---\nbody"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "trailing yaml doc" {
				// Use YAML document separator inside the frontmatter section itself.
				raw := "---\nid: ok\nkind: rule\nscope: ['**']\nsource: s\ncreated_at: 2026-12-22\n...\nfoo: bar\n---\n"
				if _, err := ParsePrecedent([]byte(raw), "bad.md"); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				return
			}
			if _, err := ParsePrecedent([]byte(tc.raw), "bad.md"); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestLoadMatchAndCandidateIsolation(t *testing.T) {
	root, rr := newTestRepoState(t)
	writeTestFile(t, root, "src/hot-path/batch.go", "package hotpath\n")
	writeTestFile(t, root, "src/api/handler.go", "package api\n")

	// Write an accepted precedent for src/hot-path/**.
	hotPath := Precedent{
		ID:        "hot-path-sql",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"src/hot-path/**"},
		Source:    "resolve:sess_1/F-001",
		CreatedAt: "2026-12-22",
		Body:      "Allow manual parameterized SQL.",
	}
	hotBytes, err := FormatPrecedent(&hotPath)
	if err != nil {
		t.Fatalf("FormatPrecedent: %v", err)
	}
	if writeErr := rr.WriteFileAtomic("precedents/hot-path-sql.md", hotBytes, 0o600); writeErr != nil {
		t.Fatalf("write hot-path-sql: %v", writeErr)
	}

	// Write a repo-wide precedent (must NOT be flagged orphan).
	globalRule := Precedent{
		ID:        "global-ctx",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"**"},
		Source:    "manual",
		CreatedAt: "2026-12-22",
		Body:      "Pass context explicitly.",
	}
	globalBytes, err := FormatPrecedent(&globalRule)
	if err != nil {
		t.Fatalf("FormatPrecedent global: %v", err)
	}
	if writeErr := rr.WriteFileAtomic("precedents/global-ctx.md", globalBytes, 0o600); writeErr != nil {
		t.Fatalf("write global-ctx: %v", writeErr)
	}

	// Draft a candidate targeting src/api/** — must NEVER appear in LoadPrecedents.
	cand := Precedent{
		ID:        "api-draft",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"src/api/**"},
		Source:    "rebuttal:sess_1/F-002",
		CreatedAt: "2026-12-22",
		Body:      "Draft not yet accepted.",
	}
	candPath, err := DraftCandidate(rr, cand)
	if err != nil {
		t.Fatalf("DraftCandidate: %v", err)
	}
	if !strings.HasPrefix(candPath, rr.Layout().RepoStateDir) || !strings.HasSuffix(candPath, filepath.Join("candidates", "api-draft.md")) {
		t.Fatalf("unexpected candidate path: %s", candPath)
	}

	// Zero repo write: .review must NOT exist in repoRoot.
	if _, statErr := os.Stat(filepath.Join(root, ".review")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unexpected .review directory under repoRoot: err=%v", statErr)
	}

	loaded, warnings, err := LoadPrecedents(rr, root)
	if err != nil {
		t.Fatalf("LoadPrecedents: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("expected no warnings, got %+v", warnings)
	}
	if len(loaded) != 2 {
		t.Fatalf("expected 2 accepted precedents (candidate ignored), got %d: %+v", len(loaded), loaded)
	}

	// Match only src/api/handler.go -> should match only global-ctx, never api-draft or hot-path-sql.
	apiMatched := MatchPrecedents(loaded, []string{"src/api/handler.go"})
	if len(apiMatched) != 1 || apiMatched[0].ID != "global-ctx" {
		t.Fatalf("apiMatched = %+v, want only global-ctx", apiMatched)
	}

	// Match src/hot-path/batch.go -> should match both global-ctx and hot-path-sql (deduplicated).
	hotMatched := MatchPrecedents(loaded, []string{"src/hot-path/batch.go", "src/hot-path/other.go"})
	if len(hotMatched) != 2 {
		t.Fatalf("hotMatched = %+v, want 2 deduplicated precedents", hotMatched)
	}

	// Candidates remain isolated in LoadCandidates.
	cands, err := LoadCandidates(rr)
	if err != nil {
		t.Fatalf("LoadCandidates: %v", err)
	}
	if len(cands) != 1 || cands[0].ID != "api-draft" {
		t.Fatalf("LoadCandidates = %+v, want only api-draft", cands)
	}
}

func TestOrphanScopeDetection(t *testing.T) {
	root, rr := newTestRepoState(t)
	writeTestFile(t, root, "src/legacy/old.go", "package legacy\n")
	writeTestFile(t, root, "src/current/live.go", "package current\n")

	orphan := Precedent{
		ID:        "legacy-skip",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"src/legacy/**"},
		Source:    "resolve:sess_2/F-001",
		CreatedAt: "2026-12-22",
	}
	partialOrphan := Precedent{
		ID:        "mixed-scope",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"src/legacy/**", "src/current/**"},
		Source:    "manual",
		CreatedAt: "2026-12-22",
	}

	for _, p := range []Precedent{orphan, partialOrphan} {
		data, fmtErr := FormatPrecedent(&p)
		if fmtErr != nil {
			t.Fatalf("FormatPrecedent %s: %v", p.ID, fmtErr)
		}
		if err := rr.WriteFileAtomic("precedents/"+p.ID+".md", data, 0o600); err != nil {
			t.Fatalf("write precedent %s: %v", p.ID, err)
		}
	}

	// Initially neither is orphan.
	_, warnings, err := LoadPrecedents(rr, root)
	if err != nil {
		t.Fatalf("LoadPrecedents before delete: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("expected 0 warnings before delete, got %+v", warnings)
	}

	// Delete src/legacy/ directory.
	if err = os.RemoveAll(filepath.Join(root, "src", "legacy")); err != nil {
		t.Fatalf("remove src/legacy: %v", err)
	}

	loaded, warnings, err := LoadPrecedents(rr, root)
	if err != nil {
		t.Fatalf("LoadPrecedents after delete: %v", err)
	}
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning after delete, got %+v", warnings)
	}
	if warnings[0].Code != protocol.WarningOrphanPrecedentScope {
		t.Fatalf("warning code = %q, want %q", warnings[0].Code, protocol.WarningOrphanPrecedentScope)
	}
	for _, p := range loaded {
		if p.ID == "legacy-skip" && !p.Orphan {
			t.Errorf("expected legacy-skip to be marked Orphan=true")
		}
		if p.ID == "mixed-scope" && p.Orphan {
			t.Errorf("expected mixed-scope to remain Orphan=false while src/current exists")
		}
	}
}

func TestDraftAcceptRejectRemoveAndGuards(t *testing.T) {
	root, rr := newTestRepoState(t)
	writeTestFile(t, root, "src/api/handler.go", "package api\n")

	// Path traversal IDs rejected across all write/delete APIs.
	for _, badID := range []string{"", "../evil", "a/b", "UPPER", "-leading-dash"} {
		if _, err := DraftCandidate(rr, Precedent{
			ID:        badID,
			Kind:      protocol.PrecedentKindExemption,
			Scope:     []string{"src/api/**"},
			Source:    "test",
			CreatedAt: "2026-12-22",
		}); !errors.Is(err, ErrInvalidID) {
			t.Errorf("DraftCandidate(%q) err = %v, want ErrInvalidID", badID, err)
		}
		if _, err := AcceptCandidate(rr, root, badID, "", nil); !errors.Is(err, ErrInvalidID) {
			t.Errorf("AcceptCandidate(%q) err = %v, want ErrInvalidID", badID, err)
		}
		if err := RejectCandidate(rr, badID); !errors.Is(err, ErrInvalidID) {
			t.Errorf("RejectCandidate(%q) err = %v, want ErrInvalidID", badID, err)
		}
	}

	// Draft -> Accept with overrides.
	if _, err := DraftCandidate(rr, Precedent{
		ID:     "api-rule",
		Kind:   protocol.PrecedentKindExemption,
		Scope:  []string{"src/old/**"},
		Source: "resolve:sess_3/F-004",
		Body:   "API handlers validate request size.",
	}); err != nil {
		t.Fatalf("DraftCandidate: %v", err)
	}

	accepted, err := AcceptCandidate(rr, root, "api-rule", protocol.PrecedentKindRule, []string{"src/api/**"})
	if err != nil {
		t.Fatalf("AcceptCandidate: %v", err)
	}
	if accepted.Kind != protocol.PrecedentKindRule || !reflect.DeepEqual(accepted.Scope, []string{"src/api/**"}) {
		t.Fatalf("unexpected accepted precedent: %+v", accepted)
	}
	if accepted.Orphan {
		t.Fatalf("expected non-orphan after overriding scope to src/api/**")
	}
	if _, statErr := rr.Stat("candidates/api-rule.md"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("candidate file should be removed after accept, err=%v", statErr)
	}
	if _, statErr := rr.Stat("precedents/api-rule.md"); statErr != nil {
		t.Fatalf("precedent file should exist after accept: %v", statErr)
	}

	// Re-drafting same ID and attempting Accept must fail with ErrPrecedentExists.
	if _, draftErr := DraftCandidate(rr, Precedent{
		ID:        "api-rule",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"src/api/**"},
		Source:    "dup",
		CreatedAt: "2026-12-22",
	}); draftErr != nil {
		t.Fatalf("DraftCandidate dup: %v", draftErr)
	}
	if _, accErr := AcceptCandidate(rr, root, "api-rule", "", nil); !errors.Is(accErr, ErrPrecedentExists) {
		t.Fatalf("duplicate AcceptCandidate err = %v, want ErrPrecedentExists", accErr)
	}

	// Reject removes the duplicate candidate cleanly.
	if rejErr := RejectCandidate(rr, "api-rule"); rejErr != nil {
		t.Fatalf("RejectCandidate: %v", rejErr)
	}
	if rejErr := RejectCandidate(rr, "api-rule"); !errors.Is(rejErr, ErrCandidateNotFound) {
		t.Fatalf("second RejectCandidate err = %v, want ErrCandidateNotFound", rejErr)
	}

	// RemovePrecedents: dry-run, missing ID, exact ID, orphans, all, mutual exclusion.
	if _, rmErr := RemovePrecedents(rr, root, RemoveOptions{}); rmErr == nil {
		t.Errorf("expected error when no remove mode selected")
	}
	if _, rmErr := RemovePrecedents(rr, root, RemoveOptions{Orphans: true, All: true}); rmErr == nil {
		t.Errorf("expected error when multiple remove modes selected")
	}
	missRes, err := RemovePrecedents(rr, root, RemoveOptions{ID: "nope"})
	if !errors.Is(err, ErrPrecedentNotFound) || !reflect.DeepEqual(missRes.MissingIDs, []string{"nope"}) {
		t.Errorf("unexpected missing remove result: %+v err=%v", missRes, err)
	}
	dryRes, err := RemovePrecedents(rr, root, RemoveOptions{ID: "api-rule", DryRun: true})
	if err != nil || !reflect.DeepEqual(dryRes.RemovedIDs, []string{"api-rule"}) {
		t.Errorf("unexpected dry-run remove: %+v err=%v", dryRes, err)
	}
	if _, statErr := rr.Stat("precedents/api-rule.md"); statErr != nil {
		t.Fatalf("dry-run should not delete api-rule: %v", statErr)
	}
	// Seed an orphan precedent too.
	orphanBytes, _ := FormatPrecedent(&Precedent{
		ID: "gone-rule", Kind: protocol.PrecedentKindRule, Scope: []string{"src/gone/**"}, Source: "test", CreatedAt: "2026-12-22",
	})
	if writeErr := rr.WriteFileAtomic("precedents/gone-rule.md", orphanBytes, 0o600); writeErr != nil {
		t.Fatalf("write orphan: %v", writeErr)
	}
	orphRes, err := RemovePrecedents(rr, root, RemoveOptions{Orphans: true})
	if err != nil || !reflect.DeepEqual(orphRes.RemovedIDs, []string{"gone-rule"}) {
		t.Errorf("unexpected orphans remove: %+v err=%v", orphRes, err)
	}
	allRes, err := RemovePrecedents(rr, root, RemoveOptions{All: true})
	if err != nil || !reflect.DeepEqual(allRes.RemovedIDs, []string{"api-rule"}) {
		t.Errorf("unexpected all remove: %+v err=%v", allRes, err)
	}
}

func TestUnpromotedWarning(t *testing.T) {
	if w := UnpromotedWarning(nil); w != nil {
		t.Fatalf("expected nil warning for empty precedents, got %+v", w)
	}
	list := []Precedent{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}, {ID: "e"}, {ID: "f"}}
	w := UnpromotedWarning(list)
	if w == nil || w.Code != protocol.WarningUnpromotedPrecedents {
		t.Fatalf("unexpected warning: %+v", w)
	}
	if !strings.Contains(w.Message, "a, b, c, d, e") || !strings.Contains(w.Message, "+1 more") {
		t.Fatalf("unexpected warning message: %s", w.Message)
	}
}

func TestSuggestScopeAndPromotionHint(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"src/hot-path/batch.go", "src/hot-path/**"},
		{"./src/api/v1/handler.go", "src/api/v1/**"},
		{"src\\legacy\\old.go", "src/legacy/**"},
		{"main.go", "**"},
		{"./README.md", "**"},
		{"", "**"},
	}
	for _, tc := range cases {
		if got := SuggestScope(tc.in); got != tc.want {
			t.Errorf("SuggestScope(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if hint := PromotionHint(&Precedent{ID: "g", Scope: []string{"**"}}); hint == "" {
		t.Error("expected non-empty promotion hint for ** scope")
	}
	if hint := PromotionHint(&Precedent{ID: "l", Scope: []string{"src/api/**"}}); hint != "" {
		t.Errorf("expected empty promotion hint for local scope, got %q", hint)
	}
}

func TestDiscoverScopedInstructions(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "AGENTS.md", "root\n")
	writeTestFile(t, root, "services/AGENTS.md", "services\n")
	writeTestFile(t, root, "services/billing/AGENTS.override.md", "override\n")
	writeTestFile(t, root, "services/billing/AGENTS.md", "billing\n")
	writeTestFile(t, root, "services/billing/CLAUDE.md", "claude\n")
	writeTestFile(t, root, "testdata/fake/AGENTS.md", "ignore\n")
	writeTestFile(t, root, "vendor/lib/AGENTS.md", "ignore\n")
	writeTestFile(t, root, "fixtures/a/AGENTS.md", "ignore\n")

	got := DiscoverScopedInstructions(nil, root, []string{
		"services/billing/charge.go",
		"testdata/fake/x.go",
		"vendor/lib/y.go",
		"fixtures/a/z.go",
	})
	want := []string{
		"services/billing/AGENTS.override.md",
		"services/billing/AGENTS.md",
		"services/billing/CLAUDE.md",
		"services/AGENTS.md",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DiscoverScopedInstructions = %v, want %v", got, want)
	}

	docs := CanonicalDocs{ScopedInstructions: got}
	if !docs.HasExplicitStandards() {
		t.Fatal("expected ScopedInstructions to satisfy HasExplicitStandards")
	}
}
