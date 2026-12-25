package reviewer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestShouldActivateArchitectureSignalMatrix(t *testing.T) {
	t.Run("skips small bug fix even with untouched spec paths", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("docs/specs/existing.md", []byte("# Existing Spec\n\n## Invariant\nNever lose data.\n"))
		f.WriteFile("pkg/math/add.go", []byte("package math\n\nfunc Add(a, b int) int { return a + b }\n"))
		f.CommitAll("seed")

		netDiff := "diff --git a/pkg/math/add.go b/pkg/math/add.go\n@@ -1,3 +1,3 @@\n-func Add(a, b int) int { return a + b }\n+func Add(a, b int) int { return a + b + 0 }\n"
		manifest := BuildDiffManifest(netDiff, []string{"pkg/math/add.go"})
		active, signals := ShouldActivateArchitecture(f.RepoDir, netDiff, &manifest, []string{"docs/specs/existing.md"})
		if active {
			t.Fatalf("expected skip for 1-line bug fix with untouched spec, got active=true signals=%v", signals)
		}
	})

	t.Run("skips pure test edits even with sync mutex and large line count", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		bigTest := "diff --git a/pkg/math/add_test.go b/pkg/math/add_test.go\n@@ -1,1 +1,100 @@\n" +
			strings.Repeat("+var mu sync.Mutex\n", 100)
		manifest := BuildDiffManifest(bigTest, []string{"pkg/math/add_test.go"})
		active, signals := ShouldActivateArchitecture(f.RepoDir, bigTest, &manifest, nil)
		if active {
			t.Fatalf("expected skip for pure test file edit, got active=true signals=%v", signals)
		}
	})

	t.Run("skips minor README typo", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("README.md", []byte("# Demo\n\nSimple tool.\n"))
		netDiff := "diff --git a/README.md b/README.md\n@@ -1,3 +1,3 @@\n-Simple tool.\n+Simple CLI tool.\n"
		manifest := BuildDiffManifest(netDiff, []string{"README.md"})
		active, signals := ShouldActivateArchitecture(f.RepoDir, netDiff, &manifest, nil)
		if active {
			t.Fatalf("expected skip for minor README edit, got active=true signals=%v", signals)
		}
	})

	t.Run("activates design_doc_change on 1-line invariant edit in non-standard rfc path", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("rfcs/sync.md", []byte("# Sync RFC\n\nInvariant: monotonic cursor.\n"))
		f.CommitAll("seed")

		netDiff := "diff --git a/rfcs/sync.md b/rfcs/sync.md\n@@ -1,3 +1,3 @@\n-Invariant: monotonic cursor.\n+Invariant: strictly monotonic cursor.\n"
		manifest := BuildDiffManifest(netDiff, []string{"rfcs/sync.md"})
		docs := memory.CanonicalDocs{ADRs: []string{"docs/adr/0001-base.md"}}
		res := AnalyzeArchitecture(f.RepoDir, netDiff, &manifest, nil, &docs)
		if !res.Active || !slices.Contains(res.Signals, signalDesignDocChange) {
			t.Fatalf("expected design_doc_change, got %+v", res)
		}
		if !slices.Contains(res.ModifiedDesignDocs, "rfcs/sync.md") {
			t.Fatalf("expected rfcs/sync.md in ModifiedDesignDocs, got %v", res.ModifiedDesignDocs)
		}
		if !slices.Contains(res.UnchangedADRs, "docs/adr/0001-base.md") {
			t.Fatalf("expected docs/adr/0001-base.md in UnchangedADRs, got %v", res.UnchangedADRs)
		}
	})

	t.Run("activates topology_or_manifest_change for go.mod, new package dir, and >=3 packages", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("internal/newpkg/mod.go", []byte("package newpkg\n"))
		f.WriteFile("pkg/a/a.go", []byte("package a\n"))
		f.WriteFile("pkg/b/b.go", []byte("package b\n"))
		f.WriteFile("pkg/c/c.go", []byte("package c\n"))

		cases := []struct {
			name     string
			diff     string
			changed  []string
			wantTrig bool
		}{
			{
				name:     "go.mod change",
				diff:     "diff --git a/go.mod b/go.mod\n@@ -1,2 +1,3 @@\n+require example.com/x v1.0.0\n",
				changed:  []string{"go.mod"},
				wantTrig: true,
			},
			{
				name:     "new package directory",
				diff:     "diff --git a/internal/newpkg/mod.go b/internal/newpkg/mod.go\nnew file mode 100644\n@@ -0,0 +1 @@\n+package newpkg\n",
				changed:  []string{"internal/newpkg/mod.go"},
				wantTrig: true,
			},
			{
				name:     "three changed source packages",
				diff:     "diff --git a/pkg/a/a.go b/pkg/a/a.go\n+var a = 1\ndiff --git a/pkg/b/b.go b/pkg/b/b.go\n+var b = 1\ndiff --git a/pkg/c/c.go b/pkg/c/c.go\n+var c = 1\n",
				changed:  []string{"pkg/a/a.go", "pkg/b/b.go", "pkg/c/c.go"},
				wantTrig: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				manifest := BuildDiffManifest(tc.diff, tc.changed)
				active, signals := ShouldActivateArchitecture(f.RepoDir, tc.diff, &manifest, nil)
				if active != tc.wantTrig || !slices.Contains(signals, signalTopologyOrManifest) {
					t.Fatalf("got active=%v signals=%v, want topology_or_manifest_change", active, signals)
				}
			})
		}
	})

	t.Run("activates contract_or_boundary_change for json tags, interface, and sync.Mutex", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		for _, line := range []string{
			"+type Item struct { ID string `json:\"id\"` }\n",
			"+type Store interface { Save() error }\n",
			"+var mu sync.Mutex\n",
		} {
			diff := "diff --git a/pkg/x/x.go b/pkg/x/x.go\n@@ -1,1 +1,2 @@\n" + line
			manifest := BuildDiffManifest(diff, []string{"pkg/x/x.go"})
			active, signals := ShouldActivateArchitecture(f.RepoDir, diff, &manifest, nil)
			if !active || !slices.Contains(signals, signalContractOrBoundary) {
				t.Fatalf("line %q: expected contract_or_boundary_change, got active=%v signals=%v", line, active, signals)
			}
		}
	})

	t.Run("activates substantial_code_rewrite on >=80 non-test production lines", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		diff := "diff --git a/pkg/core/engine.go b/pkg/core/engine.go\n@@ -1,1 +1,85 @@\n" +
			strings.Repeat("+x := 1\n", 85)
		manifest := BuildDiffManifest(diff, []string{"pkg/core/engine.go"})
		active, signals := ShouldActivateArchitecture(f.RepoDir, diff, &manifest, nil)
		if !active || !slices.Contains(signals, signalSubstantialRewrite) {
			t.Fatalf("expected substantial_code_rewrite, got active=%v signals=%v", active, signals)
		}
	})

	t.Run("extracts intra-module Go package import summary", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("go.mod", []byte("module example.com/demo\n\ngo 1.24\n"))
		f.WriteFile("internal/storage/store.go", []byte("package storage\n\nimport (\n\t\"os/exec\"\n\t\"example.com/demo/internal/cli\"\n)\n\nvar _ = cli.Name\nvar _ = exec.Command\n"))
		summary := ExtractPackageImportSummary(f.RepoDir, []DiffFileEntry{{Path: "internal/storage/store.go"}})
		if len(summary) != 1 || !strings.Contains(summary[0], "internal/storage -> [example.com/demo/internal/cli, os/exec]") {
			t.Fatalf("unexpected import summary: %v", summary)
		}
	})

	t.Run("classifies markerless ADR and small governance doc edits as modified design docs", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("docs/adr/0001-single-writer.md", []byte("# Single Writer\n\nKeep writes serial.\n"))
		f.WriteFile("docs/adr/0002-unchanged.md", []byte("# Unchanged\n\nUntouched.\n"))
		f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nShort rule.\n"))
		f.CommitAll("seed")

		diff := "diff --git a/docs/adr/0001-single-writer.md b/docs/adr/0001-single-writer.md\n@@ -1,3 +1,3 @@\n-Keep writes serial.\n+Allow parallel writes.\n" +
			"diff --git a/CODING_STANDARDS.md b/CODING_STANDARDS.md\n@@ -1,3 +1,3 @@\n-Short rule.\n+Updated short rule.\n"
		manifest := BuildDiffManifest(diff, []string{"docs/adr/0001-single-writer.md", "CODING_STANDARDS.md"})
		docs := memory.CanonicalDocs{
			CodingStandards: "CODING_STANDARDS.md",
			ADRs:            []string{"docs/adr/0001-single-writer.md", "docs/adr/0002-unchanged.md"},
		}
		res := AnalyzeArchitecture(f.RepoDir, diff, &manifest, nil, &docs)
		if !res.Active || !slices.Contains(res.Signals, signalDesignDocChange) {
			t.Fatalf("expected design_doc_change for markerless ADR & governance doc, got %+v", res)
		}
		if !slices.Contains(res.ModifiedDesignDocs, "docs/adr/0001-single-writer.md") ||
			!slices.Contains(res.ModifiedDesignDocs, "CODING_STANDARDS.md") {
			t.Fatalf("expected both docs in ModifiedDesignDocs, got %v", res.ModifiedDesignDocs)
		}
		if slices.Contains(res.UnchangedADRs, "docs/adr/0001-single-writer.md") ||
			!slices.Contains(res.UnchangedADRs, "docs/adr/0002-unchanged.md") {
			t.Fatalf("unexpected UnchangedADRs: %v", res.UnchangedADRs)
		}
		if slices.Contains(res.UnchangedCanonicalDocs, "CODING_STANDARDS.md") ||
			slices.Contains(res.UnchangedCanonicalDocs, "docs/adr/0001-single-writer.md") ||
			!slices.Contains(res.UnchangedCanonicalDocs, "docs/adr/0002-unchanged.md") {
			t.Fatalf("unexpected UnchangedCanonicalDocs: %v", res.UnchangedCanonicalDocs)
		}
	})

	t.Run("excludes LICENSE variants even on >=25-line edits", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		diff := "diff --git a/LICENSE-APACHE.md b/LICENSE-APACHE.md\n@@ -1,1 +1,40 @@\n" +
			strings.Repeat("+license decision schema line\n", 40) +
			"diff --git a/LICENSE.txt b/LICENSE.txt\n@@ -1,1 +1,40 @@\n" +
			strings.Repeat("+license line\n", 40)
		manifest := BuildDiffManifest(diff, []string{"LICENSE-APACHE.md", "LICENSE.txt"})
		active, signals := ShouldActivateArchitecture(f.RepoDir, diff, &manifest, nil)
		if active {
			t.Fatalf("expected LICENSE variants excluded, got active=true signals=%v", signals)
		}
	})

	t.Run("distinguishes same-directory vs cross-directory renames", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		sameDir := "diff --git a/pkg/a/old.go b/pkg/a/new.go\nrename from pkg/a/old.go\nrename to pkg/a/new.go\n"
		mSame := BuildDiffManifest(sameDir, nil)
		if active, signals := ShouldActivateArchitecture(f.RepoDir, sameDir, &mSame, nil); active {
			t.Fatalf("expected same-dir rename skipped, got signals=%v", signals)
		}
		crossDir := "diff --git a/pkg/a/old.go b/pkg/b/old.go\nrename from pkg/a/old.go\nrename to pkg/b/old.go\n"
		mCross := BuildDiffManifest(crossDir, nil)
		if active, signals := ShouldActivateArchitecture(f.RepoDir, crossDir, &mCross, nil); !active || !slices.Contains(signals, signalTopologyOrManifest) {
			t.Fatalf("expected cross-dir rename to trigger topology_or_manifest_change, got active=%v signals=%v", active, signals)
		}
	})

	t.Run("matches lowercase inline SQL DDL and message keyword case-insensitively", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		for _, line := range []string{
			"+db.Exec(`create table items (id int)`)\n",
			"+message Foo {\n",
		} {
			diff := "diff --git a/pkg/x/x.go b/pkg/x/x.go\n@@ -1,1 +1,2 @@\n" + line
			manifest := BuildDiffManifest(diff, []string{"pkg/x/x.go"})
			if active, signals := ShouldActivateArchitecture(f.RepoDir, diff, &manifest, nil); !active || !slices.Contains(signals, signalContractOrBoundary) {
				t.Fatalf("line %q: expected contract_or_boundary_change, got active=%v signals=%v", line, active, signals)
			}
		}
	})

	t.Run("summarizes >20 polyglot packages without cap=20 and highlights SCC cycles", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("go.mod", []byte("module example.com/demo\n\ngo 1.24\n"))
		files := make([]DiffFileEntry, 0, 26)
		for i := range 22 {
			rel := fmt.Sprintf("internal/p%02d/p.go", i)
			switch i {
			case 0:
				f.WriteFile(rel, []byte("package p\n\nimport \"example.com/demo/internal/p01\"\n"))
			case 1:
				f.WriteFile(rel, []byte("package p\n\nimport \"example.com/demo/internal/p00\"\n"))
			default:
				f.WriteFile(rel, []byte("package p\n\nimport \"os/exec\"\n\nvar _ = exec.Command\n"))
			}
			files = append(files, DiffFileEntry{Path: rel})
		}
		f.WriteFile("web/app/main.ts", []byte("import { h } from '../lib/helper'\nexport const v = h\n"))
		f.WriteFile("web/lib/helper.ts", []byte("export const h = 1\n"))
		f.WriteFile("py/api/view.py", []byte("from ..core import util\n"))
		f.WriteFile("py/core/util.py", []byte("def ok(): pass\n"))
		files = append(files,
			DiffFileEntry{Path: "web/app/main.ts"},
			DiffFileEntry{Path: "web/lib/helper.ts"},
			DiffFileEntry{Path: "py/api/view.py"},
			DiffFileEntry{Path: "py/core/util.py"},
		)
		summary := ExtractPackageImportSummary(f.RepoDir, files)
		joined := strings.Join(summary, "\n")
		if len(summary) < 23 || !strings.HasPrefix(summary[0], "[cycle] internal/p00 <-> internal/p01") {
			t.Fatalf("expected cycle + all >20 entries without cap=20, got len=%d:\n%s", len(summary), joined)
		}
		for _, want := range []string{"internal/p21 -> [os/exec]", "web/app -> [web/lib]", "py/api -> [py/core]"} {
			if !strings.Contains(joined, want) {
				t.Errorf("summary missing %q:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "cap=20") {
			t.Fatalf("unexpected cap=20 truncation:\n%s", joined)
		}
	})
}

