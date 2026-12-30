package reviewer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestBuildLensPromptExecutionOverride(t *testing.T) {
	forbiddenTools := []string{
		"ask_question",
		"AskUserQuestion",
		"invoke_subagent",
		"define_subagent",
		"run_workflow",
	}

	t.Run("appends override strictly after closing lens instructions tag", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:           "standards",
				AxisFocus:    "standards",
				SkillContent: "# External Skill\nAsk the user before proceeding.",
			},
			Context: &RepoContextSummary{
				BaseRef: "origin/main",
			},
		})

		lensCloseIdx := strings.Index(prompt, "</cr_lens_instructions>")
		if lensCloseIdx < 0 {
			t.Fatalf("expected </cr_lens_instructions> in prompt:\n%s", prompt)
		}
		overrideOpenIdx := strings.Index(prompt, "<cr_execution_override>")
		if overrideOpenIdx <= lensCloseIdx {
			t.Fatalf("expected <cr_execution_override> (idx=%d) strictly after </cr_lens_instructions> (idx=%d)",
				overrideOpenIdx, lensCloseIdx)
		}
		overrideCloseIdx := strings.Index(prompt, "</cr_execution_override>")
		if overrideCloseIdx <= overrideOpenIdx {
			t.Fatalf("expected </cr_execution_override> after <cr_execution_override>")
		}

		overrideBlock := prompt[overrideOpenIdx:overrideCloseIdx]
		for _, tool := range forbiddenTools {
			if !strings.Contains(overrideBlock, tool) {
				t.Errorf("override block missing forbidden tool %q:\n%s", tool, overrideBlock)
			}
		}
	})

	t.Run("appends override even when SkillContent is empty", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:        "correctness",
				AxisFocus: "correctness",
			},
		})

		if strings.Contains(prompt, "</cr_lens_instructions>") {
			t.Fatalf("did not expect </cr_lens_instructions> when SkillContent is empty")
		}
		if !strings.Contains(prompt, "<cr_execution_override>") || !strings.Contains(prompt, "</cr_execution_override>") {
			t.Fatalf("expected <cr_execution_override> closing block even without SkillContent:\n%s", prompt)
		}
		for _, tool := range forbiddenTools {
			if !strings.Contains(prompt, tool) {
				t.Errorf("prompt missing forbidden tool %q", tool)
			}
		}
	})

	t.Run("emits skill_dir and companion_dirs for custom command plus skill", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:            "custom_combo",
				Command:       []string{"custom-cli", "-p"},
				ExternalDir:   "/tmp/skills/review",
				CompanionDirs: []string{"/tmp/skills/companion"},
				SkillContent:  "# Custom Skill\nInspect carefully.",
			},
		})

		if !strings.Contains(prompt, "skill_dir: /tmp/skills/review") {
			t.Errorf("expected skill_dir in prompt:\n%s", prompt)
		}
		if !strings.Contains(prompt, "companion_dirs: /tmp/skills/companion") {
			t.Errorf("expected companion_dirs in prompt:\n%s", prompt)
		}
		if !strings.Contains(prompt, "<cr_lens_instructions>") || !strings.Contains(prompt, "<cr_execution_override>") {
			t.Errorf("expected both lens instructions and execution override:\n%s", prompt)
		}
	})

	t.Run("includes hard turn budget inside execution override", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:           "spec",
				SkillContent: "# Spec Lens",
			},
		})
		overrideIdx := strings.Index(prompt, "<cr_execution_override>")
		if overrideIdx < 0 {
			t.Fatalf("missing <cr_execution_override>")
		}
		if !strings.Contains(prompt[overrideIdx:], "HARD TURN BUDGET") {
			t.Errorf("expected HARD TURN BUDGET inside execution override:\n%s", prompt[overrideIdx:])
		}
	})
}

