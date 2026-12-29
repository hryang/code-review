package reviewer

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/replay"
	"github.com/hryang/code-review/internal/snapshot"
)

type prepassFixtureReportEntry struct {
	SchemaVersion int    `json:"schema_version"`
	Round         int    `json:"round"`
	LensID        string `json:"lens_id"`
	Source        string `json:"source"`
	Report        string `json:"report"`
}

type prepassFixtureReportsDoc struct {
	SchemaVersion int                         `json:"schema_version"`
	ReportCount   int                         `json:"report_count"`
	Reports       []prepassFixtureReportEntry `json:"reports"`
}

type prepassFixtureAnchorsDoc struct {
	SchemaVersion     int                `json:"schema_version"`
	AnchorCount       int                `json:"anchor_count"`
	SourceReportCount int                `json:"source_report_count"`
	Round1FileCount   int                `json:"round1_file_count"`
	BaseRef           string             `json:"base_ref"`
	BaseTreeSHA       string             `json:"base_tree_sha"`
	TreeSHA           string             `json:"tree_sha"`
	HistoricalBatches int                `json:"historical_batches"`
	Findings          []protocol.Finding `json:"findings"`
}

type prepassFixture struct {
	Reports []LensReport
	Anchors []protocol.Finding
	Meta    prepassFixtureAnchorsDoc
}

func prepassModuleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve module root: %v", err)
	}
	return root
}

func loadPrepassFixture(t *testing.T) prepassFixture {
	t.Helper()
	dir := filepath.Join(prepassModuleRoot(t), "testdata", "prepass")
	rawReports, err := os.ReadFile(filepath.Join(dir, "lens-reports.json"))
	if err != nil {
		t.Fatalf("read lens-reports.json fixture: %v", err)
	}
	var reportsDoc prepassFixtureReportsDoc
	if err = json.Unmarshal(rawReports, &reportsDoc); err != nil {
		t.Fatalf("parse lens-reports.json fixture: %v", err)
	}
	rawAnchors, err := os.ReadFile(filepath.Join(dir, "blocking-anchors.json"))
	if err != nil {
		t.Fatalf("read blocking-anchors.json fixture: %v", err)
	}
	var anchorsDoc prepassFixtureAnchorsDoc
	if err = json.Unmarshal(rawAnchors, &anchorsDoc); err != nil {
		t.Fatalf("parse blocking-anchors.json fixture: %v", err)
	}
	reports := make([]LensReport, 0, len(reportsDoc.Reports))
	for i := range reportsDoc.Reports {
		r := &reportsDoc.Reports[i]
		reports = append(reports, LensReport{
			LensID: r.LensID,
			Source: protocol.LensResolvedSource(r.Source),
			Report: r.Report,
		})
	}
	return prepassFixture{Reports: reports, Anchors: anchorsDoc.Findings, Meta: anchorsDoc}
}

var prepassFixtureForbiddenREs = []struct {
	name string
	re   *regexp.Regexp
}{
	{name: "session ID", re: regexp.MustCompile(`\bsess_\d{8}_\d+\b`)},
	{name: "repo-state path", re: regexp.MustCompile(`\.cr/repos/`)},
	{name: "absolute home path", re: regexp.MustCompile(`/(?:Users|home)/`)},
	{name: "local machine repo literal", re: regexp.MustCompile(`code-review-b667d1bb`)},
	{name: "private local path", re: regexp.MustCompile(`/(?:private|var/folders)/[A-Za-z0-9._/-]+`)},
}

