package reviewer

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

func TestBuildLensPromptPrefixAlignedAcrossShardLenses(t *testing.T) {
	diff := buildInlineTestPatch("pkg/a.go", "+// SENTINEL_SHARD_DIFF_LINE\n")
	manifest := BuildDiffManifest(diff, []string{"pkg/a.go"})
	pack := ctxpack.Compile(fstest.MapFS{
		"pkg/a.go": {Data: []byte("package pkg\n// SENTINEL_SHARD_DIFF_LINE\n")},
	}, diff, inlineCapForModel("deepseek-chat"))
	ctx := &RepoContextSummary{
		BaseRef:       "main",
		PatchPath:     "/state/round-1.shard-1.patch",
		NetDiff:       diff,
		DiffManifest:  manifest,
		ShardIndex:    1,
		TotalShards:   2,
		ShardFiles:    []string{"pkg/a.go"},
		ShardEffBytes: diffpack.EffectivePromptBytes(diff),
		ShardPack:     &pack,
	}

	ids := []string{lensIDStandards, lensIDCorrectness, lensIDSimplification}
	prompts := make(map[string]string, len(ids))
	for _, id := range ids {
		prompts[id] = BuildLensPrompt(&LensPromptInput{
			Lens:    &lens.ResolvedLens{ID: id, Model: "deepseek-chat", SkillContent: "# " + id},
			Context: ctx,
		})
	}

	sharedPrefix := func(prompt string) string {
		t.Helper()
		prefix, _, ok := strings.Cut(prompt, "lens_id:")
		if !ok {
			t.Fatalf("prompt missing lens_id:\n%s", prompt)
		}
		return prefix
	}
	base := sharedPrefix(prompts[lensIDStandards])
	for _, needle := range []string{
		`<cr_shard_context complete="true">`,
		"SENTINEL_SHARD_DIFF_LINE",
		"<cr_shard_scope>",
		"<cr_diff_manifest>",
		"base_ref: main",
	} {
		if !strings.Contains(base, needle) {
			t.Errorf("shared prefix before lens_id missing %q:\n%s", needle, base)
		}
	}
	for _, id := range ids[1:] {
		if got := sharedPrefix(prompts[id]); got != base {
			t.Errorf("prompt prefix before lens_id differs for %s:\n--- standards ---\n%s\n--- %s ---\n%s", id, base, id, got)
		}
	}
	for _, id := range ids {
		prompt := prompts[id]
		shardClose := strings.Index(prompt, "</cr_shard_context>")
		lensID := strings.Index(prompt, "lens_id:")
		if shardClose < 0 || lensID < 0 || shardClose > lensID {
			t.Errorf("lens %s: shard context must precede lens_id (shardClose=%d lensID=%d)", id, shardClose, lensID)
		}
		for _, needle := range []string{promptContextComplete, "Markdown"} {
			if !strings.Contains(prompt[lensID:], needle) {
				t.Errorf("lens %s complete turn budget missing %q after lens_id", id, needle)
			}
		}
		if strings.Contains(prompt, "MANDATORY TOOL RULES") {
			t.Errorf("lens %s still contains removed MANDATORY TOOL RULES", id)
		}
	}
}

func TestPlanShardsBoundsDeletedFileWeightAndInlinesSkeleton(t *testing.T) {
	cfg := config.Default()
	var netDiff strings.Builder
	changed := make([]string, 0, 7)
	for i := range 6 {
		p := fmt.Sprintf("pkg/old%d.go", i)
		changed = append(changed, p)
		netDiff.WriteString(buildDeletedTestFileDiff(p, 620, fmt.Sprintf("func DeletedEntry%d() {}", i)))
	}
	netDiff.WriteString(buildInlineTestPatch("pkg/keep.go", "+func Keep() {}\n"))
	changed = append(changed, "pkg/keep.go")

	shards := PlanShards(t.TempDir(), netDiff.String(), changed, cfg.Session)
	if len(shards) != 1 {
		t.Fatalf("deleted files must not inflate code shards: got %d shards, want 1", len(shards))
	}
	shard := shards[0]
	if shard.EffBytes > cfg.Session.ShardMaxDiffBytes {
		t.Fatalf("shard EffBytes = %d, want <= %d after deleted-file weight cap", shard.EffBytes, cfg.Session.ShardMaxDiffBytes)
	}
	if len(shard.Patch) < 300*1024 {
		t.Fatalf("shard patch length = %d, want full deleted patch preserved (>300 KiB)", len(shard.Patch))
	}
	if !strings.Contains(shard.Patch, "DELETED_FILE_BODY_FILLER") {
		t.Fatalf("shard patch must preserve full deleted file body")
	}

	pack := ctxpack.Compile(fstest.MapFS{
		"pkg/keep.go": {Data: []byte("package pkg\nfunc Keep() {}\n")},
	}, shard.Patch, inlineCapForModel("deepseek-chat"))
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: lensIDStandards, Model: "deepseek-chat", SkillContent: "# Standards"},
		Context: &RepoContextSummary{
			BaseRef:       "main",
			PatchPath:     "/state/round-1.shard-1.patch",
			NetDiff:       shard.Patch,
			DiffManifest:  BuildDiffManifest(shard.Patch, shard.Files),
			ShardIndex:    shard.Index,
			TotalShards:   len(shards),
			ShardFiles:    shard.Files,
			ShardEffBytes: shard.EffBytes,
			ShardPack:     &pack,
		},
	})
	section, ok := extractShardContextSection(prompt)
	if !ok {
		t.Fatalf("missing inline shard diff section:\n%s", prompt)
	}
	if strings.Contains(section, "DELETED_FILE_BODY_FILLER") {
		t.Fatalf("inline section must not include full deleted file body:\n%s", section)
	}
	if !strings.Contains(section, "func DeletedEntry0() {}") {
		t.Errorf("inline section missing deleted top-level declaration:\n%s", section)
	}
	if !strings.Contains(section, "patch_lines=") {
		t.Errorf("inline skeleton missing patch line range:\n%s", section)
	}
	for _, block := range strings.Split(section, "<cr_deleted_file_skeleton")[1:] {
		if idx := strings.Index(block, "</cr_deleted_file_skeleton>"); idx >= 0 {
			block = block[:idx+len("</cr_deleted_file_skeleton>")]
		}
		if len(block) > 2*1024+len("<cr_deleted_file_skeleton") {
			t.Errorf("deleted skeleton block length %d exceeds ~2 KiB: %s", len(block), block)
		}
	}
}