func TestBuildLeadRound1PromptOmitsNetDiffAndZeroTools(t *testing.T) {
	smallDiff := "diff --git a/a.go b/a.go\n+ok\n"
	smallPrompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main",
		NetDiff: smallDiff,
	})
	if strings.Contains(smallPrompt, "<net_diff>") || strings.Contains(smallPrompt, smallDiff) {
		t.Fatalf("round 1 prompt must not inline <net_diff>:\n%s", smallPrompt)
	}

	line := "+this is a moderately long diff line for truncation testing purposes\n"
	largeDiff := strings.Repeat(line, (maxInlineDiffBytes/len(line))+200)
	largePrompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main",
		NetDiff: largeDiff,
	})
	if strings.Contains(largePrompt, "<net_diff>") || strings.Contains(largePrompt, "diff truncated at 64 KiB") {
		t.Fatalf("round 1 prompt must remove <net_diff> entirely:\n%s", largePrompt)
	}
	if !strings.Contains(largePrompt, "Hard turn budget") || !strings.Contains(largePrompt, "ZERO tool turns") || !strings.Contains(largePrompt, "DisableTools=true") {
		t.Fatalf("expected zero-tool hard turn budget rule in Lead Round 1 prompt")
	}
	if strings.Contains(largePrompt, "at most 1-2 batched read_file turns") {
		t.Fatalf("round 1 prompt must not invite workspace tool turns:\n%s", largePrompt)
	}
	if len(largePrompt) >= len(largeDiff) {
		t.Fatalf("expected prompt (%d) smaller than raw diff (%d)", len(largePrompt), len(largeDiff))
	}
	for _, marker := range []string{
		"[BLOCKING ADMISSION REQUIREMENTS — ALL THREE REQUIRED]",
		"1x–10x workload envelope",
		"Non-empty source, documentation, or execution evidence line",
		"data loss/corruption, security exposure, silent false-green, crash, or contract/spec/ADR break",
		"[SINGLE-ROOT-CAUSE COMPACTNESS CONTRACT]",
		"one root cause per finding",
		"title <= 80 characters",
		"summary <= 400 bytes",
		"<= 2 evidence reference segments",
	} {
		if !strings.Contains(smallPrompt, marker) {
			t.Errorf("round 1 prompt missing contract marker %q", marker)
		}
	}
}

func TestBuildLeadPromptsIncludeHighValueAdvisoryQualityBar(t *testing.T) {
	round1 := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main",
		NetDiff: "diff --git a/a.go b/a.go\n+ok\n",
	})
	round2 := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID:           "sess_1",
		Round:               2,
		BaseRef:             "main",
		DeltaDiff:           "diff --git a/a.go b/a.go\n+ok2\n",
		EmpiricalTestReport: "<cr_empirical_test_run status=\"passed\">\nPASS\n</cr_empirical_test_run>\n",
	}, nil, nil)

	wantMarkers := []string{
		"[ADVISORY QUALITY BAR",
		"MANDATORY DROP LIST",
		"[HIGH-VALUE VERIFICATION BAR",
		"ANTI-TRIVIAL RULES",
		"new_regression_test",
		"existing_checks",
		"single-direction anti-oscillation",
	}
	for name, prompt := range map[string]string{"round1": round1, "round2": round2} {
		for _, marker := range wantMarkers {
			if !strings.Contains(prompt, marker) {
				t.Errorf("%s prompt missing section %q", name, marker)
			}
		}
	}
	if !strings.Contains(round2, `<cr_empirical_test_run id="emp_1" status="passed"`) {
		t.Errorf("round2 prompt missing <cr_empirical_test_run> block:\n%s", round2)
	}
}

