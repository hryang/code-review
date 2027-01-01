package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/telemetry"
)

const (
	sessionsDirName             = "sessions"
	roleHunter                  = "hunter"
	roleSpecContract            = "spec_contract"
	leadRoleName                = "lead_reviewer"
	lensIDSpec                  = "spec"
	lensIDVerification          = "verification"
	statusError                 = "error"
	verificationTestsScope      = "tests"
	pyprojectManifest           = "pyproject.toml"
	gitlabCIPath                = ".gitlab-ci.yml"
	kib                         = 1024
	window200K                  = 200000
	window128K                  = 131072
	window64K                   = runner.ContextWindow64K
	leadMaxTitleRunes           = 80
	leadMaxSummaryBytes         = 750
	leadMaxFixBytes             = 300
	leadMaxFailureScenarioBytes = 300
	lensIDCorrectness           = "correctness"
	fieldEndLine                = "end_line"
	fieldFile                   = "file"
	fieldStartLine              = "start_line"
	fieldTitle                  = "title"
	falsifierMaxTurns           = 4
	leadRound2MaxTurns          = 4
	specContractMaxTurns        = 3
)

// LeadRound1JSONSchema enforces strict structured JSON for Stage 2 Falsifier output.
const LeadRound1JSONSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["new_findings", "refutations", "merges", "suppressed_by_precedent"],
  "properties": {
    "new_findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["lenses", "severity", "file", "start_line", "end_line", "title", "summary", "failure_scenario", "verdict", "impact", "source_cluster_ids", "evidence", "rule_or_spec_ref", "requires_verification", "verification_level"],
        "properties": {
          "lenses": { "type": "array", "items": { "type": "string" } },
          "severity": { "type": "string", "enum": ["blocking", "advisory"] },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" },
          "title": { "type": "string" },
          "summary": { "type": "string" },
          "failure_scenario": { "type": "string" },
          "verdict": { "type": "string", "enum": ["confirmed", "plausible"] },
          "impact": { "type": "string", "enum": ["crash", "data_loss", "security", "correctness", "maintainability"] },
          "source_cluster_ids": { "type": "array", "items": { "type": "string" } },
          "evidence": { "type": "string" },
          "rule_or_spec_ref": { "type": "string" },
          "requires_verification": { "type": "boolean" },
          "verification_level": { "type": "string", "enum": ["none", "existing_checks", "new_regression_test"] }
        }
      }
    },
    "refutations": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["cluster_id", "file", "start_line", "end_line", "title", "reason", "basis"],
        "properties": {
          "cluster_id": { "type": "string" },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" },
          "title": { "type": "string" },
          "reason": { "type": "string" },
          "basis": { "type": "string", "enum": ["guard_line", "type_guarantee", "adr_quote", "no_mechanism"] },
          "guard_ref": { "type": "string" }
        }
      }
    },
    "merges": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["target_cluster_id", "target_title", "source_cluster_ids", "mechanism_same", "trigger_same", "fix_same"],
        "properties": {
          "target_cluster_id": { "type": "string" },
          "target_title": { "type": "string" },
          "source_cluster_ids": { "type": "array", "items": { "type": "string" } },
          "mechanism_same": { "type": "boolean" },
          "trigger_same": { "type": "boolean" },
          "fix_same": { "type": "boolean" }
        }
      }
    },
    "suppressed_by_precedent": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["cluster_id", "precedent_id", "lens", "reason"],
        "properties": {
          "cluster_id": { "type": "string" },
          "precedent_id": { "type": "string" },
          "lens": { "type": "string" },
          "reason": { "type": "string" },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" }
        }
      }
    }
  }
}`

// LeadRound2JSONSchema enforces strict structured JSON for Stage 3 Round 2..N verification output.
const LeadRound2JSONSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["finding_updates", "delta_new_findings", "suppressed_by_precedent"],
  "properties": {
    "finding_updates": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["finding_id", "next_status", "reviewer_note"],
        "properties": {
          "finding_id": { "type": "string" },
          "next_status": { "type": "string", "enum": ["open", "partial", "fixed", "rebuttal_accepted", "escalated", "overruled", "exempted"] },
          "reviewer_note": { "type": "string" },
          "nominate_precedent": {
            "type": "object",
            "additionalProperties": false,
            "required": ["suggested_id", "kind", "suggested_scope", "rationale"],
            "properties": {
              "suggested_id": { "type": "string" },
              "kind": { "type": "string", "enum": ["rule", "exemption"] },
              "suggested_scope": { "type": "array", "items": { "type": "string" } },
              "rationale": { "type": "string" }
            }
          }
        }
      }
    },
    "delta_new_findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["lenses", "severity", "file", "start_line", "end_line", "title", "summary", "evidence", "rule_or_spec_ref", "requires_verification", "verification_level", "is_downstream_breakage"],
        "properties": {
          "lenses": { "type": "array", "items": { "type": "string" } },
          "severity": { "type": "string", "enum": ["blocking", "advisory"] },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" },
          "title": { "type": "string" },
          "summary": { "type": "string" },
          "failure_scenario": { "type": "string" },
          "priority": { "type": "integer", "minimum": 0, "maximum": 2 },
          "confidence": { "type": "number", "minimum": 0, "maximum": 1 },
          "evidence": { "type": "string" },
          "rule_or_spec_ref": { "type": "string" },
          "requires_verification": { "type": "boolean" },
          "verification_level": { "type": "string", "enum": ["none", "existing_checks", "new_regression_test"] },
          "is_downstream_breakage": { "type": "boolean" }
        }
      }
    },
    "suppressed_by_precedent": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["precedent_id", "lens", "reason"],
        "properties": {
          "precedent_id": { "type": "string" },
          "lens": { "type": "string" },
          "reason": { "type": "string" },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" }
        }
      }
    }
  }
}`

