package reviewer

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
)

func spec21UnifiedDiff(path string, oldLines, newLines []string, context int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", path, path, path, path)
	if len(oldLines) != len(newLines) {
		fmt.Fprintf(&b, "@@ -1,%d +1,%d @@\n", len(oldLines), len(newLines))
		for _, line := range oldLines {
			fmt.Fprintf(&b, "-%s\n", line)
		}
		for _, line := range newLines {
			fmt.Fprintf(&b, "+%s\n", line)
		}
		return b.String()
	}
	changed := make([]bool, len(oldLines))
	for i := range oldLines {
		if i >= len(newLines) || oldLines[i] != newLines[i] {
			changed[i] = true
		}
	}
	for i := 0; i < len(oldLines); {
		if !changed[i] {
			i++
			continue
		}
		start := max(0, i-context)
		end := i
		for end < len(oldLines) && changed[end] {
			end++
		}
		end = min(len(oldLines), end+context)
		count := end - start
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", start+1, count, start+1, count)
		for j := start; j < end; j++ {
			if changed[j] {
				fmt.Fprintf(&b, "-%s\n+%s\n", oldLines[j], newLines[j])
				continue
			}
			fmt.Fprintf(&b, " %s\n", oldLines[j])
		}
		i = end
	}
	return b.String()
}

func spec21GoSource(pkg, exportedName, marker string, padLines int) (oldSrc, newSrc string) {
	var oldB, newB strings.Builder
	fmt.Fprintf(&oldB, "package %s\n\nfunc %s(x int) int {\n", pkg, exportedName)
	fmt.Fprintf(&newB, "package %s\n\nfunc %s(x int) int {\n", pkg, exportedName)
	fmt.Fprintf(&oldB, "\tif x < 0 {\n\t\treturn -1 // %s\n\t}\n", marker)
	for i := range padLines {
		fmt.Fprintf(&oldB, "\t// %s filler line %04d %s\n", marker, i, strings.Repeat("x", 50))
		fmt.Fprintf(&newB, "\t// %s filler line %04d %s\n", marker, i, strings.Repeat("x", 50))
	}
	oldB.WriteString("\treturn 1\n}\n")
	newB.WriteString("\treturn x + 2\n}\n")
	return oldB.String(), newB.String()
}