func TestBuildLeadPromptsEnforceExemptionPrecedents(t *testing.T) {
	exemption := memory.Precedent{
		ID:    "hot-path-manual-sql",
		Kind:  protocol.PrecedentKindExemption,
		Scope: []string{"src/hot-path/**"},
		Body:  "Allow hand-tuned parameterized SQL builders in src/hot-path/**.",
	}
	rule := memory.Precedent{
		ID:    "runner-setpgid-rule",
		Kind:  protocol.PrecedentKindRule,
		Scope: []string{"internal/runner/**"},
		Body:  "Set SysProcAttr.Setpgid on every subprocess.",
	}

	round1 := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef:    "main",
		NetDiff:    "diff --git a/src/hot-path/query.go b/src/hot-path/query.go\n+ok\n",
		Precedents: []memory.Precedent{exemption, rule},
	})
	round2 := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID: "sess_1",
		Round:     2,
		BaseRef:   "main",
		DeltaDiff: "diff --git a/src/hot-path/query.go b/src/hot-path/query.go\n+ok2\n",
	}, nil, []memory.Precedent{exemption, rule})

	for name, tc := range map[string]struct {
		prompt       string
		findingField string
	}{
		"round1": {prompt: round1, findingField: "new_findings"},
		"round2": {prompt: round2, findingField: "delta_new_findings"},
	} {
		blockIdx := strings.Index(tc.prompt, "[EXEMPTION PRECEDENT ENFORCEMENT")
		if blockIdx < 0 {
			t.Fatalf("%s prompt missing exemption enforcement block:\n%s", name, tc.prompt)
		}
		block := tc.prompt[blockIdx:]
		for _, marker := range []string{
			"hot-path-manual-sql",
			"src/hot-path/**",
			"Allow hand-tuned parameterized SQL builders",
			tc.findingField,
			"suppressed_by_precedent",
			"NEVER",
		} {
			if !strings.Contains(block, marker) {
				t.Errorf("%s exemption enforcement block missing %q:\n%s", name, marker, block)
			}
		}
		if strings.Contains(block, "runner-setpgid-rule") {
			t.Errorf("%s exemption enforcement block must not include rule precedent:\n%s", name, block)
		}
	}

	ruleOnly := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef:    "main",
		NetDiff:    "diff --git a/internal/runner/a.go b/internal/runner/a.go\n+ok\n",
		Precedents: []memory.Precedent{rule},
	})
	if strings.Contains(ruleOnly, "[EXEMPTION PRECEDENT ENFORCEMENT") {
		t.Fatalf("rule-only precedents must not emit exemption enforcement block:\n%s", ruleOnly)
	}
}

func TestArchitectureLensPromptGatesADRTradeoffRuleOnUnchangedADRs(t *testing.T) {
	withADR := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: lensIDArchitecture},
		Context: &RepoContextSummary{
			Architecture: ArchitectureAnalysis{UnchangedADRs: []string{"docs/adr/0001.md"}},
		},
	})
	if !strings.Contains(withADR, "Unchanged ADR trade-off immunity") {
		t.Errorf("architecture prompt missing explicit ADR trade-off immunity rule:\n%s", withADR)
	}
	withoutADR := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: lensIDArchitecture},
		Context: &RepoContextSummary{},
	})
	if strings.Contains(withoutADR, "Unchanged ADR trade-off immunity") {
		t.Errorf("architecture prompt must not emit ADR immunity rule without unchanged ADRs:\n%s", withoutADR)
	}
}

func TestBuildLeadRound2PromptClarifiesPartialDeltaAndSuppressionRules(t *testing.T) {
	prompt := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID: "sess_1",
		Round:     2,
		BaseRef:   "main",
		DeltaDiff: "diff --git a/a.go b/a.go\n+ok2\n",
	}, nil, nil)
	for _, marker := range []string{
		"use 'partial' when",
		"Scan every modified line in the verification packets and unowned delta summary",
		"When an active exemption Precedent contradicts a new finding",
		"[BLOCKING ADMISSION REQUIREMENTS — ALL THREE REQUIRED]",
		"[SINGLE-ROOT-CAUSE COMPACTNESS CONTRACT]",
	} {
		if !strings.Contains(prompt, marker) {
			t.Errorf("round2 prompt missing %q:\n%s", marker, prompt)
		}
	}
}