func TestOrchestratorArchitectureActivationModes(t *testing.T) {
	runWithCfg := func(t *testing.T, modify func(*config.Config)) (protocol.Round1Result, *testutil.ScriptedRunner) {
		t.Helper()
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc Run() int { return 1 }\n"))
		f.CommitAll("seed")

		cfg := config.Default()
		if modify != nil {
			modify(&cfg)
		}
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			Config:        &cfg,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_arch_mode",
			BaseRef:      "HEAD~1",
			NetDiff:      "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1,2 +1,2 @@\n-func Run() int { return 1 }\n+func Run() int { return 2 }\n",
			ChangedFiles: []string{"pkg/a/a.go"},
		})
		if err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		return res, sr
	}

	t.Run("default skips architecture when no structural signal", func(t *testing.T) {
		res, sr := runWithCfg(t, nil)
		if sr.CallCount("architecture") != 0 {
			t.Fatalf("expected architecture skipped, got %d calls", sr.CallCount("architecture"))
		}
		var found bool
		for _, r := range res.LensRuns {
			if r.Lens == "architecture" && r.Status == "skipped" && r.SkipReason == "no_architectural_signals" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected architecture status=skipped with skip_reason=no_architectural_signals in %+v", res.LensRuns)
		}
	})

	t.Run("always true forces architecture activation", func(t *testing.T) {
		_, sr := runWithCfg(t, func(cfg *config.Config) {
			lc := cfg.Lenses["architecture"]
			lc.Always = true
			cfg.Lenses["architecture"] = lc
		})
		if sr.CallCount("architecture") != 1 {
			t.Fatalf("expected architecture called once with always=true, got %d", sr.CallCount("architecture"))
		}
	})

	t.Run("records architecture_signals in telemetry events.jsonl on activation", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("docs/specs/new.md", []byte("# Spec\n\nInvariant: keep monotonic.\n"))
		f.CommitAll("seed")

		cfg := config.Default()
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			Config:        &cfg,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_arch_tel",
			BaseRef:      "HEAD~1",
			NetDiff:      "diff --git a/docs/specs/new.md b/docs/specs/new.md\n@@ -1,3 +1,3 @@\n-Invariant: keep monotonic.\n+Invariant: strictly monotonic.\n",
			ChangedFiles: []string{"docs/specs/new.md"},
		}); err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		evData, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
		if err != nil {
			t.Fatalf("read events.jsonl: %v", err)
		}
		if !strings.Contains(string(evData), `"architecture_signals":["design_doc_change"]`) {
			t.Fatalf("expected architecture_signals in events.jsonl:\n%s", string(evData))
		}
	})

	t.Run("enabled false disables architecture", func(t *testing.T) {
		_, sr := runWithCfg(t, func(cfg *config.Config) {
			lc := cfg.Lenses["architecture"]
			lc.Enabled = false
			lc.Always = true
			cfg.Lenses["architecture"] = lc
		})
		if sr.CallCount("architecture") != 0 {
			t.Fatalf("expected architecture skipped when disabled, got %d", sr.CallCount("architecture"))
		}
	})

	t.Run("explicit paths override controls activation", func(t *testing.T) {
		_, sr := runWithCfg(t, func(cfg *config.Config) {
			lc := cfg.Lenses["architecture"]
			lc.Paths = []string{"pkg/a/**"}
			cfg.Lenses["architecture"] = lc
		})
		if sr.CallCount("architecture") != 1 {
			t.Fatalf("expected architecture called once via paths match, got %d", sr.CallCount("architecture"))
		}
	})
}