var (
	hunkNewStartRE = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)
	gitSHAPattern  = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
)

func fsReadFileFallback(fullPath string) ([]byte, error) {
	return os.ReadFile(filepath.Clean(fullPath))
}

func parseHunkNewStart(line string) (int, bool) {
	m := hunkNewStartRE.FindStringSubmatch(line)
	if len(m) != 2 {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil && n > 0
}

func looksLikeGitObjectSHA(s string) bool {
	return gitSHAPattern.MatchString(strings.TrimSpace(s))
}

func collapseWhitespace(raw string) string {
	return strings.Join(strings.Fields(raw), " ")
}

func truncateUTF8Bytes(raw string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(raw) <= maxBytes {
		return raw
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut]
}

func normalizeLeadFindingTitle(raw string) string {
	collapsed := collapseWhitespace(raw)
	runes := []rune(collapsed)
	if len(runes) <= leadMaxTitleRunes {
		return collapsed
	}
	return string(runes[:leadMaxTitleRunes])
}

func splitSummaryFixParts(raw string) (prefix, tail string, hasFix bool) {
	collapsed := collapseWhitespace(raw)
	before, after, ok := strings.CutLast(collapsed, "Fix:")
	if !ok {
		return collapsed, "", false
	}
	return strings.TrimSpace(before), strings.TrimSpace(after), true
}

func truncateUTF8WithEllipsis(raw string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(raw) <= maxBytes {
		return raw
	}
	if maxBytes <= 3 {
		return truncateUTF8Bytes(raw, maxBytes)
	}
	return truncateUTF8Bytes(raw, maxBytes-3) + "..."
}

func normalizeFailureScenario(raw string) string {
	return truncateUTF8Bytes(collapseWhitespace(raw), leadMaxFailureScenarioBytes)
}

func summaryHasFixTail(raw string) bool {
	_, tail, hasFix := splitSummaryFixParts(raw)
	return hasFix && strings.TrimSpace(tail) != ""
}

func normalizeLeadFindingSummary(raw string) string {
	collapsed := collapseWhitespace(raw)
	prefix, tail, hasFix := splitSummaryFixParts(collapsed)
	if !hasFix {
		return truncateUTF8Bytes(collapsed, leadMaxSummaryBytes)
	}
	if len(tail) > leadMaxFixBytes {
		tail = truncateUTF8WithEllipsis(tail, leadMaxFixBytes)
	}
	fixPart := "Fix: " + tail
	if strings.TrimSpace(tail) == "" {
		fixPart = "Fix:"
	}
	prefixBudget := leadMaxSummaryBytes - len(fixPart)
	if prefixBudget > 1 {
		prefix = truncateUTF8Bytes(prefix, prefixBudget-1)
	} else {
		prefix = ""
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return fixPart
	}
	return prefix + " " + fixPart
}

func extractCleanJSON(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if s := string(trimmed); strings.HasPrefix(s, "```") {
		if _, after, ok := strings.Cut(s, "\n"); ok {
			inner := strings.TrimSpace(after)
			if before, ok := strings.CutSuffix(inner, "```"); ok {
				trimmed = bytes.TrimSpace([]byte(before))
			}
		}
	}
	if json.Valid(trimmed) {
		return trimmed
	}
	start := bytes.IndexByte(trimmed, '{')
	end := bytes.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		cand := bytes.TrimSpace(trimmed[start : end+1])
		if json.Valid(cand) {
			return cand
		}
	}
	return trimmed
}

