package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec22CompletenessCategoriesCLI(t *testing.T) {
	f := testutil.NewRepoFixture(t)

	mdOld := []string{
		"# Spec 22 Demo",
		"",
		"## Problem Statement",
		"",
		"SENTINEL_MD_FULL_REMOTE_LINE",
		"",
		"## Solution",
		"",
		"line 8",
		"Old final requirement.",
	}
	mdNew := append([]string(nil), mdOld...)
	mdNew[9] = "New final requirement."
	tsOld := []string{
		"// SENTINEL_TS_FULL_REMOTE_LINE",
		"export function run() {",
		"\tconst a = 1",
		"\tconst b = 2",
		"\tconst c = 3",
		"\tconst d = 4",
		"\tconst e = 5",
		"\tconst f = 6",
		"\tconst g = 7",
		"\treturn a + b + c + d + e + f + g + 1",
		"}",
	}
	tsNew := append([]string(nil), tsOld...)
	tsNew[9] = "\treturn a + b + c + d + e + f + g + 2"
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nKeep contracts explicit.\n"))
	f.WriteFile("docs/specs/22-demo/spec.md", []byte(strings.Join(mdOld, "\n")+"\n"))
	f.WriteFile("web/app.ts", []byte(strings.Join(tsOld, "\n")+"\n"))
	f.CommitAll("seed completeness repo")

	f.WriteFile("docs/specs/22-demo/spec.md", []byte(strings.Join(mdNew, "\n")+"\n"))
	f.WriteFile("web/app.ts", []byte(strings.Join(tsNew, "\n")+"\n"))
	f.WriteConfig("session:\n  shard_max_files: 1\n")

	sr := defaultCleanScriptedRunner()
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	stdReqs := sr.RequestsForRole("standards")
	if len(stdReqs) < 2 {
		t.Fatalf("expected standards requests for both doc and ts shards, got %d", len(stdReqs))
	}
	foundMD := false
	foundTS := false
	for i := range stdReqs {
		req := stdReqs[i]
		prompt := req.Prompt
		scope := ""
		if start := strings.Index(prompt, "<cr_shard_scope>"); start >= 0 {
			if end := strings.Index(prompt[start:], "</cr_shard_scope>"); end > 0 {
				scope = prompt[start : start+end]
			}
		}
		if scope == "" {
			if start := strings.Index(prompt, "<cr_diff_manifest>"); start >= 0 {
				if end := strings.Index(prompt[start:], "</cr_diff_manifest>"); end > 0 {
					scope = prompt[start : start+end]
				}
			}
		}
		if scope == "" {
			scope = prompt
		}
		switch {
		case strings.Contains(scope, "docs/specs/22-demo/spec.md"):
			foundMD = true
			if !req.DisableTools || req.MaxTurns != 1 {
				t.Errorf("complete Markdown shard DisableTools=%t MaxTurns=%d, want true/1", req.DisableTools, req.MaxTurns)
			}
			if !strings.Contains(prompt, `<cr_shard_context complete="true">`) ||
				!strings.Contains(prompt, "SENTINEL_MD_FULL_REMOTE_LINE") {
				t.Errorf("Markdown shard must inline full body with complete=true:\n%s", prompt)
			}
		case strings.Contains(scope, "web/app.ts"):
			foundTS = true
			if req.MaxTurns != 8 {
				t.Errorf("fail-closed TypeScript shard MaxTurns=%d, want 8", req.MaxTurns)
			}
			if !strings.Contains(prompt, `<cr_shard_context complete="false">`) {
				t.Errorf("TypeScript shard must stay complete=false:\n%s", prompt)
			}
			if !strings.Contains(prompt, `form="full"`) || !strings.Contains(prompt, "SENTINEL_TS_FULL_REMOTE_LINE") {
				t.Errorf("TypeScript shard must preload FullBody:\n%s", prompt)
			}
		}
	}
	if !foundMD || !foundTS {
		t.Fatalf("missing expected shard standards requests: md=%t ts=%t", foundMD, foundTS)
	}
}