func TestSpec21ArchFivePackageCoLocationAndRemovedBranchPreservation(t *testing.T) {
	const pkgCount = 5
	files := fstest.MapFS{}
	var diff strings.Builder
	docs := make([]string, 0, pkgCount)
	for i := range pkgCount {
		dir := fmt.Sprintf("internal/p%d", i)
		path := dir + "/service.go"
		marker := fmt.Sprintf("SENTINEL_REMOVED_BRANCH_%d", i)
		oldSrc, newSrc := spec21GoSource(fmt.Sprintf("p%d", i), fmt.Sprintf("Run%d", i), marker, 290)
		files[path] = &fstest.MapFile{Data: []byte(newSrc)}
		diff.WriteString(spec21UnifiedDiff(path, strings.Split(strings.TrimRight(oldSrc, "\n"), "\n"), strings.Split(strings.TrimRight(newSrc, "\n"), "\n"), 2))
		docPath := fmt.Sprintf("docs/specs/pkg-%d/spec.md", i)
		docText := fmt.Sprintf("# Spec pkg %d\n\n## Requirements\n\nConstrained package: %#q must keep single-root-cause invariants.\n", i, path)
		files[docPath] = &fstest.MapFile{Data: []byte(docText)}
		docs = append(docs, docPath)
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,3 +1,3 @@\n # Spec pkg %d\n \n-Constrained package: %#q must keep old invariants.\n+Constrained package: %#q must keep single-root-cause invariants.\n",
			docPath, docPath, docPath, docPath, i, path, path)
	}
	prep := &round1Prep{
		repoCtx: RepoContextSummary{
			NetDiff: diff.String(),
			Architecture: ArchitectureAnalysis{
				ModifiedDesignDocs: docs,
			},
			SnapshotFS: files,
		},
	}
	ctxs := buildArchShardContextsForModel(prep, "gemini-4-carbon-high")
	if len(ctxs) < 2 {
		t.Fatalf("expected multi-shard architecture layout, got %d shard(s)", len(ctxs))
	}
	prompts := make([]string, len(ctxs))
	payloads := make([]string, len(ctxs))
	combined := strings.Builder{}
	var skeleton, authority string
	for i := range ctxs {
		prompts[i] = BuildLensPrompt(&LensPromptInput{
			Lens:    &lens.ResolvedLens{ID: lensIDArchitecture, Model: "gemini-4-carbon-high"},
			Context: &ctxs[i],
		})
		combined.WriteString(prompts[i])
		payloads[i] = extractPromptTagForTest(t, prompts[i], "cr_arch_shard_payload")
		gotSkeleton := extractPromptTagForTest(t, prompts[i], "cr_arch_global_skeleton")
		gotAuthority := extractPromptTagForTest(t, prompts[i], "cr_authority_docs")
		if i == 0 {
			skeleton, authority = gotSkeleton, gotAuthority
		} else if gotSkeleton != skeleton || gotAuthority != authority {
			t.Fatalf("architecture shared prefix differs across shards")
		}
		if !strings.Contains(prompts[i], "<cr_diff_manifest>") {
			t.Fatalf("shard %d missing full-wave <cr_diff_manifest>", i)
		}
	}
	for i := range pkgCount {
		path := fmt.Sprintf("internal/p%d/service.go", i)
		docPath := fmt.Sprintf("docs/specs/pkg-%d/spec.md", i)
		docMarker := fmt.Sprintf("Constrained package: %#q", path)
		if !strings.Contains(combined.String(), docPath) {
			t.Errorf("combined prompts missing co-located spec %s", docPath)
		}
		if !strings.Contains(combined.String(), fmt.Sprintf("SENTINEL_REMOVED_BRANCH_%d", i)) {
			t.Errorf("function-body removed branch for %s was folded away", path)
		}
		coLocated := false
		for j := range payloads {
			if strings.Contains(payloads[j], docMarker) && strings.Contains(payloads[j], fmt.Sprintf("SENTINEL_REMOVED_BRANCH_%d", i)) {
				coLocated = true
				break
			}
		}
		if !coLocated {
			t.Errorf("spec %s was not co-located with constrained package %s in one shard payload", docPath, path)
		}
	}
	// Every shard must keep the full-wave manifest, not just its own files.
	for i := range ctxs {
		prompt := prompts[i]
		manifest := extractPromptTagForTest(t, prompt, "cr_diff_manifest")
		for j := range pkgCount {
			want := fmt.Sprintf("internal/p%d/service.go", j)
			if !strings.Contains(manifest, want) {
				t.Errorf("shard %d manifest lost full-wave file %s", i, want)
			}
		}
	}
	// Layer 1 and Layer 2 must precede the shard index / payload.
	for i, prompt := range prompts {
		skIdx := strings.Index(prompt, "<cr_arch_global_skeleton>")
		scopeIdx := strings.Index(prompt, "<cr_shard_scope>")
		payloadIdx := strings.Index(prompt, "<cr_arch_shard_payload>")
		if skIdx < 0 || scopeIdx < 0 || payloadIdx < 0 || skIdx > scopeIdx || scopeIdx > payloadIdx {
			t.Errorf("shard %d layer ordering invalid: skeleton=%d scope=%d payload=%d", i, skIdx, scopeIdx, payloadIdx)
		}
	}
}