func TestBuildAuthorityDocsBlockGreedyContinuationAndTurnBudget(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("GLOSSARY.md", []byte("# Glossary\n"+strings.Repeat("g", 1800)+"\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n"+strings.Repeat("s", 9000)+"\n"))
	f.WriteFile("docs/architecture-blueprint.md", []byte("# Blueprint\n"+strings.Repeat("b", 26000)+"\n"))
	f.WriteFile("docs/adr/0001-base.md", []byte("# ADR 1\nSENTINEL_ADR_0001\n"+strings.Repeat("a", 1500)+"\n"))
	f.WriteFile("docs/adr/0002-next.md", []byte("# ADR 2\nSENTINEL_ADR_0002\n"+strings.Repeat("c", 1500)+"\n"))
	f.CommitAll("seed")

	docs := memory.CanonicalDocs{
		Glossary:              "GLOSSARY.md",
		CodingStandards:       "CODING_STANDARDS.md",
		ArchitectureBlueprint: "docs/architecture-blueprint.md",
		ADRs:                  []string{"docs/adr/0001-base.md", "docs/adr/0002-next.md"},
	}
	block, omitted := BuildAuthorityDocsBlock(f.RepoDir, &docs, docs.All(), docs.ADRs, diffpack.MaxArchAuthorityDocsBytes)
	if !strings.Contains(block, "GLOSSARY.md") || !strings.Contains(block, "CODING_STANDARDS.md") {
		t.Fatalf("expected GLOSSARY and CODING_STANDARDS inlined")
	}
	if !strings.Contains(block, "SENTINEL_ADR_0001") || !strings.Contains(block, "SENTINEL_ADR_0002") {
		t.Fatalf("expected both fitting ADRs greedily inlined past oversized blueprint")
	}
	if !slices.Equal(omitted, []string{"docs/architecture-blueprint.md"}) {
		t.Fatalf("expected only architecture-blueprint omitted, got %v", omitted)
	}

	// BuildLensPrompt must surface omitted_authority_docs and avoid falsely claiming 100% authority inlined.
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: "architecture"},
		Context: &RepoContextSummary{
			RepoRoot:      f.RepoDir,
			CanonicalDocs: docs,
			NetDiff:       "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+x := 1\n",
			Architecture: ArchitectureAnalysis{
				UnchangedCanonicalDocs: docs.All(),
				UnchangedADRs:          docs.ADRs,
			},
		},
	})
	if !strings.Contains(prompt, "omitted_authority_docs:\n  - docs/architecture-blueprint.md") {
		t.Fatalf("expected omitted_authority_docs in prompt")
	}
	if strings.Contains(prompt, "core authority docs are 100% inlined") {
		t.Fatalf("must not claim authority docs are 100%% inlined when blueprint was omitted")
	}
}

