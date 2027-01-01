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
	sessionsDirName        = "sessions"
	roleHunter             = "hunter"
	roleSpecContract       = "spec_contract"
	leadRoleName           = "lead_reviewer"
	lensIDSpec             = "spec"
	lensIDVerification     = "verification"
	statusError            = "error"
	verificationTestsScope = "tests"
	pyprojectManifest      = "pyproject.toml"
	gitlabCIPath           = ".gitlab-ci.yml"
	kib                    = 1024
	window200K             = 200000
	window128K             = 131072
	window64K              = runner.ContextWindow64K
	leadMaxTitleRunes      = 80
	leadMaxSummaryBytes    = 400
	hunterMaxTurns         = 6
	falsifierMaxTurns      = 4
	specContractMaxTurns   = 3
)

// LeadRound1JSONSchema enforces strict structured JSON for Stage 2 Falsifier output.
const LeadRound1JSONSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["new_findings", "suppressed_by_precedent"],
  "properties": {
    "new_findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["lenses", "severity", "file", "start_line", "end_line", "title", "summary", "evidence", "rule_or_spec_ref", "requires_verification", "verification_level"],
        "properties": {
          "lenses": { "type": "array", "items": { "type": "string" } },
          "severity": { "type": "string", "enum": ["blocking", "advisory"] },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" },
          "title": { "type": "string" },
          "summary": { "type": "string" },
          "evidence": { "type": "string" },
          "rule_or_spec_ref": { "type": "string" },
          "requires_verification": { "type": "boolean" },
          "verification_level": { "type": "string", "enum": ["none", "existing_checks", "new_regression_test"] }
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

func normalizeLeadFindingSummary(raw string) string {
	return truncateUTF8Bytes(collapseWhitespace(raw), leadMaxSummaryBytes)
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
