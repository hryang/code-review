//go:build live_runner

package reviewer

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/statefs"
)

// TestLiveReplayRound1LeadFromCapture is the single-point live replay entry for
// Ticket 07 Step 1. It is excluded from default tests by the live_runner build
// tag and makes real paid Lead Reviewer calls only when explicitly run:
//
//	CR_CAPTURE_CORPUS_DIR=<capture> CR_REPLAY_GROUND_TRUTH=<baseline.json> \
//	  go test -tags=live_runner -v -run TestLiveReplayRound1LeadFromCapture ./internal/reviewer/...
func TestLiveReplayRound1LeadFromCapture(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("CR_CAPTURE_CORPUS_DIR"))
	groundTruthPath := strings.TrimSpace(os.Getenv("CR_REPLAY_GROUND_TRUTH"))
	if corpusDir == "" || groundTruthPath == "" {
		t.Fatal("CR_CAPTURE_CORPUS_DIR and CR_REPLAY_GROUND_TRUTH are required for live replay")
	}
	corpusDir = resolveCorpusPath(t, corpusDir)
	reports := loadCorpusReportsFromDir(t, corpusDir)
	if len(reports) == 0 {
		t.Fatal("captured corpus has no lens reports")
	}
	groundTruth := loadCorpusGroundTruth(t, groundTruthPath)
	anchors := groundTruth.Findings
	if len(anchors) == 0 {
		t.Fatal("ground truth has no blocking findings")
	}

	repoRoot := prepassModuleRoot(t)
	baseRef := strings.TrimSpace(groundTruth.BaseRef)
	if envRef := strings.TrimSpace(os.Getenv("CR_REPLAY_BASE_REF")); envRef != "" {
		baseRef = envRef
	}
	baseTreeSHA := strings.TrimSpace(groundTruth.BaseTreeSHA)
	if envBaseTree := strings.TrimSpace(os.Getenv("CR_REPLAY_BASE_TREE_SHA")); envBaseTree != "" {
		baseTreeSHA = envBaseTree
	}
	treeSHA := strings.TrimSpace(groundTruth.TreeSHA)
	if envTree := strings.TrimSpace(os.Getenv("CR_REPLAY_TREE_SHA")); envTree != "" {
		treeSHA = envTree
	}
	if treeSHA == "" && baseRef != "" {
		treeSHA = liveGitRevParse(t, repoRoot, baseRef+"^{tree}")
	}
	if treeSHA == "" {
		t.Fatal("cannot determine TreeSHA from ground truth or git BaseRef")
	}
	if baseTreeSHA == "" && baseRef != "" {
		baseTreeSHA = liveGitRevParse(t, repoRoot, baseRef+"^{tree}")
	}

	treeFS, err := snapshot.OpenTreeFS(t.Context(), repoRoot, treeSHA)
	if err != nil {
		t.Fatalf("open TreeFS for %s: %v", treeSHA, err)
	}
	defer func() { _ = treeFS.Close() }()
	var oldTreeFS *snapshot.TreeFS
	if baseTreeSHA != "" && baseTreeSHA != treeSHA {
		oldTreeFS, err = snapshot.OpenTreeFS(t.Context(), repoRoot, baseTreeSHA)
		if err != nil {
			t.Fatalf("open OldTreeFS for %s: %v", baseTreeSHA, err)
		}
		defer func() { _ = oldTreeFS.Close() }()
	}

	netDiff := liveGitDiff(t, repoRoot, baseRef, baseTreeSHA, treeSHA)
	canonicalDocs := memory.DiscoverCanonicalDocs(repoRoot)
	opts := &LeadPrepassOptions{
		TreeFS:     treeFS,
		OldTreeFS:  oldTreeFS,
		NetDiff:    netDiff,
		DesignDocs: canonicalDocs.All(),
	}
	prepass := RunLeadPrepass(reports, opts)
	t.Logf("captured reports=%d raw_candidates=%d valid_candidates=%d clusters=%d batches=%d funnel=%+v",
		len(reports), prepass.Funnel.RawCandidates, prepass.Funnel.ValidCandidates, len(prepass.Clusters), len(prepass.Batches), prepass.Funnel)
	if len(prepass.Clusters) == 0 {
		t.Fatal("prepass produced zero candidate clusters")
	}

	crHome, err := statefs.ResolveCRHome("", "")
	if err != nil {
		t.Fatalf("resolve CR_HOME: %v", err)
	}
	cfg, err := config.Load(config.LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	batchGroups := leadBatchClusterGroups(&prepass)
	if len(batchGroups) == 0 {
		batchGroups = [][]CandidateCluster{{}}
	}
	designDocs := prepassDesignDocs(opts)
	merged := protocol.LeadRound1Output{}
	var totalInput, totalOutput int64
	for i, group := range batchGroups {
		route := selectRound1LeadRoute(&cfg, group, designDocs)
		leadRunner, runnerErr := runner.NewFactory(cfg.Runners.Claude.ClaudeOptions())(route.Runner)
		if runnerErr != nil {
			t.Fatalf("init Lead Reviewer runner %q: %v", route.Runner, runnerErr)
		}
		prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
			BaseRef:            baseRef,
			TreeSHA:            treeSHA,
			NetDiff:            netDiff,
			CanonicalDocs:      canonicalDocs,
			Reports:            reports,
			Clusters:           group,
			BatchIndex:         i + 1,
			BatchTotal:         len(batchGroups),
			ModifiedDesignDocs: designDocs,
		})
		if !strings.Contains(prompt, "<shared_evidence>") && len(group) > 0 {
			t.Fatalf("Round 1 prompt batch %d is missing required <shared_evidence> block", i+1)
		}
		timeout := cfg.LeadReviewer.Timeout.Std()
		if timeout <= 0 {
			timeout = config.DefaultLeadTimeout
		}
		schemaRes, runErr := runner.RunWithSchemaRetry(t.Context(), leadRunner, protocol.RunRequest{
			Role:             leadRoleName,
			WorkDir:          repoRoot,
			SandboxMode:      protocol.SandboxRepoReadOnly,
			Prompt:           prompt,
			JSONSchema:       LeadRound1JSONSchema,
			Model:            route.Model,
			Effort:           round1LeadReasoningEffort(route),
			MaxTurns:         0,
			DisableTools:     true,
			Timeout:          timeout,
			Ephemeral:        true,
			CleanOrphanRetry: true,
		})
		if runErr != nil {
			t.Fatalf("Lead Reviewer batch %d failed: %v", i+1, runErr)
		}
		totalInput += schemaRes.Tokens.InputTokens
		totalOutput += schemaRes.Tokens.OutputTokens
		var out protocol.LeadRound1Output
		if unmarshalErr := json.Unmarshal(schemaRes.JSON, &out); unmarshalErr != nil {
			t.Fatalf("parse Lead Reviewer batch %d output: %v\n%s", i+1, unmarshalErr, schemaRes.JSON)
		}
		normalizeRound1Output(&out, nil)
		merged.NewFindings = append(merged.NewFindings, out.NewFindings...)
		merged.SuppressedByPrecedent = append(merged.SuppressedByPrecedent, out.SuppressedByPrecedent...)
	}
	t.Logf("Lead Reviewer batches=%d new_findings=%d input_tokens=%d output_tokens=%d",
		len(batchGroups), len(merged.NewFindings), totalInput, totalOutput)

	findings := make([]protocol.Finding, 0, len(merged.NewFindings))
	for i := range merged.NewFindings {
		nf := &merged.NewFindings[i]
		id := fmt.Sprintf("F-%03d", i+1)
		if len(nf.Lenses) > 0 && strings.TrimSpace(nf.Lenses[0]) != "" {
			id = strings.TrimSpace(nf.Lenses[0])
		}
		findings = append(findings, protocol.Finding{
			ID:        id,
			Severity:  nf.Severity,
			Lenses:    nf.Lenses,
			File:      nf.File,
			StartLine: nf.StartLine,
			EndLine:   nf.EndLine,
			Title:     nf.Title,
			Summary:   nf.Summary,
			Evidence:  nf.Evidence,
		})
	}
	retained := 0
	missing := make([]string, 0)
	for i := range anchors {
		anchor := &anchors[i]
		matched := false
		for j := range findings {
			f := &findings[j]
			if normalizeRepoPath(f.File) != normalizeRepoPath(anchor.File) {
				continue
			}
			if f.StartLine <= anchor.EndLine && max(f.EndLine, f.StartLine) >= anchor.StartLine {
				matched = true
				break
			}
		}
		if matched {
			retained++
		} else {
			missing = append(missing, anchor.ID+" "+anchor.File)
		}
	}
	recall := 1.0
	if len(anchors) > 0 {
		recall = float64(retained) / float64(len(anchors))
	}
	nearDupPairs := liveNearDuplicatePairs(findings)
	nearDupRate := 0.0
	if len(findings) > 0 {
		nearDupRate = float64(nearDupPairs) / float64(len(findings))
	}
	t.Logf("baseline blocking recall=%d/%d (%.2f%%) near_duplicate_pairs=%d rate=%.2f%% missing=%v",
		retained, len(anchors), recall*100, nearDupPairs, nearDupRate*100, missing)
	if recall < 0.95 {
		t.Fatalf("baseline blocking recall %.2f%% < 95%% threshold (missing %v)", recall*100, missing)
	}
	if nearDupRate >= 0.05 {
		t.Fatalf("near_duplicate_rate %.2f%% >= 5%% threshold (%d pairs / %d findings)", nearDupRate*100, nearDupPairs, len(findings))
	}
}

