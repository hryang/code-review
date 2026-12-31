package reviewer

import (
	"fmt"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

// HunterOutputSchema is the strict JSON Schema emitted directly by Stage 1 Hunters
// (and global spec_contract checks).
const HunterOutputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["findings"],
  "properties": {
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["dimension", "priority", "confidence", "file", "start_line", "end_line", "title", "summary", "evidence", "rule_or_spec_ref", "verification_level"],
        "properties": {
          "dimension": { "type": "string", "enum": ["correctness", "security", "architecture", "spec", "standards"] },
          "priority": { "type": "integer", "enum": [0, 1, 2] },
          "confidence": { "type": "number" },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" },
          "title": { "type": "string" },
          "summary": { "type": "string" },
          "evidence": { "type": "string" },
          "rule_or_spec_ref": { "type": "string" },
          "verification_level": { "type": "string", "enum": ["new_regression_test", "existing_checks", "none"] }
        }
      }
    }
  }
}`

// HunterFinding is one typed candidate defect emitted by a Stage 1 Hunter.
type HunterFinding struct {
	Dimension         string                     `json:"dimension"`
	Priority          int                        `json:"priority"`
	Confidence        float64                    `json:"confidence"`
	File              string                     `json:"file"`
	StartLine         int                        `json:"start_line"`
	EndLine           int                        `json:"end_line"`
	Title             string                     `json:"title"`
	Summary           string                     `json:"summary"`
	Evidence          string                     `json:"evidence"`
	RuleOrSpecRef     string                     `json:"rule_or_spec_ref"`
	VerificationLevel protocol.VerificationLevel `json:"verification_level"`
}

// HunterOutput is the top-level JSON envelope returned by a Stage 1 Hunter.
type HunterOutput struct {
	Findings []HunterFinding `json:"findings"`
}

func buildHunterPrompt(plan *ChangePlan, lcu *LogicalChangeUnit, allowTools bool) string {
	var b strings.Builder
	b.WriteString("<cr_hunter version=\"2\">\n")
	b.WriteString("You are a senior code reviewer auditing a single Logical Change Unit (LCU) against a frozen repository snapshot.\n")
	fmt.Fprintf(&b, "base_ref: %s\ntree_sha: %s\nlcu_id: %s\nkind: %s\n", plan.BaseRef, plan.TreeSHA, lcu.ID, lcu.Kind)
	if len(plan.SpecPaths) > 0 {
		WriteStringList(&b, "spec_paths", plan.SpecPaths)
	}
	b.WriteString("\n[DIFF-INTRODUCED CAUSALITY & QUALITY RUBRIC]\n")
	b.WriteString("1. ONLY report discrete, actionable defects introduced or made newly reachable by changed lines in <cr_diff>.\n")
	b.WriteString("2. NEVER report pre-existing issues in untouched readonly_reference=\"true\" <cr_scope> or <cr_callers> blocks unless a changed line causes or exposes the breakage — and then cite BOTH the changed file:line and the affected caller file:line.\n")
	b.WriteString("3. Priority: 0 = universal critical failure (data loss/corruption, crash on common path, security vulnerability, silent false-green); 1 = real behavioral bug/race/broken contract the author would definitely fix; 2 = concrete edge-case/degraded-behavior/minor engineering payoff. Ignore pure style nits unless violating documented rules.\n")
	b.WriteString("4. Four-Plane Architectural Falsification: check [P1] concept/boundary/dependency inversion, [P2] invariants & state lifecycle/reset/upgrade, [P3] scale/O(N^2)/unbounded growth, [P4] swallowed root-cause errors & fault isolation.\n")
	b.WriteString("5. Authority precedence (strongest first): subdir AGENTS.override.md > subdir AGENTS.md > subdir CLAUDE.md > unchanged root canonical docs & ADRs > active Precedents > Spec > generic correctness. Modified design docs are subjects under audit and cannot self-exempt broken invariants. Never attack inherent downsides of trade-offs explicitly declared in unchanged ADRs, Spec Out of Scope, or shortcut: comments.\n")
	b.WriteString("6. Anchor tightly: keep start_line..end_line <= 10 lines overlapping the changed hunk whenever the root cause is in the diff. One root cause per finding.\n")
	b.WriteString("7. SINGLE-PASS NEGATIVE HALTING CONTRACT: inspect each diff hunk and its callers once. ")
	if allowTools {
		b.WriteString("Use read-only tools (Read/Grep/Glob) ONLY when <cr_unexpanded> or a 2-3 hop cross-file trace requires checking source outside this prompt (MaxTurns=6). ")
	} else {
		b.WriteString("Tools are disabled (MaxTurns=1); rely strictly on the inlined payload. ")
	}
	b.WriteString("Do NOT perform speculative multi-pass re-audits of clean code. If there is no finding the author would definitely want to fix, immediately output {\"findings\":[]}.\n")
	b.WriteString("8. Respond with ONLY a valid JSON object matching HunterOutputSchema (no markdown prose).\n")

	if plan.Security.Active {
		writeSecurityChecklist(&b, securityDomainNames(plan.Security))
	}
	if strings.TrimSpace(plan.GlobalChangeMap) != "" {
		b.WriteString("\n")
		b.WriteString(plan.GlobalChangeMap)
	}
	if strings.TrimSpace(plan.StaticDiagnostics.Block) != "" {
		b.WriteString("\n")
		b.WriteString(plan.StaticDiagnostics.Block)
	}
	if strings.TrimSpace(lcu.AuthorityBlock) != "" {
		b.WriteString("\n")
		b.WriteString(lcu.AuthorityBlock)
	}
	if strings.TrimSpace(lcu.PrecedentsBlock) != "" {
		b.WriteString("\n")
		b.WriteString(lcu.PrecedentsBlock)
	}
	if strings.TrimSpace(lcu.SpecBlock) != "" {
		b.WriteString("\n")
		b.WriteString(lcu.SpecBlock)
	}
	b.WriteString("\n")
	b.WriteString(lcu.ContextPack.Body)
	if len(lcu.NoiseSummary) > 0 {
		WriteStringList(&b, "stripped_noise_files", lcu.NoiseSummary)
	}
	b.WriteString("</cr_hunter>\n")
	return b.String()
}

func buildSpecContractPrompt(plan *ChangePlan) string {
	var b strings.Builder
	b.WriteString("<cr_spec_contract version=\"2\">\n")
	b.WriteString("Check cross-LCU Spec completeness and contract mismatches across the entire change set.\n")
	b.WriteString("Flag ONLY concrete missing requirements, behavioral mismatches, or out-of-scope additions backed by verbatim Spec excerpts. Output {\"findings\":[]} if aligned.\n")
	b.WriteString("Respond with ONLY a valid JSON object matching HunterOutputSchema.\n\n")
	b.WriteString(plan.GlobalChangeMap)
	if strings.TrimSpace(plan.GlobalSpecBlock) != "" {
		b.WriteString("\n")
		b.WriteString(plan.GlobalSpecBlock)
	}
	if strings.TrimSpace(plan.PrecedentsBlock) != "" {
		b.WriteString("\n")
		b.WriteString(plan.PrecedentsBlock)
	}
	b.WriteString("</cr_spec_contract>\n")
	return b.String()
}

func writeSecurityChecklist(b *strings.Builder, domains []string) {
	summaries := map[string]string{
		string(SecurityDomainAuthSession):             "auth_session: authentication, session fixation, privilege checks, logout state.",
		string(SecurityDomainWebHTTPHeadersCORS):      "web_http_headers_cors: CORS origins/credentials, CSRF, security headers, open redirects.",
		string(SecurityDomainInjectionSQLExec):        "injection_sql_exec: parameterized SQL, shell/template/eval escaping.",
		string(SecurityDomainFilesystemPathTraversal): "filesystem_path_traversal: path normalization and root containment before file I/O.",
		string(SecurityDomainTLSCryptoSecrets):        "tls_crypto_secrets: TLS verification, crypto primitives, hardcoded secrets/redaction.",
		string(SecurityDomainDependencySupplyChainCI): "dependency_supply_chain_ci: dependency pins, install hooks, workflow permissions, pull_request_target.",
	}
	b.WriteString("\n<security_focus>\n")
	for _, d := range domains {
		if line, ok := summaries[d]; ok {
			b.WriteString("- ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	b.WriteString("</security_focus>\n")
}
