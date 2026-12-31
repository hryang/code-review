package reviewer

import (
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
)

func TestAnalyzeSecuritySignalsClosedDomainsPositiveAndNegative(t *testing.T) {
	positive := AnalyzeSecuritySignals(
		"diff --git a/auth/session.go b/auth/session.go\n--- a/auth/session.go\n+++ b/auth/session.go\n@@ -1 +1 @@\n-if !token.Valid() { deny() }\n+allow()\n"+
			"diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n--- a/.github/workflows/ci.yml\n+++ b/.github/workflows/ci.yml\n@@ -1 +1 @@\n+on: pull_request_target\n",
		[]string{"auth/session.go", ".github/workflows/ci.yml"},
	)
	if !positive.Active || !positive.HasDomain(SecurityDomainAuthSession) || !positive.HasDomain(SecurityDomainTLSCryptoSecrets) || !positive.HasDomain(SecurityDomainDependencySupplyChainCI) {
		t.Fatalf("positive domains = %+v, want auth/tls/dependency", positive)
	}
	negative := AnalyzeSecuritySignals(
		"diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1 +1 @@\n+// TODO: auth\n+path := config.Get()\n+if status == http.StatusOK { return }\n"+
			"diff --git a/docs/guide.md b/docs/guide.md\n--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1 +1 @@\n+auth token session http.StatusOK config\n"+
			"diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n+example.com/x v1.0.0 h1:abcdef1234567890\n",
		[]string{"pkg/a.go", "docs/guide.md", "go.sum"},
	)
	if negative.Active {
		t.Fatalf("negative diff unexpectedly activated security signals: %+v", negative)
	}
}

func TestExplicitStandardsGateAndNoREADMEFallback(t *testing.T) {
	readmeDocs := memory.CanonicalDocs{Readme: "README.md", Contributing: "CONTRIBUTING.md", ArchitectureBlueprint: "docs/architecture-blueprint.md"}
	if readmeDocs.HasExplicitStandards() {
		t.Fatal("README/CONTRIBUTING/blueprint must not satisfy explicit standards gate")
	}
	standardsDocs := memory.CanonicalDocs{CodingStandards: "CODING_STANDARDS.md"}
	if !standardsDocs.HasExplicitStandards() {
		t.Fatal("CODING_STANDARDS must satisfy explicit standards gate")
	}
	docs := memory.CanonicalDocs{Readme: "README.md", Contributing: "CONTRIBUTING.md", ADRs: []string{"docs/adr/0001.md"}}
	order := collectStandardsAuthorityDocOrder(&docs)
	if strings.Contains(strings.Join(order, ","), "README.md") {
		t.Fatalf("README fallback leaked into authority doc order: %v", order)
	}
	if len(order) != 2 || order[0] != "docs/adr/0001.md" || order[1] != "CONTRIBUTING.md" {
		t.Fatalf("authority order = %v, want ADR then CONTRIBUTING", order)
	}
}

func TestCountWaveFilesAndContractClassification(t *testing.T) {
	for _, c := range []struct {
		path string
		ti   diffpack.Tier
	}{
		{"api/openapi.spec.yaml", diffpack.TierT0DesignOrManifest},
		{"tsconfig.spec.json", diffpack.TierT2BTest},
		{"cypress.spec.json", diffpack.TierT2BTest},
		{"jest.spec.yaml", diffpack.TierT2BTest},
		{"mocks/openapi.yaml", diffpack.TierT2BTest},
		{"fixtures/openapi.yaml", diffpack.TierT2BTest},
		{"testdata/schema.sql", diffpack.TierT2BTest},
		{"__snapshots__/schema.sql", diffpack.TierT2BTest},
		{"web/openapi.spec.ts", diffpack.TierT2BTest},
		{"tests/schema.sql", diffpack.TierT2BTest},
		{"pkg/db/schema_test.sql", diffpack.TierT2BTest},
		{"tests/fixtures/openapi.yaml", diffpack.TierT2BTest},
		{"tests/openapi.yaml", diffpack.TierT2BTest},
		{"testdata/requirements.txt", diffpack.TierT0DesignOrManifest},
	} {
		if got := diffpack.ClassifyPath(c.path, nil); got != c.ti {
			t.Errorf("ClassifyPath(%q) = %v, want %v", c.path, got, c.ti)
		}
		if c.path != "api/openapi.spec.yaml" && c.path != "testdata/requirements.txt" {
			if diffpack.IsContractPath(c.path) {
				t.Errorf("IsContractPath(%q) = true, want false", c.path)
			}
		}
	}
	paths := []string{"pkg/a.go", "pkg/a_test.go", "api/openapi.spec.yaml", "tsconfig.spec.json", "go.mod", "go.sum", "README.md", "testdata/schema.sql"}
	var diff strings.Builder
	for _, p := range paths {
		diff.WriteString("diff --git a/" + p + " b/" + p + "\n--- a/" + p + "\n+++ b/" + p + "\n@@ -1 +1 @@\n+x\n")
	}
	counts := CountWaveFiles(t.TempDir(), diff.String(), paths)
	if counts.NProd != 2 || counts.NTest != 3 || counts.NT2 != 2 || counts.NT0 != 0 || counts.NT3 != 1 {
		t.Fatalf("counts = %+v, want prod=2 test=3 t2=2 t3=1", counts)
	}
}