func TestBuildLensPromptExposesAssetDirsAndCompanionPrinciples(t *testing.T) {
	t.Run("default vendored lens emits asset_dirs and inlines companion principles", func(t *testing.T) {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens: &lens.ResolvedLens{
				ID:             "architecture",
				ResolvedSource: protocol.LensResolvedVendored,
				SkillContent:   "# Arch Lens",
				CompanionSkills: []lens.CompanionSkill{
					{Name: "principle-four-plane-falsification", Content: "# Four-Plane Body\nRule P1-P4"},
				},
			},
			AssetDirs: []string{"/cache/lenses/architecture"},
		})

		ctxEnd := strings.Index(prompt, "</cr_context>")
		assetIdx := strings.Index(prompt, "asset_dirs:\n  - /cache/lenses/architecture")
		if assetIdx < 0 || assetIdx >= ctxEnd {
			t.Fatalf("expected asset_dirs inside <cr_context>:\n%s", prompt)
		}
		lensClose := strings.Index(prompt, "</cr_lens_instructions>")
		compOpen := strings.Index(prompt, "<cr_companion_principles>")
		compClose := strings.Index(prompt, "</cr_companion_principles>")
		overrideOpen := strings.Index(prompt, "<cr_execution_override>")
		if lensClose >= compOpen || compOpen >= compClose || compClose >= overrideOpen {
			t.Fatalf("unexpected block ordering lensClose=%d compOpen=%d compClose=%d overrideOpen=%d",
				lensClose, compOpen, compClose, overrideOpen)
		}
		if !strings.Contains(prompt[compOpen:compClose], "# Four-Plane Body") {
			t.Fatalf("missing inlined companion body:\n%s", prompt[compOpen:compClose])
		}
	})

	t.Run("orchestrator passes materialized asset_dirs and companion principles to vendored lenses", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("docs/specs/new-design.md", []byte("# Design\n\n## Invariant\nNever drop writes.\n"))
		f.CommitAll("seed")

		cfg := config.Default()
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		cacheRoot := filepath.Join(t.TempDir(), "cache")
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			Config:        &cfg,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     cacheRoot,
		})
		_, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_asset_dirs",
			BaseRef:      "HEAD~1",
			NetDiff:      "diff --git a/docs/specs/new-design.md b/docs/specs/new-design.md\n@@ -1,4 +1,4 @@\n-Never drop writes.\n+Never drop committed writes.\n" + "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+package a\n",
			ChangedFiles: []string{"docs/specs/new-design.md", "pkg/a/a.go"},
		})
		if err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}

		for _, role := range []string{"correctness", "architecture"} {
			reqs := sr.RequestsForRole(role)
			if len(reqs) != 1 {
				t.Fatalf("expected 1 call for %q, got %d", role, len(reqs))
			}
			wantDir := filepath.Join(cacheRoot, role)
			if !strings.Contains(reqs[0].Prompt, "asset_dirs:\n  - "+wantDir) {
				t.Errorf("lens %q prompt missing materialized asset_dir %q:\n%s", role, wantDir, reqs[0].Prompt)
			}
		}
		archPrompt := sr.RequestsForRole("architecture")[0].Prompt
		if !strings.Contains(archPrompt, "<cr_companion_principles>") || !strings.Contains(archPrompt, "principle-four-plane-falsification") {
			t.Fatalf("architecture prompt missing inlined companion principle:\n%s", archPrompt)
		}
		if !strings.Contains(archPrompt, "modified_design_docs:\n  - docs/specs/new-design.md") {
			t.Fatalf("architecture prompt missing modified_design_docs:\n%s", archPrompt)
		}
	})
}