func TestSpec21ArchHubT0DocSlicingAndInflationCap(t *testing.T) {
	files := fstest.MapFS{}
	var diff strings.Builder
	const hubPath = "docs/specs/hub/protocol.md"
	oldDocLines := make([]string, 0, 40)
	oldDocLines = append(oldDocLines, "# Hub Protocol", "")
	newDocLines := make([]string, 0, 40)
	newDocLines = append(newDocLines, "# Hub Protocol", "")
	for i := range 3 {
		sectionTitle := fmt.Sprintf("## Package p%d protocol", i)
		oldDocLines = append(oldDocLines, sectionTitle, "")
		newDocLines = append(newDocLines, sectionTitle, "")
		oldDocLines = append(oldDocLines, fmt.Sprintf("Package internal/p%d/service.go requires old contract HUB_OLD_%d.", i, i))
		newDocLines = append(newDocLines, fmt.Sprintf("Package internal/p%d/service.go requires updated contract HUB_NEW_%d.", i, i))
		for j := range 8 {
			line := fmt.Sprintf("- shared filler %d-%d %s", i, j, strings.Repeat("z", 60))
			oldDocLines = append(oldDocLines, line)
			newDocLines = append(newDocLines, line)
		}
		oldDocLines = append(oldDocLines, "")
		newDocLines = append(newDocLines, "")
	}
	files[hubPath] = &fstest.MapFile{Data: []byte(strings.Join(newDocLines, "\n") + "\n")}
	diff.WriteString(spec21UnifiedDiff(hubPath, oldDocLines, newDocLines, 1))
	t1Paths := make([]string, 0, 3)
	for i := range 3 {
		path := fmt.Sprintf("internal/p%d/service.go", i)
		marker := fmt.Sprintf("HUB_CODE_%d", i)
		oldSrc, newSrc := spec21GoSource(fmt.Sprintf("p%d", i), fmt.Sprintf("Run%d", i), marker, 560)
		files[path] = &fstest.MapFile{Data: []byte(newSrc)}
		t1Paths = append(t1Paths, path)
		diff.WriteString(spec21UnifiedDiff(path, strings.Split(strings.TrimRight(oldSrc, "\n"), "\n"), strings.Split(strings.TrimRight(newSrc, "\n"), "\n"), 2))
	}
	prep := &round1Prep{
		repoCtx: RepoContextSummary{
			NetDiff: diff.String(),
			Architecture: ArchitectureAnalysis{
				ModifiedDesignDocs: []string{hubPath},
			},
			SnapshotFS: files,
		},
	}
	ctxs := buildArchShardContextsForModel(prep, "gemini-4-carbon-high")
	if len(ctxs) < archHubMinCodeShards {
		t.Fatalf("expected >=%d code shards for hub fixture, got %d", archHubMinCodeShards, len(ctxs))
	}
	seenHubInSkeleton := false
	var copiedT0Eff int
	payloads := strings.Builder{}
	for i := range ctxs {
		prompt := BuildLensPrompt(&LensPromptInput{
			Lens:    &lens.ResolvedLens{ID: lensIDArchitecture, Model: "gemini-4-carbon-high"},
			Context: &ctxs[i],
		})
		skeleton := extractPromptTagForTest(t, prompt, "cr_arch_global_skeleton")
		if strings.Contains(skeleton, "[hub] "+hubPath) {
			seenHubInSkeleton = true
		}
		payloads.WriteString(prompt)
		payload := extractPromptTagForTest(t, prompt, "cr_arch_shard_payload")
		// The hub document must never be copied in full into every shard payload.
		fullHubMarkerCount := strings.Count(payload, "HUB_OLD_")
		if fullHubMarkerCount >= 3 {
			t.Errorf("shard %d payload replicated all hub sections", i)
		}
		cs := collectArchCandidates(&ctxs[i])
		for _, sl := range cs.candidates {
			eff := diffpack.EffectivePromptBytes(sl.RawPatch)
			if sl.Tier == diffpack.TierT0DesignOrManifest {
				copiedT0Eff += eff
			}
		}
	}
	if !seenHubInSkeleton {
		t.Errorf("hub T0 doc summary missing from global skeleton")
	}
	// Dedup bytes are computed from the full wave exactly once.
	csFull := collectArchCandidates(&prep.repoCtx)
	dedupEff := csFull.totalEff
	uniqueT0Eff := 0
	for _, sl := range csFull.candidates {
		if sl.Tier == diffpack.TierT0DesignOrManifest {
			uniqueT0Eff += diffpack.EffectivePromptBytes(sl.RawPatch)
		}
	}
	inflation := max(0, copiedT0Eff-uniqueT0Eff)
	limit := dedupEff * 25 / 100
	if inflation > limit {
		t.Fatalf("T0 copy inflation=%d exceeds 25%% of dedup T0+T1=%d (limit=%d); copied=%d uniqueT0=%d",
			inflation, dedupEff, limit, copiedT0Eff, uniqueT0Eff)
	}
	for _, p := range t1Paths {
		if !strings.Contains(payloads.String(), p) {
			t.Errorf("hub fixture lost code path %s", p)
		}
	}
}

