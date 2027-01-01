package bench

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

// Preset names supported by cr bench suite.
const (
	PresetDistributed12 = "distributed-12"
	PresetDistributed54 = "distributed-54"
	PresetAll           = "all"
)

const (
	statusCompleted     = "completed"
	statusGradingFailed = "grading_failed"
	statusJudgeFailed   = "judge_failed"
	statusSkippedBudget = "skipped_budget"
	statusFailed        = "failed"
	scopeProxyObserved  = "proxy_observed"
	seatbeltMechanism   = "seatbelt"
	baseTagName         = "greptile-base"
)

// Task is one normalized row from validation-bench-v0.1.jsonl.
type Task struct {
	Task         string `json:"task"`
	Repo         string `json:"repo"`
	PR           int    `json:"pr"`
	URL          string `json:"url"`
	BaseSHA      string `json:"base_sha"`
	HeadSHA      string `json:"head_sha"`
	MergeBaseSHA string `json:"merge_base_sha"`
	MergedAt     string `json:"merged_at"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	ChangedFiles int    `json:"changed_files"`
	Snapshot     string `json:"snapshot"`
	Bugs         []Bug  `json:"bugs"`
}

// Bug is a validation-bench task bug annotation.
type Bug struct {
	ID          string        `json:"id"`
	Severity    string        `json:"severity"`
	Category    string        `json:"category"`
	Description string        `json:"description"`
	Locations   []BugLocation `json:"locations"`
}

// BugLocation uses the validation-bench bugs JSON field names.
type BugLocation struct {
	FilePath  string `json:"file_path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// GroundTruth is one row from ground-truth-v0.1.jsonl.
type GroundTruth struct {
	Task   string  `json:"task"`
	Issues []Issue `json:"issues"`
}

// Issue is a ground-truth annotated defect.
type Issue struct {
	IssueID       string          `json:"issueId"` //nolint:tagliatelle // Validation Bench JSON uses camelCase
	Description   string          `json:"description"`
	Category      string          `json:"category"`
	Severity      string          `json:"severity"`
	Locations     []IssueLocation `json:"locations"`
	CommentBodies []string        `json:"commentBodies"` //nolint:tagliatelle // Validation Bench JSON uses camelCase
}

// IssueLocation uses the ground-truth JSON camelCase field names.
type IssueLocation struct {
	FilePath  string `json:"filePath"`  //nolint:tagliatelle // Validation Bench JSON uses camelCase
	StartLine int    `json:"startLine"` //nolint:tagliatelle // Validation Bench JSON uses camelCase
	EndLine   int    `json:"endLine"`   //nolint:tagliatelle // Validation Bench JSON uses camelCase
}

// Audit summarizes hermetic egress observations.
type Audit struct {
	ContactedHosts        []string `json:"contacted_hosts"`
	BlockedEgressAttempts int64    `json:"blocked_egress_attempts"`
	BlockedEgressScope    string   `json:"blocked_egress_scope"`
}

// Result is one per-PR suite result entry.
type Result struct {
	TaskID                  string             `json:"task_id"`
	Repo                    string             `json:"repo"`
	PR                      int                `json:"pr"`
	Status                  string             `json:"status"`
	CostUSD                 float64            `json:"cost_usd"`
	CostAccuracy            string             `json:"cost_accuracy"`
	Comments                int                `json:"comments"`
	Issues                  int                `json:"issues"`
	Found                   int                `json:"found"`
	IssuesP0                int                `json:"issues_p0"`
	IssuesP1                int                `json:"issues_p1"`
	FoundP0                 int                `json:"found_p0"`
	FoundP1                 int                `json:"found_p1"`
	IssuesP2                int                `json:"issues_p2"`
	FoundP2                 int                `json:"found_p2"`
	MatchedComments         int                `json:"matched_comments"`
	UnmatchedComments       int                `json:"unmatched_comments"`
	JudgedTruePositives     int                `json:"judged_true_positives"`
	UnjudgedComments        int                `json:"unjudged_comments"`
	MatchedIssueIDs         []string           `json:"matched_issue_ids"`
	UnmatchedCommentsDetail []UnmatchedComment `json:"unmatched_comments_detail"`
	Error                   string             `json:"error"`
	DurationMs              int64              `json:"duration_ms"`
	CommentsList            []Comment          `json:"-"`
	ReviewCostUSD           float64            `json:"-"`
	ReviewCostKnown         bool               `json:"-"`
	ReviewMissingCalls      int                `json:"-"`
	GraderCostUSD           float64            `json:"-"`
	GraderCostKnown         bool               `json:"-"`
	GraderMissingCalls      int                `json:"-"`
}

// UnmatchedComment is an unmatched review comment detail.
type UnmatchedComment struct {
	FilePath string `json:"file_path"`
	Line     int    `json:"line"`
	Severity string `json:"severity"`
	Body     string `json:"body"`
}

// SuiteReport is the structured cr bench suite report.
type SuiteReport struct {
	SchemaVersion       int      `json:"schema_version"`
	Preset              string   `json:"preset"`
	Tier                string   `json:"tier"`
	TierRequested       string   `json:"tier_requested"`
	Runner              string   `json:"runner"`
	Runners             []string `json:"runners"`
	Grader              string   `json:"grader"`
	GraderRunner        string   `json:"grader_runner"`
	GraderModel         string   `json:"grader_model"`
	JudgeRunner         string   `json:"judge_runner"`
	JudgeModel          string   `json:"judge_model"`
	Hermetic            bool     `json:"hermetic"`
	HermeticMode        string   `json:"hermetic_mode"`
	Blind               bool     `json:"blind"`
	BudgetHalted        bool     `json:"budget_halted"`
	BudgetHaltedReason  string   `json:"budget_halted_reason"`
	BudgetOverrunUSD    float64  `json:"budget_overrun_usd"`
	MaxCostUSD          *float64 `json:"max_cost_usd"`
	ReservePerPRUSD     float64  `json:"reserve_per_pr_usd"`
	TotalCostUSD        float64  `json:"total_cost_usd"`
	CostAccuracy        string   `json:"cost_accuracy"`
	CompletedPRs        int      `json:"completed_prs"`
	FailedPRs           int      `json:"failed_prs"`
	SkippedBudgetPRs    int      `json:"skipped_budget_prs"`
	P0P1Recall          *float64 `json:"p0_p1_recall"`
	OverallRecall       *float64 `json:"overall_recall"`
	RawPrecision        *float64 `json:"raw_precision"`
	JudgedPrecision     *float64 `json:"judged_precision"`
	F1                  *float64 `json:"f1"`
	UnmatchedComments   int      `json:"unmatched_comments"`
	JudgedTruePositives int      `json:"judged_true_positives"`
	UnjudgedComments    int      `json:"unjudged_comments"`
	Audit               Audit    `json:"audit"`
	Results             []Result `json:"results"`
}

// LoadDataset loads validation-bench and ground-truth JSONL files from dataDir.
func LoadDataset(dataDir string) ([]Task, map[string]GroundTruth, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dataDir))
	if cleanDir == "" || cleanDir == "." && strings.TrimSpace(dataDir) == "" {
		return nil, nil, errors.New("data dir is required")
	}
	tasks, err := loadTasksFile(filepath.Join(cleanDir, "validation-bench-v0.1.jsonl"))
	if err != nil {
		return nil, nil, err
	}
	truths, err := loadGroundTruthFile(filepath.Join(cleanDir, "ground-truth-v0.1.jsonl"))
	if err != nil {
		return nil, nil, err
	}
	for i := range tasks {
		task := &tasks[i]
		if _, ok := truths[task.Task]; !ok {
			return nil, nil, fmt.Errorf("ground truth missing task %q", task.Task)
		}
	}
	return tasks, truths, nil
}