func TestPrepassFixtureHygiene(t *testing.T) {
	dir := filepath.Join(prepassModuleRoot(t), "testdata", "prepass")
	required := map[string]bool{
		"lens-reports.json":     false,
		"blocking-anchors.json": false,
	}
	fileCount := 0
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		fileCount++
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if _, ok := required[rel]; ok {
			required[rel] = true
		}
		data, readErr := os.ReadFile(filepath.Clean(path)) //nolint:gosec // G122: bounded walk over committed testdata/prepass fixture
		if readErr != nil {
			return readErr
		}
		text := string(data)
		for _, forbidden := range prepassFixtureForbiddenREs {
			if loc := forbidden.re.FindStringIndex(text); loc != nil {
				line := strings.Count(text[:loc[0]], "\n") + 1
				t.Errorf("%s:%d contains forbidden %s (%q)", rel, line, forbidden.name, forbidden.re.FindString(text))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk testdata/prepass: %v", err)
	}
	if fileCount == 0 {
		t.Fatal("testdata/prepass fixture is empty")
	}
	for name, seen := range required {
		if !seen {
			t.Errorf("testdata/prepass missing required fixture file %s", name)
		}
	}
	fx := loadPrepassFixture(t)
	if len(fx.Reports) != 161 {
		t.Errorf("fixture reports = %d, want 161", len(fx.Reports))
	}
	if len(fx.Anchors) != 34 {
		t.Errorf("fixture blocking anchors = %d, want 34", len(fx.Anchors))
	}
	if fx.Meta.SourceReportCount != 161 || fx.Meta.AnchorCount != 34 || fx.Meta.Round1FileCount != 142 {
		t.Errorf("fixture metadata mismatch: %+v", fx.Meta)
	}
}

// fixtureSyntheticSource builds a compact in-memory snapshot tree and netDiff
// covering every path/line referenced by the fixture reports so offline replay
// exercises normalization, citation validation, clustering, and batch packing
// without relying on historical Git objects.
func fixtureSyntheticSource(fx *prepassFixture) (src fstest.MapFS, netDiff string) {
	maxLineByPath := make(map[string]int)
	pathLineRE := regexp.MustCompile(`([A-Za-z0-9_][A-Za-z0-9_./-]*\.(?:go|md|py|ts|js|yaml|yml|json)):(\d+)(?:-(\d+))?`)
	for i := range fx.Reports {
		for _, m := range pathLineRE.FindAllStringSubmatch(fx.Reports[i].Report, -1) {
			p := m[1]
			line := 1
			_, _ = fmt.Sscanf(m[2], "%d", &line)
			if m[3] != "" {
				end := line
				_, _ = fmt.Sscanf(m[3], "%d", &end)
				line = max(line, end)
			}
			if line > maxLineByPath[p] {
				maxLineByPath[p] = line
			}
		}
	}
	for i := range fx.Anchors {
		a := &fx.Anchors[i]
		if a.File != "" && a.EndLine > maxLineByPath[a.File] {
			maxLineByPath[a.File] = a.EndLine
		}
	}
	paths := make([]string, 0, len(maxLineByPath))
	for p := range maxLineByPath {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	src = fstest.MapFS{}
	var diff strings.Builder
	for _, p := range paths {
		maxLine := max(1, maxLineByPath[p]) + 2
		var content strings.Builder
		if strings.HasSuffix(p, ".go") {
			content.WriteString("package fixture\n")
			for range maxLine - 1 {
				content.WriteString("// fixture context line\n")
			}
		} else {
			for i := 1; i <= maxLine; i++ {
				fmt.Fprintf(&content, "fixture line %04d\n", i)
			}
		}
		src[p] = &fstest.MapFile{Data: []byte(content.String())}
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,%d +1,%d @@\n", p, p, p, p, maxLine, maxLine)
	}
	return src, diff.String()
}

func fixtureAnchorRetained(anchor *protocol.Finding, clusters []CandidateCluster) bool {
	if anchor == nil {
		return false
	}
	for i := range clusters {
		for j := range clusters[i].Candidates {
			c := &clusters[i].Candidates[j]
			if normalizeRepoPath(c.File) != normalizeRepoPath(anchor.File) {
				continue
			}
			start, end := c.StartLine, c.EndLine
			if start <= 0 {
				start = end
			}
			if end < start {
				end = start
			}
			if start <= anchor.EndLine && end >= anchor.StartLine {
				return true
			}
		}
	}
	return false
}

func batchClusterIDs(batches []LeadCandidateBatch) map[string]int {
	out := make(map[string]int)
	for i := range batches {
		for _, id := range batches[i].ClusterIDs {
			out[id]++
		}
	}
	return out
}

func assertFixtureBacktest(t *testing.T, fx *prepassFixture) {
	t.Helper()
	src, netDiff := fixtureSyntheticSource(fx)
	result := RunLeadPrepass(fx.Reports, &LeadPrepassOptions{TreeFS: src, NetDiff: netDiff})
	missing := make([]string, 0)
	for i := range fx.Anchors {
		if !fixtureAnchorRetained(&fx.Anchors[i], result.Clusters) {
			missing = append(missing, fmt.Sprintf("%s %s:%d-%d", fx.Anchors[i].ID, fx.Anchors[i].File, fx.Anchors[i].StartLine, fx.Anchors[i].EndLine))
		}
	}
	if len(missing) > 0 {
		t.Fatalf("fixture backtest dropped historical blocking anchors before batching: %v", missing)
	}
	if len(result.Batches) == 0 || len(result.Batches) > 5 {
		t.Fatalf("fixture Round 1 batches = %d, want 1..5", len(result.Batches))
	}
	counts := batchClusterIDs(result.Batches)
	for i := range result.Clusters {
		if counts[result.Clusters[i].ClusterID] != 1 {
			t.Fatalf("cluster %s appears %d times across batches, want 1", result.Clusters[i].ClusterID, counts[result.Clusters[i].ClusterID])
		}
	}
	snap := result.Snapshot()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal candidate-clusters snapshot: %v", err)
	}
	if snap.SnapshotVersion != replay.CandidateClustersSnapshotV2 {
		t.Fatalf("snapshot_version = %d, want 2", snap.SnapshotVersion)
	}
	if int64(len(raw)) > replay.MaxFileBytes {
		t.Fatalf("candidate-clusters snapshot size = %d > 512 KiB", len(raw))
	}
	assertCommittedCandidateClustersFixture(t, fx)
}

func TestPrepassFixtureBacktestAlwaysRuns(t *testing.T) {
	fx := loadPrepassFixture(t)
	assertFixtureBacktest(t, &fx)
}

func loadCorpusReportsFromDir(t *testing.T, dir string) []LensReport {
	t.Helper()
	// Compact fixture format first.
	reportsPath := filepath.Join(dir, "lens-reports.json")
	if data, err := os.ReadFile(reportsPath); err == nil { //nolint:gosec // G703: corpus dir comes from explicit CR_CAPTURE_CORPUS_DIR test env
		var doc prepassFixtureReportsDoc
		if unmarshalErr := json.Unmarshal(data, &doc); unmarshalErr != nil {
			t.Fatalf("parse corpus lens-reports.json: %v", unmarshalErr)
		}
		out := make([]LensReport, 0, len(doc.Reports))
		for i := range doc.Reports {
			r := &doc.Reports[i]
			out = append(out, LensReport{LensID: r.LensID, Source: protocol.LensResolvedSource(r.Source), Report: r.Report})
		}
		return out
	}
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error { //nolint:gosec // G703: corpus dir comes from explicit CR_CAPTURE_CORPUS_DIR test env
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "lens-report-") && strings.HasSuffix(entry.Name(), ".json") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk corpus dir %s: %v", dir, err)
	}
	slices.Sort(files)
	if len(files) == 0 {
		t.Fatalf("no lens-report-*.json files under corpus dir %s", dir)
	}
	out := make([]LensReport, 0, len(files))
	for _, path := range files {
		data, readErr := os.ReadFile(filepath.Clean(path))
		if readErr != nil {
			t.Fatalf("read corpus report %s: %v", path, readErr)
		}
		var lr replay.LensReport
		if unmarshalErr := json.Unmarshal(data, &lr); unmarshalErr != nil {
			t.Fatalf("parse corpus report %s: %v", path, unmarshalErr)
		}
		out = append(out, LensReport{
			LensID:          lr.LensID,
			Source:          protocol.LensResolvedSource(lr.Source),
			Report:          lr.Report,
			UnverifiedRetry: lr.UnverifiedRetry,
		})
	}
	return out
}