func TestDeletedSkeletonCapsHugeDeclarationListAt2KiB(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("diff --git a/pkg/huge.go b/pkg/huge.go\ndeleted file mode 100644\nindex 111..000\n--- a/pkg/huge.go\n+++ /dev/null\n@@ -1,500 +0,0 @@\n")
	for i := range 500 {
		fmt.Fprintf(&sb, "-func Fn%03d() {}\n", i)
	}
	diff := sb.String()
	pack := ctxpack.Compile(fstest.MapFS{}, diff, inlineCapForModel("deepseek-chat"))
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: lensIDStandards, Model: "deepseek-chat", SkillContent: "# Standards"},
		Context: &RepoContextSummary{
			BaseRef:       "main",
			PatchPath:     "/state/shard.patch",
			NetDiff:       diff,
			DiffManifest:  BuildDiffManifest(diff, []string{"pkg/huge.go"}),
			ShardIndex:    1,
			TotalShards:   1,
			ShardFiles:    []string{"pkg/huge.go"},
			ShardEffBytes: 2048,
			ShardPack:     &pack,
		},
	})
	section, ok := extractShardContextSection(prompt)
	if !ok {
		t.Fatalf("missing shard context section:\n%s", prompt)
	}
	if !strings.Contains(section, "func Fn000() {}") {
		t.Errorf("huge deleted skeleton missing first declaration:\n%s", section)
	}
	for _, block := range strings.Split(section, "<cr_deleted_file_skeleton")[1:] {
		if idx := strings.Index(block, "</cr_deleted_file_skeleton>"); idx >= 0 {
			block = block[:idx+len("</cr_deleted_file_skeleton>")]
		}
		if len(block) > 2*1024+len("<cr_deleted_file_skeleton") {
			t.Fatalf("deleted skeleton block length = %d, want <= ~2048", len(block))
		}
	}
}

func TestShardOverInlineCapFallsBackCompleteFalse(t *testing.T) {
	cfg := config.Default()
	diff := buildLargeInlineTestPatch("pkg/big.go", 900)
	shards := PlanShards(t.TempDir(), diff, []string{"pkg/big.go"}, cfg.Session)
	if len(shards) != 1 {
		t.Fatalf("expected 1 shard, got %d", len(shards))
	}
	shard := shards[0]
	if shard.EffBytes <= 64*1024 {
		t.Fatalf("test fixture shard EffBytes = %d, want > 64 KiB", shard.EffBytes)
	}
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: lensIDStandards, Model: "deepseek-chat", SkillContent: "# Standards"},
		Context: &RepoContextSummary{
			BaseRef:       "main",
			PatchPath:     "/state/round-1.shard-1.patch",
			NetDiff:       shard.Patch,
			DiffManifest:  BuildDiffManifest(shard.Patch, shard.Files),
			ShardIndex:    shard.Index,
			TotalShards:   len(shards),
			ShardFiles:    shard.Files,
			ShardEffBytes: shard.EffBytes,
		},
	})
	if !strings.Contains(prompt, `<cr_shard_context complete="false">`) {
		t.Fatalf("oversized shard must fall back to complete=false:\n%s", prompt)
	}
	if strings.Contains(prompt, "BIG_FILE_LINE_") {
		t.Fatalf("oversized shard diff body must not be inlined:\n%s", prompt)
	}
	if !strings.Contains(prompt, "snapshot_patch_path: /state/round-1.shard-1.patch") {
		t.Fatalf("oversized shard prompt must retain snapshot_patch_path")
	}
}