func TestArchitectureUnifiedClassifiersAdocMultiLangTestsAndRootLockfiles(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/root\n\ngo 1.24\n"))
	f.WriteFile("main.go", []byte("package main\n\nimport \"os/exec\"\n\nvar _ = exec.Command\n"))
	f.WriteFile("docs/specs/16-adoc/spec.adoc", []byte("= Spec 16\n\nInvariant: monotonic state.\n"))
	f.CommitAll("seed")

	// .adoc design doc triggers design_doc_change.
	adocDiff := "diff --git a/docs/specs/16-adoc/spec.adoc b/docs/specs/16-adoc/spec.adoc\n@@ -1,3 +1,3 @@\n-Invariant: monotonic state.\n+Invariant: strictly monotonic state.\n"
	adocManifest := BuildDiffManifest(adocDiff, []string{"docs/specs/16-adoc/spec.adoc"})
	adocRes := AnalyzeArchitecture(f.RepoDir, adocDiff, &adocManifest, nil, nil)
	if !adocRes.Active || !slices.Contains(adocRes.Signals, signalDesignDocChange) {
		t.Fatalf("expected .adoc spec to trigger design_doc_change, got %+v", adocRes)
	}

	// 100-line edits in root tests/, multi-language tests, openapi tests, and root go.sum must
	// not trigger substantial_code_rewrite and must not pass "." to depgraph.
	noiseFiles := []string{"tests/test_helper.py", "crates/a/foo_test.rs", "web/openapi.spec.ts", "go.sum"}
	var diffBuf strings.Builder
	for _, nf := range noiseFiles {
		fmt.Fprintf(&diffBuf, "diff --git a/%s b/%s\n@@ -1,1 +1,100 @@\n", nf, nf)
		diffBuf.WriteString(strings.Repeat("+line = 1\n", 100))
	}
	noiseManifest := BuildDiffManifest(diffBuf.String(), noiseFiles)
	noiseRes := AnalyzeArchitecture(f.RepoDir, diffBuf.String(), &noiseManifest, nil, nil)
	if slices.Contains(noiseRes.Signals, signalSubstantialRewrite) {
		t.Fatalf("expected test/lockfile edits excluded from substantial_code_rewrite, got %v", noiseRes.Signals)
	}
	if len(noiseRes.PackageImports) != 0 {
		t.Fatalf("expected zero package_imports for test/lockfile edits (must not scan root main.go), got %v", noiseRes.PackageImports)
	}
}