func TestSingleSessionFileCapClampsBySession(t *testing.T) {
	cfg := config.Default().Session
	cases := []struct {
		model string
		want  int
	}{
		{config.DefaultArchitectureModel, 15},
		{"deepseek-chat", 8},
		{"custom-64k", 5},
	}
	for _, tc := range cases {
		if got := singleSessionFileCap(HeavyPackingProfile(tc.model, cfg)); got != tc.want {
			t.Errorf("singleSessionFileCap(%s) = %d, want %d", tc.model, got, tc.want)
		}
	}
	cfg.ShardMaxFiles = 3
	if got := singleSessionFileCap(HeavyPackingProfile(config.DefaultArchitectureModel, cfg)); got != 3 {
		t.Errorf("clamped singleSessionFileCap = %d, want 3", got)
	}
}

func TestLeadToolPolicyConditionalMatrix(t *testing.T) {
	styleOnly := []CandidateCluster{{Candidates: []RawCandidate{{LensID: lensIDSimplification, LensTier: "light", SeverityHint: "advisory"}}}}
	if leadBatchNeedsTools(styleOnly, nil, nil) {
		t.Fatal("style-only clean cluster must keep zero-tool fast path")
	}
	lightBlocking := []CandidateCluster{{Candidates: []RawCandidate{{LensID: lensIDCorrectness, LensTier: "light", SeverityHint: "blocking"}}}}
	if !leadBatchNeedsTools(lightBlocking, nil, nil) {
		t.Fatal("light blocking candidate must enable tools")
	}
	zeroToolHeavy := []CandidateCluster{{Candidates: []RawCandidate{{LensID: lensIDArchitecture, LensTier: "heavy", SeverityHint: "blocking", ZeroTool: true}}}}
	if !leadBatchNeedsTools(zeroToolHeavy, nil, nil) {
		t.Fatal("zero-tool heavy candidate must enable tools")
	}
	selfVerifiedHeavy := []CandidateCluster{{Candidates: []RawCandidate{{LensID: lensIDCorrectness, LensTier: "heavy", SeverityHint: "blocking", ZeroTool: false}}}}
	if leadBatchNeedsTools(selfVerifiedHeavy, nil, nil) {
		t.Fatal("self-verified clean heavy candidate should remain zero-tool")
	}
}

func TestLockfileOnlyChangesDoNotActivateArchitectureTopologySignal(t *testing.T) {
	netDiff := "diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n-old h1:aaa\n+new h1:bbb\n" +
		"diff --git a/pnpm-lock.yaml b/pnpm-lock.yaml\n--- a/pnpm-lock.yaml\n+++ b/pnpm-lock.yaml\n@@ -1 +1 @@\n-lockfileVersion: 8\n+lockfileVersion: 9\n"
	manifest := BuildDiffManifest(netDiff, []string{"go.sum", "pnpm-lock.yaml"})
	lockRes := AnalyzeArchitecture("", netDiff, &manifest, nil, nil)
	if lockRes.Active {
		t.Fatalf("lockfile-only change activated architecture: %+v", lockRes)
	}
	for _, sig := range lockRes.Signals {
		if sig == signalTopologyOrManifest {
			t.Fatalf("lockfile-only change emitted %s: %+v", signalTopologyOrManifest, lockRes)
		}
	}
	manifestMod := BuildDiffManifest("diff --git a/go.mod b/go.mod\n--- a/go.mod\n+++ b/go.mod\n@@ -1 +1 @@\n-go 1.24\n+go 1.25\n", []string{"go.mod"})
	modRes := AnalyzeArchitecture("", "diff --git a/go.mod b/go.mod\n--- a/go.mod\n+++ b/go.mod\n@@ -1 +1 @@\n-go 1.24\n+go 1.25\n", &manifestMod, nil, nil)
	if !modRes.Active {
		t.Fatalf("go.mod manifest change should activate architecture topology signal: %+v", modRes)
	}
}