func TestBuildLeadRound1PromptCircularAuthorityGuard(t *testing.T) {
	docs := memory.CanonicalDocs{
		CodingStandards: "CODING_STANDARDS.md",
		ADRs:            []string{"docs/adr/0001-base.md", "docs/adr/0002-new.md"},
	}
	prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef:            "main",
		NetDiff:            "diff --git a/docs/specs/x.md b/docs/specs/x.md\n+hi\ndiff --git a/docs/adr/0002-new.md b/docs/adr/0002-new.md\n+new\n",
		ModifiedDesignDocs: []string{"docs/specs/x.md", "docs/adr/0002-new.md"},
		CanonicalDocs:      docs,
	})
	for _, marker := range []string{
		"[CIRCULAR-AUTHORITY & ARCHITECTURAL ARBITRATION GUARD]",
		"<modified_design_docs>\n- docs/specs/x.md\n- docs/adr/0002-new.md\n</modified_design_docs>",
		"Explicit Trade-off Immunity",
	} {
		if !strings.Contains(prompt, marker) {
			t.Errorf("Lead Round 1 prompt missing %q", marker)
		}
	}
	canStart := strings.Index(prompt, "<canonical_docs>")
	canEnd := strings.Index(prompt, "</canonical_docs>")
	if canStart < 0 || canEnd < canStart {
		t.Fatalf("missing <canonical_docs> block:\n%s", prompt)
	}
	canBlock := prompt[canStart:canEnd]
	if strings.Contains(canBlock, "docs/adr/0002-new.md") || !strings.Contains(canBlock, "docs/adr/0001-base.md") {
		t.Fatalf("expected modified ADR filtered from <canonical_docs>, got:\n%s", canBlock)
	}

	// Round 2 must also emit <modified_design_docs> and filter modified ADRs from <canonical_docs>.
	round2 := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID: "sess_r2",
		Round:     2,
		BaseRef:   "main",
		NetDiff:   "diff --git a/docs/adr/0002-new.md b/docs/adr/0002-new.md\n@@ -1 +1 @@\n+new adr\n",
	}, &docs, nil)
	if !strings.Contains(round2, "<modified_design_docs>\n- docs/adr/0002-new.md\n</modified_design_docs>") {
		t.Fatalf("Round 2 prompt missing <modified_design_docs>:\n%s", round2)
	}
	r2CanStart := strings.Index(round2, "<canonical_docs>")
	r2CanEnd := strings.Index(round2, "</canonical_docs>")
	if r2CanStart < 0 || r2CanEnd < r2CanStart {
		t.Fatalf("Round 2 prompt missing <canonical_docs>:\n%s", round2)
	}
	if strings.Contains(round2[r2CanStart:r2CanEnd], "docs/adr/0002-new.md") {
		t.Fatalf("Round 2 <canonical_docs> must exclude modified ADR:\n%s", round2[r2CanStart:r2CanEnd])
	}

	// Native command + external skill prompt must not duplicate skill_dir/companion_dirs under asset_dirs.
	nativePrompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{
			ID:            "custom_combo",
			Command:       []string{"custom-cli", "-p"},
			ExternalDir:   "/tmp/skills/review",
			CompanionDirs: []string{"/tmp/skills/companion"},
		},
	})
	if strings.Contains(nativePrompt, "asset_dirs:") {
		t.Fatalf("expected no duplicate asset_dirs when AssetDirs is empty:\n%s", nativePrompt)
	}
}

func TestBuildLeadPromptsFilterSimplificationConflictsByAuthorityPrecedence(t *testing.T) {
	round1 := BuildLeadRound1Prompt(&LeadRound1PromptInput{
		BaseRef: "main",
		NetDiff: "diff --git a/pkg/a.go b/pkg/a.go\n+ok\n",
	})
	round2 := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID: "sess_1",
		Round:     2,
		BaseRef:   "main",
		DeltaDiff: "diff --git a/pkg/a.go b/pkg/a.go\n+ok2\n",
	}, nil, nil)
	for name, prompt := range map[string]string{"round1": round1, "round2": round2} {
		if !strings.Contains(prompt, "unchanged authority docs & active Precedents > Spec > generic simplification baseline") {
			t.Errorf("%s prompt missing authority precedence order:\n%s", name, prompt)
		}
		if !strings.Contains(prompt, "Residual 'simplification'") && !strings.Contains(prompt, "residual 'simplification'") {
			t.Errorf("%s prompt missing residual simplification conflict drop rule:\n%s", name, prompt)
		}
	}
}