func TestSpec21ArchWindowClamping128kAnd64k(t *testing.T) {
	var diff strings.Builder
	files := fstest.MapFS{}
	docs := make([]string, 0, 4)
	for i := range 4 {
		path := fmt.Sprintf("internal/p%d/service.go", i)
		oldSrc, newSrc := spec21GoSource(fmt.Sprintf("p%d", i), fmt.Sprintf("Run%d", i), fmt.Sprintf("CLAMP_%d", i), 460)
		files[path] = &fstest.MapFile{Data: []byte(newSrc)}
		diff.WriteString(spec21UnifiedDiff(path, strings.Split(strings.TrimRight(oldSrc, "\n"), "\n"), strings.Split(strings.TrimRight(newSrc, "\n"), "\n"), 2))
		docPath := fmt.Sprintf("docs/specs/pkg-%d/spec.md", i)
		doc := fmt.Sprintf("# Spec %d\n\n## Requirements\n\nConstrained package: %#q.\n", i, path)
		files[docPath] = &fstest.MapFile{Data: []byte(doc)}
		docs = append(docs, docPath)
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,3 +1,3 @@\n # Spec %d\n \n-Constrained package: %#q old.\n+Constrained package: %#q.\n",
			docPath, docPath, docPath, docPath, i, path, path)
	}
	// Large authority docs to exercise the down-clamped authority rows.
	files["GLOSSARY.md"] = &fstest.MapFile{Data: []byte("# Glossary\n" + strings.Repeat("g", 4000) + "\n")}
	files["CODING_STANDARDS.md"] = &fstest.MapFile{Data: []byte("# Standards\n" + strings.Repeat("s", 4000) + "\n")}
	files["docs/adr/0001-base.md"] = &fstest.MapFile{Data: []byte("# ADR\n" + strings.Repeat("a", 4000) + "\n")}
	docsMeta := memory.CanonicalDocs{
		Glossary:        "GLOSSARY.md",
		CodingStandards: "CODING_STANDARDS.md",
		ADRs:            []string{"docs/adr/0001-base.md"},
	}
	for _, tc := range []struct {
		model string
		caps  archInlineCaps
	}{
		{model: "deepseek-reasoner", caps: archInlineCapsForModel("deepseek-reasoner")},
		{model: "custom-64k", caps: archInlineCapsForModel("custom-64k")},
	} {
		t.Run(tc.model, func(t *testing.T) {
			prep := &round1Prep{
				repoCtx: RepoContextSummary{
					NetDiff:       diff.String(),
					CanonicalDocs: docsMeta,
					Architecture: ArchitectureAnalysis{
						ModifiedDesignDocs:     docs,
						UnchangedCanonicalDocs: docsMeta.All(),
						UnchangedADRs:          docsMeta.ADRs,
					},
					SnapshotFS: files,
				},
			}
			ctxs := buildArchShardContextsForModel(prep, tc.model)
			if len(ctxs) < 2 {
				t.Fatalf("expected multi-shard layout, got %d", len(ctxs))
			}
			tasks := 0
			for i := range ctxs {
				prompt := BuildLensPrompt(&LensPromptInput{
					Lens:    &lens.ResolvedLens{ID: lensIDArchitecture, Model: tc.model},
					Context: &ctxs[i],
				})
				skeleton := extractPromptTagForTest(t, prompt, "cr_arch_global_skeleton")
				if diffpack.EffectivePromptBytes(skeleton) > tc.caps.SkeletonEff || len(skeleton) > tc.caps.SkeletonRaw {
					t.Errorf("shard %d skeleton exceeded caps: eff=%d raw=%d caps=%d/%d",
						i, diffpack.EffectivePromptBytes(skeleton), len(skeleton), tc.caps.SkeletonEff, tc.caps.SkeletonRaw)
				}
				if auth := strings.TrimSpace(extractPromptTagForTest(t, prompt, "cr_authority_docs")); auth != "" {
					if diffpack.EffectivePromptBytes(auth) > tc.caps.AuthorityEff || len(auth) > tc.caps.AuthorityRaw {
						t.Errorf("shard %d authority exceeded caps: eff=%d raw=%d caps=%d/%d",
							i, diffpack.EffectivePromptBytes(auth), len(auth), tc.caps.AuthorityEff, tc.caps.AuthorityRaw)
					}
				}
				payload := extractPromptTagForTest(t, prompt, "cr_arch_shard_payload")
				inlineStart := strings.Index(payload, "<cr_inline_production_diff ")
				inlineEnd := strings.Index(payload, "</cr_inline_production_diff>")
				if inlineStart < 0 || inlineEnd <= inlineStart {
					t.Fatalf("shard %d missing inline production diff", i)
				}
				body := payload[inlineStart:inlineEnd]
				// The inline block includes its open tag; subtract it to measure the diff body.
				openEnd := strings.IndexByte(body, '>')
				body = body[openEnd+1:]
				if diffpack.EffectivePromptBytes(body) > tc.caps.ShardEff || len(body) > tc.caps.ShardRaw {
					t.Errorf("shard %d payload exceeded caps: eff=%d raw=%d caps=%d/%d",
						i, diffpack.EffectivePromptBytes(body), len(body), tc.caps.ShardEff, tc.caps.ShardRaw)
				}
				if req := lensMaxTurns(&lens.ResolvedLens{ID: lensIDArchitecture, Model: tc.model}, &ctxs[i]); req != maxTurnsArchIncomplete {
					t.Errorf("shard %d MaxTurns=%d, want %d", i, req, maxTurnsArchIncomplete)
				}
				tasks++
			}
			prep.tasks = make([]waveTask, 0, tasks)
			for i := range ctxs {
				prep.tasks = append(prep.tasks, waveTask{
					lens:    lens.ResolvedLens{ID: lensIDArchitecture, Runner: "claude", Model: tc.model},
					repoCtx: &ctxs[i],
				})
			}
			if err := validateWaveCircuitBreakers(prep); err != nil {
				t.Fatalf("legal co-located clusters tripped breaker: %v", err)
			}
		})
	}
}