func resolveCorpusPath(t *testing.T, raw string) string {
	t.Helper()
	clean := filepath.Clean(raw)
	if filepath.IsAbs(clean) {
		return clean
	}
	if _, err := os.Stat(clean); err == nil { //nolint:gosec // G703: path from explicit test env
		return clean
	}
	candidate := filepath.Join(prepassModuleRoot(t), clean)
	if _, err := os.Stat(candidate); err == nil { //nolint:gosec // G703: path from explicit test env
		return candidate
	}
	return clean
}

func loadCorpusGroundTruth(t *testing.T, path string) prepassFixtureAnchorsDoc {
	t.Helper()
	path = resolveCorpusPath(t, path)
	data, err := os.ReadFile(filepath.Clean(path)) //nolint:gosec // G703: ground truth path from explicit CR_REPLAY_GROUND_TRUTH
	if err != nil {
		t.Fatalf("read CR_REPLAY_GROUND_TRUTH %s: %v", path, err)
	}
	var doc prepassFixtureAnchorsDoc
	if jsonErr := json.Unmarshal(data, &doc); jsonErr != nil {
		t.Fatalf("parse ground truth %s: %v", path, jsonErr)
	}
	if len(doc.Findings) == 0 {
		var findings []protocol.Finding
		if arrayErr := json.Unmarshal(data, &findings); arrayErr != nil {
			t.Fatalf("ground truth %s has no findings", path)
		}
		doc.Findings = findings
	}
	blocking := make([]protocol.Finding, 0, len(doc.Findings))
	for i := range doc.Findings {
		f := doc.Findings[i]
		if f.Severity == "" || f.Severity == protocol.SeverityBlocking {
			if f.Severity == "" {
				f.Severity = protocol.SeverityBlocking
			}
			blocking = append(blocking, f)
		}
	}
	if len(blocking) != 0 {
		doc.Findings = blocking
	}
	return doc
}