func TestInlineShardDiffExcludesLockfileBody(t *testing.T) {
	lockDiff := "diff --git a/pnpm-lock.yaml b/pnpm-lock.yaml\n--- a/pnpm-lock.yaml\n+++ b/pnpm-lock.yaml\n@@ -1 +1 @@\n+LOCKFILE_SENTINEL_BODY\n"
	codeDiff := buildInlineTestPatch("pkg/a.go", "+// CODE_SENTINEL_BODY\n")
	ctx := &RepoContextSummary{
		BaseRef:       "main",
		PatchPath:     "/state/shard.patch",
		NetDiff:       lockDiff + codeDiff,
		DiffManifest:  BuildDiffManifest(lockDiff+codeDiff, []string{"pnpm-lock.yaml", "pkg/a.go"}),
		ShardIndex:    1,
		TotalShards:   1,
		ShardFiles:    []string{"pnpm-lock.yaml", "pkg/a.go"},
		ShardEffBytes: 256,
	}
	pack := ctxpack.Compile(fstest.MapFS{
		"pkg/a.go": {Data: []byte("package pkg\n// CODE_SENTINEL_BODY\n")},
	}, lockDiff+codeDiff, inlineCapForModel("deepseek-chat"))
	ctx.ShardPack = &pack
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: lensIDStandards, Model: "deepseek-chat", SkillContent: "# Standards"},
		Context: ctx,
	})
	section, ok := extractShardContextSection(prompt)
	if !ok {
		t.Fatalf("missing inline shard section:\n%s", prompt)
	}
	if strings.Contains(section, "LOCKFILE_SENTINEL_BODY") {
		t.Fatalf("lockfile body must be excluded from inline shard diff:\n%s", section)
	}
	if !strings.Contains(section, "CODE_SENTINEL_BODY") {
		t.Fatalf("code body must remain inlined:\n%s", section)
	}
	if !strings.Contains(prompt, "[M] pnpm-lock.yaml") && !strings.Contains(prompt, "pnpm-lock.yaml") {
		t.Errorf("manifest must still list lockfile")
	}
}

func extractShardContextSection(prompt string) (string, bool) {
	openIdx := strings.Index(prompt, "<cr_shard_context")
	if openIdx < 0 {
		return "", false
	}
	closeIdx := strings.Index(prompt[openIdx:], "</cr_shard_context>")
	if closeIdx < 0 {
		return "", false
	}
	return prompt[openIdx : openIdx+closeIdx+len("</cr_shard_context>")], true
}

func buildInlineTestPatch(path, addedLine string) string {
	return fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,1 +1,2 @@\n+package pkg\n%s", path, path, path, path, addedLine)
}

func buildLargeInlineTestPatch(path string, lines int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,1 +1,%d @@\n", path, path, path, path, lines+1)
	sb.WriteString("+package pkg\n")
	for i := range lines {
		fmt.Fprintf(&sb, "+// BIG_FILE_LINE_%04d_%s\n", i, strings.Repeat("x", 56))
	}
	return sb.String()
}

func buildDeletedTestFileDiff(path string, lines int, firstDecl string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "diff --git a/%s b/%s\ndeleted file mode 100644\nindex 1111111..0000000\n--- a/%s\n+++ /dev/null\n@@ -1,%d +0,0 @@\n", path, path, path, lines)
	fmt.Fprintf(&sb, "-%s\n", firstDecl)
	for i := 1; i < lines; i++ {
		fmt.Fprintf(&sb, "-// DELETED_FILE_BODY_FILLER_%04d_%s\n", i, strings.Repeat("y", 50))
	}
	return sb.String()
}

func TestPlanShardsSeparatesTier0DocFromTier1SourceWithSameStem(t *testing.T) {
	repo := t.TempDir()
	diff := "diff --git a/docs/specs/foo/spec.md b/docs/specs/foo/spec.md\n--- a/docs/specs/foo/spec.md\n+++ b/docs/specs/foo/spec.md\n@@ -1 +1 @@\n+## Problem Statement\n" +
		"diff --git a/docs/specs/foo/spec.go b/docs/specs/foo/spec.go\n--- a/docs/specs/foo/spec.go\n+++ b/docs/specs/foo/spec.go\n@@ -1 +1 @@\n+package foo\n"
	shards := PlanShards(repo, diff, []string{"docs/specs/foo/spec.md", "docs/specs/foo/spec.go"}, config.Default().Session)
	if len(shards) != 2 {
		t.Fatalf("expected 2 tier-isolated shards, got %d", len(shards))
	}
	foundCode := false
	for _, sh := range shards {
		if strings.Contains(sh.Patch, "spec.go") {
			foundCode = true
			if sh.PureDoc {
				t.Errorf("mixed/tier-1 shard containing spec.go marked PureDoc=true")
			}
		}
	}
	if !foundCode {
		t.Fatal("expected a shard containing spec.go")
	}
}