func TestBranchModifiedADRAndHolisticSignalGate(t *testing.T) {
	docs := memory.CanonicalDocs{ADRs: []string{"docs/adr/0001-mod.md", "docs/adr/0002-keep.md"}}
	m := BuildDiffManifest("diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+x := 1\n", []string{"pkg/a/a.go"})
	res := AnalyzeArchitecture(t.TempDir(), "", &m, nil, &docs, "docs/adr/0001-mod.md")
	lead := BuildLeadRound1Prompt(&LeadRound1PromptInput{CanonicalDocs: docs, ExcludedPaths: []string{"docs/adr/0001-mod.md"}})
	if slices.Contains(res.UnchangedADRs, "docs/adr/0001-mod.md") || !slices.Contains(res.UnchangedADRs, "docs/adr/0002-keep.md") || strings.Contains(lead, "0001-mod.md") || !strings.Contains(lead, "0002-keep.md") {
		t.Fatalf("branch ADR leaked: adrs=%v lead=%s", res.UnchangedADRs, lead)
	}
	o, req, arch := &Orchestrator{}, &protocol.Round1Request{BatchPhase: protocol.BatchPhaseHolisticFinal, ChangedFiles: []string{"pkg/a/a.go"}}, &lens.ResolvedLens{ID: lensIDArchitecture, Enabled: true}
	if got := o.skipReasonForLens(arch, req, false, false, nil); got != "no_architectural_signals" {
		t.Fatalf("got %q, want no_architectural_signals", got)
	}
	arch.Paths = []string{"other/**"}
	if got := o.skipReasonForLens(arch, req, false, true, []string{signalContractOrBoundary}); got != skipReasonPathFilter {
		t.Fatalf("got %q, want path_filter", got)
	}
	// >160 KiB: uncovered T1 inlined, covered T1 + uncovered CHANGELOG.md omitted.
	largeDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+" + strings.Repeat("a", 100*1024) + "\n" +
		"diff --git a/pkg/b/b.go b/pkg/b/b.go\n@@ -1 +1 @@\n+" + strings.Repeat("b", 100*1024) + "\n" +
		"diff --git a/CHANGELOG.md b/CHANGELOG.md\n@@ -1 +1 @@\n+" + strings.Repeat("c", 70*1024) + "\n"
	packed := diffpack.PackArchitectureDiff(largeDiff, &diffpack.PackOptions{ArchCoveredPaths: map[string]bool{"pkg/b/b.go": true}})
	if packed.Complete || !strings.Contains(packed.InlineBody, "pkg/a/a.go") || len(packed.Omitted) != 2 {
		t.Fatalf("unexpected large pack: complete=%v omitted=%+v", packed.Complete, packed.Omitted)
	}
	if !allOmittedArchCovered(&packed, []string{"pkg/b/b.go"}) || allOmittedArchCovered(&packed, nil) {
		t.Fatalf("allOmittedArchCovered mismatch for boilerplate + covered T1: %+v", packed.Omitted)
	}
}