func findCandidateClustersFile(root string) (string, bool) {
	var found string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error { //nolint:gosec // G703: corpus dir comes from explicit CR_CAPTURE_CORPUS_DIR test env
		if walkErr != nil || entry.IsDir() {
			return nil //nolint:nilerr // best-effort discovery for optional env corpus
		}
		if entry.Name() == "candidate-clusters.json" && found == "" {
			found = path
		}
		return nil
	})
	return found, found != ""
}

func assertCommittedCandidateClustersFixture(t *testing.T, fx *prepassFixture) {
	t.Helper()
	// The committed candidate-clusters fixture (when present) must match the
	// zero-token replay shape and retain all 34 anchors.
	snapshotPath := filepath.Join(prepassModuleRoot(t), "testdata", "prepass", "candidate-clusters.json")
	data, readErr := os.ReadFile(snapshotPath)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return
		}
		t.Fatalf("read committed candidate-clusters.json fixture: %v", readErr)
	}
	decoded, decodeErr := replay.DecodeCandidateClusters(data)
	if decodeErr != nil {
		t.Fatalf("decode committed candidate-clusters.json fixture: %v", decodeErr)
	}
	if decoded.SnapshotVersion != replay.CandidateClustersSnapshotV2 {
		t.Fatalf("committed candidate-clusters fixture snapshot_version = %d, want 2", decoded.SnapshotVersion)
	}
	if int64(len(data)) > replay.MaxFileBytes {
		t.Fatalf("committed candidate-clusters fixture size = %d > 512 KiB", len(data))
	}
	var batchDoc struct {
		Batches []json.RawMessage `json:"batches"`
	}
	if jsonErr := json.Unmarshal(data, &batchDoc); jsonErr != nil {
		t.Fatalf("parse committed candidate-clusters batches: %v", jsonErr)
	}
	if len(batchDoc.Batches) == 0 || len(batchDoc.Batches) > 5 {
		t.Fatalf("committed candidate-clusters batches = %d, want 1..5", len(batchDoc.Batches))
	}
	clusters := make([]CandidateCluster, 0, len(decoded.Clusters))
	for i := range decoded.Clusters {
		c := CandidateCluster{ClusterID: decoded.Clusters[i].ClusterID}
		for j := range decoded.Clusters[i].Candidates {
			var cand RawCandidate
			if candErr := json.Unmarshal(decoded.Clusters[i].Candidates[j], &cand); candErr != nil {
				t.Fatalf("decode committed candidate: %v", candErr)
			}
			c.Candidates = append(c.Candidates, cand)
		}
		clusters = append(clusters, c)
	}
	for i := range fx.Anchors {
		if !fixtureAnchorRetained(&fx.Anchors[i], clusters) {
			t.Fatalf("committed candidate-clusters fixture dropped anchor %s", fx.Anchors[i].ID)
		}
	}
}