func TestSpec21ArchSkeletonClampsAt64kWithLargeManifest(t *testing.T) {
	entries := make([]DiffFileEntry, 0, 400)
	for i := range 400 {
		entries = append(entries, DiffFileEntry{
			Path:   fmt.Sprintf("internal/long-package-%03d/%s.go", i, strings.Repeat("n", 60)),
			Status: "M",
		})
	}
	ctx := &RepoContextSummary{
		WaveManifest: DiffManifest{Files: entries},
		Architecture: ArchitectureAnalysis{
			PackageImports: []string{
				"internal/p0 -> [internal/p1, os/exec]",
				"internal/p1 -> [internal/p2]",
			},
		},
	}
	for _, model := range []string{"deepseek-reasoner", "custom-64k"} {
		caps := archInlineCapsForModel(model)
		skeleton := buildArchGlobalSkeleton(ctx, caps, nil, nil)
		if !strings.HasPrefix(skeleton, "<cr_arch_global_skeleton>") || !strings.HasSuffix(skeleton, "</cr_arch_global_skeleton>\n") {
			t.Fatalf("%s skeleton missing tags", model)
		}
		if diffpack.EffectivePromptBytes(skeleton) > caps.SkeletonEff || len(skeleton) > caps.SkeletonRaw {
			t.Fatalf("%s skeleton exceeded caps: eff=%d raw=%d caps=%d/%d",
				model, diffpack.EffectivePromptBytes(skeleton), len(skeleton), caps.SkeletonEff, caps.SkeletonRaw)
		}
		if !strings.Contains(skeleton, "<cr_diff_manifest>") || !strings.Contains(skeleton, "</cr_diff_manifest>") {
			t.Fatalf("%s skeleton lost manifest block", model)
		}
	}
}

func extractPromptTagForTest(t *testing.T, prompt, tag string) string {
	t.Helper()
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	start := strings.Index(prompt, open)
	if start < 0 {
		t.Fatalf("prompt missing %s:\n%s", open, prompt)
	}
	endRel := strings.Index(prompt[start:], closeTag)
	if endRel < 0 {
		t.Fatalf("prompt missing %s:\n%s", closeTag, prompt)
	}
	return prompt[start : start+endRel+len(closeTag)]
}

func TestSpec21ArchCrossShardR1IncludesOneHopCallerSites(t *testing.T) {
	oldLines := []string{
		"package a",
		"",
		"import \"errors\"",
		"",
		"func Wrap(err error) error {",
		"\treturn err",
		"}",
	}
	newLines := []string{
		"package a",
		"",
		"import \"errors\"",
		"",
		"func Wrap(err error) error {",
		"\treturn errors.New(\"wrapped: \" + err.Error())",
		"}",
	}
	src := fstest.MapFS{
		"go.mod":     {Data: []byte("module example.com/m\n\ngo 1.24\n")},
		"pkg/a/a.go": {Data: []byte(strings.Join(newLines, "\n") + "\n")},
		"pkg/c/c.go": {Data: []byte(strings.Join([]string{
			"package c",
			"",
			"import \"example.com/m/pkg/a\"",
			"",
			"func run(err error) error {",
			"\tif wrapped := a.Wrap(err); wrapped != nil {",
			"\t\treturn wrapped",
			"\t}",
			"\treturn nil",
			"}",
		}, "\n") + "\n")},
	}
	netDiff := spec21UnifiedDiff("pkg/a/a.go", oldLines, newLines, 2)
	prep := &round1Prep{
		repoCtx: RepoContextSummary{
			NetDiff:    netDiff,
			SnapshotFS: src,
		},
	}
	ctxs := buildArchShardContextsForModel(prep, "gemini-4-carbon-high")
	if len(ctxs) != 1 {
		t.Fatalf("expected single shard, got %d", len(ctxs))
	}
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: lensIDArchitecture, Model: "gemini-4-carbon-high"},
		Context: &ctxs[0],
	})
	payload := extractPromptTagForTest(t, prompt, "cr_arch_shard_payload")
	for _, want := range []string{"<cr_cross_shard_r1>", "pkg/c/c.go", "a.Wrap(err)", "symbol Wrap"} {
		if !strings.Contains(payload, want) {
			t.Errorf("architecture payload missing cross-shard R1 marker %q:\n%s", want, payload)
		}
	}
}