func runWithZeroToolFallback(
	ctx context.Context,
	r protocol.Runner,
	req *protocol.RunRequest,
	stageLabel string,
) (res protocol.RunResult, retried bool, err error) {
	first, firstErr := runner.RunWithSchemaRetry(ctx, r, *req)
	res = first.RunResult
	retried = first.Retried
	if firstErr == nil {
		return res, retried, nil
	}
	if req.DisableTools || (!errors.Is(firstErr, runner.ErrMaxTurns) && !errors.Is(firstErr, runner.ErrTimeout)) {
		return res, retried, firstErr
	}
	rescueReq := *req
	rescueReq.DisableTools = true
	switch {
	case req.StructuredMaxTurns > 1:
		rescueReq.MaxTurns = req.StructuredMaxTurns
	case req.DisableTools && req.MaxTurns > 1:
		rescueReq.MaxTurns = req.MaxTurns
	default:
		rescueReq.MaxTurns = 1
	}
	rescueReq.Effort = protocol.ReasoningEffortNone
	rescueReq.Prompt = req.Prompt + "\n\n[FINALIZE_NOW]\nPrevious " + stageLabel +
		" run hit its turn/time cap. Do NOT call any tools. Immediately output ONLY a valid JSON object matching the required schema based strictly on what is in this prompt.\n"
	second, secondErr := runner.RunWithSchemaRetry(ctx, r, rescueReq)
	sumTokens(&second.Tokens, &first.Tokens)
	second.Duration += first.Duration
	if secondErr != nil {
		return second.RunResult, true, fmt.Errorf("%s failed after zero-tool finalize: %w", stageLabel, secondErr)
	}
	return second.RunResult, true, nil
}

func sumTokens(dst, src *protocol.TokenUsage) {
	if dst == nil || src == nil {
		return
	}
	dst.InputTokens += src.InputTokens
	dst.UncachedInputTokens += src.UncachedInputTokens
	dst.CacheWriteTokens += src.CacheWriteTokens
	dst.CachedInputTokens += src.CachedInputTokens
	dst.OutputTokens += src.OutputTokens
	dst.NumTurns += src.NumTurns
	dst.CostUSD += src.CostUSD
	if dst.CostAccuracy == "" {
		dst.CostAccuracy = src.CostAccuracy
	}
}

func classifyTelemetryRunnerStatus(runErr error, retried bool) telemetry.RunnerStatus {
	if runErr == nil {
		if retried {
			return telemetry.RunnerStatusSchemaRetryOK
		}
		return telemetry.RunnerStatusOK
	}
	if errors.Is(runErr, runner.ErrSchemaValidation) {
		return telemetry.RunnerStatusSchemaRetryFailed
	}
	if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, runner.ErrTimeout) {
		return telemetry.RunnerStatusTimeout
	}
	return telemetry.RunnerStatusError
}

func packageDirOf(relPath string) string {
	norm := normalizeRepoPath(relPath)
	if norm == "" {
		return "."
	}
	dir := path.Dir(norm)
	if dir == "" {
		return "."
	}
	return dir
}