// TestPrepassFixtureFullCorpusEnvBacktest is optional and runs only when both
// CR_CAPTURE_CORPUS_DIR and CR_REPLAY_GROUND_TRUTH are provided.
func TestPrepassFixtureFullCorpusEnvBacktest(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("CR_CAPTURE_CORPUS_DIR"))
	groundTruthPath := strings.TrimSpace(os.Getenv("CR_REPLAY_GROUND_TRUTH"))
	if corpusDir == "" || groundTruthPath == "" {
		t.Skip("set CR_CAPTURE_CORPUS_DIR and CR_REPLAY_GROUND_TRUTH to validate the full local captured corpus")
	}
	corpusDir = resolveCorpusPath(t, corpusDir)
	reports := loadCorpusReportsFromDir(t, corpusDir)
	if len(reports) == 0 {
		t.Fatal("captured corpus has no lens reports")
	}
	groundTruth := loadCorpusGroundTruth(t, groundTruthPath)
	if len(groundTruth.Findings) != 34 {
		t.Fatalf("historical ground truth blocking findings = %d, want 34", len(groundTruth.Findings))
	}
	anchors := groundTruth.Findings

	var netDiff string
	if groundTruth.TreeSHA != "" && groundTruth.BaseTreeSHA != "" {
		repoRoot := prepassModuleRoot(t)
		treeFS, err := snapshot.OpenTreeFS(t.Context(), repoRoot, groundTruth.TreeSHA)
		if err != nil {
			t.Fatalf("open TreeFS for corpus tree_sha %s: %v", groundTruth.TreeSHA, err)
		}
		defer func() { _ = treeFS.Close() }()
		oldTreeFS, err := snapshot.OpenTreeFS(t.Context(), repoRoot, groundTruth.BaseTreeSHA)
		if err != nil {
			t.Fatalf("open OldTreeFS for corpus base_tree_sha %s: %v", groundTruth.BaseTreeSHA, err)
		}
		defer func() { _ = oldTreeFS.Close() }()
		netDiff = gitDiffBetweenTrees(t, repoRoot, groundTruth.BaseTreeSHA, groundTruth.TreeSHA)
		// Normalize, validate, and cluster with the real historical snapshot.
		opts := &LeadPrepassOptions{TreeFS: treeFS, OldTreeFS: oldTreeFS, NetDiff: netDiff}
		preFunnel := runLeadPrepassWithFunnel(reports, opts, false)
		missing := make([]string, 0)
		for i := range anchors {
			if !fixtureAnchorRetained(&anchors[i], preFunnel.Clusters) {
				missing = append(missing, fmt.Sprintf("%s %s:%d-%d", anchors[i].ID, anchors[i].File, anchors[i].StartLine, anchors[i].EndLine))
			}
		}
		if len(missing) > 0 {
			t.Fatalf("full corpus replay dropped historical blocking clusters before batching: %v", missing)
		}
	}

	assertCapturedCandidateClustersFile(t, corpusDir, anchors)
}

func assertCapturedCandidateClustersFile(t *testing.T, corpusDir string, anchors []protocol.Finding) {
	t.Helper()
	snapshotPath, ok := findCandidateClustersFile(corpusDir)
	if !ok {
		return
	}
	data, err := os.ReadFile(filepath.Clean(snapshotPath))
	if err != nil {
		t.Fatalf("read captured candidate-clusters.json: %v", err)
	}
	if int64(len(data)) > replay.MaxFileBytes {
		t.Fatalf("captured candidate-clusters.json size=%d > 512 KiB", len(data))
	}
	decoded, err := replay.DecodeCandidateClusters(data)
	if err != nil {
		t.Fatalf("decode captured candidate-clusters.json: %v", err)
	}
	if decoded.SnapshotVersion != replay.CandidateClustersSnapshotV2 {
		t.Fatalf("captured candidate-clusters snapshot_version=%d, want 2", decoded.SnapshotVersion)
	}
	var batchDoc struct {
		Batches []json.RawMessage `json:"batches"`
	}
	if err = json.Unmarshal(data, &batchDoc); err != nil {
		t.Fatalf("parse captured candidate-clusters batches: %v", err)
	}
	if len(batchDoc.Batches) > 5 {
		t.Fatalf("captured Round 1 batches=%d, want <=5 (historical 10 -> <=5)", len(batchDoc.Batches))
	}
	clusters := make([]CandidateCluster, 0, len(decoded.Clusters))
	for i := range decoded.Clusters {
		c := CandidateCluster{ClusterID: decoded.Clusters[i].ClusterID}
		for j := range decoded.Clusters[i].Candidates {
			var cand RawCandidate
			if candErr := json.Unmarshal(decoded.Clusters[i].Candidates[j], &cand); candErr != nil {
				t.Fatalf("decode captured candidate: %v", candErr)
			}
			c.Candidates = append(c.Candidates, cand)
		}
		clusters = append(clusters, c)
	}
	for i := range anchors {
		if !fixtureAnchorRetained(&anchors[i], clusters) {
			t.Fatalf("captured candidate-clusters.json dropped historical blocking cluster %s (%s:%d-%d)",
				anchors[i].ID, anchors[i].File, anchors[i].StartLine, anchors[i].EndLine)
		}
	}
}

func gitDiffBetweenTrees(t *testing.T, repoRoot, baseTree, tree string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-C", repoRoot, "diff", "--no-color", baseTree, tree)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git diff %s %s: %v", baseTree, tree, err)
	}
	return string(out)
}