func loadTasksFile(path string) ([]Task, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open validation-bench jsonl: %w", err)
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	tasks := []Task{}
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var task Task
		if err := json.Unmarshal(line, &task); err != nil {
			return nil, fmt.Errorf("%s:%d: invalid JSON: %w", path, lineNo, err)
		}
		if strings.TrimSpace(task.Task) == "" || strings.TrimSpace(task.Repo) == "" || task.PR <= 0 ||
			strings.TrimSpace(task.MergeBaseSHA) == "" || strings.TrimSpace(task.HeadSHA) == "" || task.ChangedFiles < 0 {
			return nil, fmt.Errorf("%s:%d: missing required task fields", path, lineNo)
		}
		tasks = append(tasks, task)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return tasks, nil
}

func loadGroundTruthFile(path string) (map[string]GroundTruth, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open ground truth jsonl: %w", err)
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	out := map[string]GroundTruth{}
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var gt GroundTruth
		if err := json.Unmarshal(line, &gt); err != nil {
			return nil, fmt.Errorf("%s:%d: invalid JSON: %w", path, lineNo, err)
		}
		if strings.TrimSpace(gt.Task) == "" {
			return nil, fmt.Errorf("%s:%d: missing task field", path, lineNo)
		}
		for i := range gt.Issues {
			if strings.TrimSpace(gt.Issues[i].IssueID) == "" || strings.TrimSpace(gt.Issues[i].Description) == "" {
				return nil, fmt.Errorf("%s:%d: issue %d missing issueId/description", path, lineNo, i)
			}
		}
		out[gt.Task] = gt
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return out, nil
}