func prepassDesignDocs(opts *LeadPrepassOptions) []string {
	if opts == nil {
		return nil
	}
	return opts.DesignDocs
}

func liveGitRevParse(t *testing.T, repoRoot, rev string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-C", repoRoot, "rev-parse", rev)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse %s: %v", rev, err)
	}
	return strings.TrimSpace(string(out))
}

func liveGitDiff(t *testing.T, repoRoot, baseRef, baseTreeSHA, treeSHA string) string {
	t.Helper()
	candidates := make([][2]string, 0, 2)
	if baseRef != "" {
		candidates = append(candidates, [2]string{baseRef, treeSHA})
	}
	if baseTreeSHA != "" {
		candidates = append(candidates, [2]string{baseTreeSHA, treeSHA})
	}
	for _, pair := range candidates {
		cmd := exec.CommandContext(t.Context(), "git", "-C", repoRoot, "diff", "--no-color", pair[0], pair[1])
		if out, err := cmd.Output(); err == nil {
			return string(out)
		}
	}
	t.Fatalf("git diff failed for BaseRef=%q BaseTreeSHA=%q TreeSHA=%q", baseRef, baseTreeSHA, treeSHA)
	return ""
}

func liveNearDuplicatePairs(findings []protocol.Finding) int {
	pairs := 0
	for i := 0; i < len(findings); i++ {
		for j := i + 1; j < len(findings); j++ {
			a, b := &findings[i], &findings[j]
			if normalizeRepoPath(a.File) == "" || normalizeRepoPath(a.File) != normalizeRepoPath(b.File) {
				continue
			}
			aLo, aHi := min(a.StartLine, a.EndLine), max(a.StartLine, a.EndLine)
			bLo, bHi := min(b.StartLine, b.EndLine), max(b.StartLine, b.EndLine)
			if aLo <= bHi+20 && bLo <= aHi+20 && liveLensSetsDiffer(a.Lenses, b.Lenses) {
				pairs++
			}
		}
	}
	return pairs
}

func liveLensSetsDiffer(a, b []string) bool {
	setA := make(map[string]bool, len(a))
	for _, lens := range a {
		setA[strings.ToLower(strings.TrimSpace(lens))] = true
	}
	setB := make(map[string]bool, len(b))
	for _, lens := range b {
		setB[strings.ToLower(strings.TrimSpace(lens))] = true
	}
	if len(setA) != len(setB) {
		return true
	}
	for lens := range setA {
		if !setB[lens] {
			return true
		}
	}
	return false
}