func TestSpec22HeterogeneousLensesShareUniqueShardTreeCLI(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nKeep modules explicit.\n"))
	paths := make([]string, 0, 6)
	base := make(map[string][]string, 6)
	for i := range 6 {
		p := fmt.Sprintf("pkg/a%02d/service.go", i)
		paths = append(paths, p)
		lines := []string{
			fmt.Sprintf("package a%02d", i),
			"",
			"func Run() int {",
			"\treturn 1",
			"}",
		}
		base[p] = lines
		f.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"))
	}
	f.CommitAll("seed heterogeneous repo")
	for i, p := range paths {
		lines := append([]string(nil), base[p]...)
		lines[3] = fmt.Sprintf("\treturn %d", i+2)
		f.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"))
	}
	f.WriteConfig("lenses:\n  standards:\n    model: custom-64k\n  correctness:\n    model: claude-sonnet-4-5\n")

	sr := defaultCleanScriptedRunner()
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	stdReqs := sr.RequestsForRole("standards")
	corrReqs := sr.RequestsForRole("correctness")
	if len(stdReqs) < 2 || len(corrReqs) < 2 {
		t.Fatalf("shared Tier B waterline must split 6 files into >=2 shards: standards=%d correctness=%d", len(stdReqs), len(corrReqs))
	}
	corrByShard := make(map[string]string, len(corrReqs))
	for i := range corrReqs {
		key := cliShardKey(corrReqs[i].Prompt)
		if key == "" {
			t.Fatalf("correctness prompt missing shard key:\n%s", corrReqs[i].Prompt)
		}
		corrByShard[key] = corrReqs[i].Prompt
	}
	matched := 0
	for i := range stdReqs {
		key := cliShardKey(stdReqs[i].Prompt)
		corrPrompt, ok := corrByShard[key]
		if !ok {
			continue
		}
		matched++
		stdPrompt := stdReqs[i].Prompt
		stdPrefix := cliLensIDPrefix(stdPrompt)
		corrPrefix := cliLensIDPrefix(corrPrompt)
		if stdPrefix != corrPrefix {
			t.Fatalf("same shard %q prompts must share byte-identical prefix before lens_id:\n--- standards ---\n%s\n--- correctness ---\n%s",
				key, stdPrefix, corrPrefix)
		}
		common := cliCommonPrefix(stdPrompt, corrPrompt)
		if !strings.Contains(common, "</cr_shard_context>") {
			t.Fatalf("heterogeneous common prefix must include complete shared shard context:\n%s", common)
		}
		scope := extractPromptBlock(t, stdPrompt, "cr_shard_scope")
		if strings.Count(scope, "  - pkg/") > 5 {
			t.Fatalf("shard %q exceeds Tier B file cap 5:\n%s", key, scope)
		}
	}
	if matched == 0 {
		t.Fatal("no matching shard keys between heterogeneous standards and correctness prompts")
	}
}

func TestSpec22SpecProgressiveInlineAbove64KiBCLI(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Requirements\n\nOld requirement.\n"))
	f.WriteFile("a.go", []byte("package demo\n\nfunc A() int {\n\treturn 1\n}\n"))
	f.WriteFile("b.go", []byte("package demo\n\nfunc B() int {\n\treturn 1\n}\n"))
	f.CommitAll("seed spec progressive repo")

	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Requirements\n\nNew requirement.\n"))
	f.WriteFile("a.go", []byte(cliHugeGoFile("A", 700)))
	f.WriteFile("b.go", []byte(cliHugeGoFile("B", 700)))

	sr := defaultCleanScriptedRunner()
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	specReqs := sr.RequestsForRole("spec")
	if len(specReqs) != 1 {
		t.Fatalf("spec calls=%d, want 1", len(specReqs))
	}
	req := specReqs[0]
	prompt := req.Prompt
	if !strings.Contains(prompt, "<cr_diff>") || !strings.Contains(prompt, "SENTINEL_SPEC_PROGRESSIVE_A") {
		t.Fatalf("spec prompt must progressively inline non-zero diff body:\n%s", prompt)
	}
	if !strings.Contains(prompt, "<cr_unexpanded_spec_diff>") {
		t.Fatalf("spec prompt missing unexpanded spec diff pointers:\n%s", prompt)
	}
	block := extractPromptBlock(t, prompt, "cr_unexpanded_spec_diff")
	for _, want := range []string{`path="b.go"`, "bytes=", "lines="} {
		if !strings.Contains(block, want) {
			t.Errorf("unexpanded pointer block missing %q:\n%s", want, block)
		}
	}
	if req.MaxTurns != 12 {
		t.Errorf("incomplete spec diff MaxTurns=%d, want 12", req.MaxTurns)
	}
}

func cliHugeGoFile(fn string, lines int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "package demo\n\nfunc %s() int {\n", fn)
	for i := range lines {
		fmt.Fprintf(&b, "\t// SENTINEL_SPEC_PROGRESSIVE_%s_%04d %s\n", fn, i, strings.Repeat("x", 40))
	}
	b.WriteString("\treturn 1\n}\n")
	return b.String()
}

func cliShardKey(prompt string) string {
	const marker = "shard: "
	idx := strings.Index(prompt, marker)
	if idx < 0 {
		return ""
	}
	line := prompt[idx:]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	return line
}

func cliLensIDPrefix(prompt string) string {
	prefix, _, ok := strings.Cut(prompt, "lens_id:")
	if !ok {
		return ""
	}
	return prefix
}

func cliCommonPrefix(a, b string) string {
	limit := min(len(a), len(b))
	i := 0
	for i < limit && a[i] == b[i] {
		i++
	}
	return a[:i]
}