// FilterTasks applies preset, tasks, repos, max-files, stable sorting, and limit.
func FilterTasks(tasks []Task, presetName, tasksCSV, reposCSV string, maxFiles, limit int) (selected []Task, warnings []string) {
	preset := presetSet(presetName)
	wantedTasks := csvSet(tasksCSV)
	wantedRepos := csvSet(reposCSV)
	var out []Task
	for i := range tasks {
		t := &tasks[i]
		if preset != nil && !preset[t.Task] {
			continue
		}
		if wantedTasks != nil && !wantedTasks[t.Task] {
			continue
		}
		if wantedRepos != nil && !wantedRepos[t.Repo] {
			continue
		}
		if maxFiles > 0 && t.ChangedFiles > maxFiles {
			continue
		}
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b Task) int { return strings.Compare(a.Task, b.Task) })
	for id := range wantedTasks {
		if !slices.ContainsFunc(tasks, func(t Task) bool { return t.Task == id }) {
			warnings = append(warnings, fmt.Sprintf("unknown task id %q", id))
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, warnings
}

func csvSet(raw string) map[string]bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	out := map[string]bool{}
	for part := range strings.SplitSeq(trimmed, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out[v] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func presetSet(name string) map[string]bool {
	switch strings.TrimSpace(name) {
	case PresetAll:
		return nil
	case PresetDistributed54:
		return setFromSlice(presetDistributed54)
	default:
		return setFromSlice(presetDistributed12)
	}
}

func setFromSlice(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}

// ValidatePreset validates the preset flag value.
func ValidatePreset(name string) error {
	switch strings.TrimSpace(name) {
	case PresetDistributed12, PresetDistributed54, PresetAll:
		return nil
	default:
		return fmt.Errorf("invalid --preset %q (must be distributed-12, distributed-54, or all)", name)
	}
}

// AggregateResultMetrics computes suite-level metrics from result entries.
//
//nolint:gocognit // metric aggregation has explicit null/status branches
func AggregateResultMetrics(report *SuiteReport) {
	var sumFound, sumIssues, sumFoundP0, sumFoundP1, sumIssuesP0, sumIssuesP1, sumComments, sumMatched int
	var sumJudged, sumUnjudged int
	var recallSum float64
	var recallCount int
	var unjudgedSeen bool
	gradingValid := 0
	for i := range report.Results {
		r := &report.Results[i]
		if r.Status == statusCompleted {
			report.CompletedPRs++
		} else if r.Status != statusSkippedBudget {
			report.FailedPRs++
		}
		if r.Status == statusSkippedBudget {
			continue
		}
		report.TotalCostUSD += r.CostUSD
		if r.Status == statusCompleted || r.Status == statusJudgeFailed {
			gradingValid++
			sumFound += r.Found
			sumIssues += r.Issues
			sumFoundP0 += r.FoundP0
			sumFoundP1 += r.FoundP1
			sumIssuesP0 += r.IssuesP0
			sumIssuesP1 += r.IssuesP1
			sumComments += r.Comments
			sumMatched += r.MatchedComments
			sumJudged += r.JudgedTruePositives
			sumUnjudged += r.UnjudgedComments
			if r.UnjudgedComments > 0 || r.Status == statusJudgeFailed {
				unjudgedSeen = true
			}
			if r.Issues > 0 {
				recallSum += float64(r.Found) / float64(r.Issues)
				recallCount++
			}
		} else {
			sumUnjudged += r.UnjudgedComments
			if r.JudgedTruePositives > 0 || r.Status == statusJudgeFailed {
				unjudgedSeen = true
			}
		}
	}
	if recallCount > 0 {
		v := recallSum / float64(recallCount)
		report.OverallRecall = &v
	}
	if denom := sumIssuesP0 + sumIssuesP1; denom > 0 {
		v := float64(sumFoundP0+sumFoundP1) / float64(denom)
		report.P0P1Recall = &v
	}
	if sumComments > 0 {
		v := float64(sumMatched) / float64(sumComments)
		report.RawPrecision = &v
	}
	report.UnmatchedComments = 0
	for i := range report.Results {
		if report.Results[i].Status == statusCompleted || report.Results[i].Status == statusJudgeFailed {
			report.UnmatchedComments += report.Results[i].UnmatchedComments
		}
	}
	report.JudgedTruePositives = sumJudged
	report.UnjudgedComments = sumUnjudged
	if report.JudgedPrecision != nil {
		_ = report.JudgedPrecision
	}
	computeJudgedPrecision(report, gradingValid, sumComments, sumMatched, sumJudged, unjudgedSeen)
}

func computeJudgedPrecision(report *SuiteReport, gradingValid, sumComments, sumMatched, sumJudged int, anyFailed bool) {
	if report.JudgeModel == "" || gradingValid == 0 || anyFailed || sumComments == 0 {
		report.JudgedPrecision = nil
		report.F1 = nil
		return
	}
	v := float64(sumMatched+sumJudged) / float64(sumComments)
	report.JudgedPrecision = &v
	if report.P0P1Recall != nil && *report.P0P1Recall+v > 0 {
		f1 := 2 * (*report.P0P1Recall) * v / (*report.P0P1Recall + v)
		if !math.IsNaN(f1) && !math.IsInf(f1, 0) {
			report.F1 = &f1
		}
	}
}

// SuiteTier matches effective protocol tier string.
func SuiteTier(tier protocol.ReviewTier) string {
	if tier == "" {
		return string(protocol.ReviewTierBase)
	}
	return string(tier)
}
