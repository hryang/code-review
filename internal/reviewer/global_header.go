package reviewer

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
)

const (
	maxGlobalHeaderEffBytes = 6 * 1024
)

const (
	globalHeaderSectionFile = iota
	globalHeaderSectionSymbol
)

type globalHeaderLine struct {
	section int
	order   int
	risk    int
	text    string
}

type globalHeaderLineKey struct {
	section int
	order   int
}

func writeGlobalHeaderConstraints(b *strings.Builder) {
	b.WriteString("- Automated headless review: do NOT ask the user questions or wait for confirmation.\n")
	b.WriteString("- Read-only workspace: do NOT edit, create, delete, or stage any files in the real repository.\n")
	b.WriteString("- Single-process execution: do NOT spawn nested subagents or multi-model broadcasts.\n")
	b.WriteString("- Use the provided snapshot patch (includes untracked files) and the diff manifest; do NOT call private wrapper scripts or run raw git diff.\n")
}

// populateWaveGlobalHeader computes the wave-wide deterministic global header
// and changed exported symbol index from the full-wave diff and snapshot FS.
func populateWaveGlobalHeader(ctx *RepoContextSummary, src fs.FS) {
	if ctx == nil {
		return
	}
	ctx.WaveManifest = ctx.DiffManifest
	ctx.WaveChangedSymbols = ctxpack.ChangedSymbolIndex(src, ctx.NetDiff)
	ctx.GlobalHeader = buildGlobalHeader(&ctx.WaveManifest, ctx.WaveChangedSymbols)
}

// buildGlobalHeader renders a <= 6 KiB effective-byte prefix shared verbatim by
// every Review Shard and sharded static Review Lens.
func buildGlobalHeader(manifest *DiffManifest, symbols []ctxpack.ChangedSymbol) string {
	var prefix strings.Builder
	prefix.WriteString("<cr_global_header>\n")
	prefix.WriteString("[NON-INTERACTIVE HEADLESS CONSTRAINTS]\n")
	writeGlobalHeaderConstraints(&prefix)
	writeOutputMarkdownConstraint(&prefix)
	const suffix = "</cr_global_header>\n"

	files := buildGlobalHeaderFiles(manifest, symbols)
	symbolLines := buildGlobalHeaderSymbols(symbols)
	full := renderGlobalHeader(prefix.String(), suffix, files, symbolLines, nil, 0, 0)
	if globalHeaderFits(full) {
		return full
	}
	kept, omittedFiles, omittedSymbols := selectGlobalHeaderLines(prefix.String(), suffix, files, symbolLines)
	return renderGlobalHeader(prefix.String(), suffix, files, symbolLines, kept, omittedFiles, omittedSymbols)
}

func renderGlobalHeader(
	prefix, suffix string,
	files, symbols []globalHeaderLine,
	kept map[globalHeaderLineKey]bool,
	omittedFiles, omittedSymbols int,
) string {
	var b strings.Builder
	b.WriteString(prefix)
	if len(files) > 0 {
		b.WriteString("wave_files:\n")
		for i := range files {
			line := &files[i]
			if kept == nil || kept[lineKey(line)] {
				b.WriteString(line.text)
			}
		}
		if omittedFiles > 0 {
			_, _ = fmt.Fprintf(&b, "- ... (%d more files omitted)\n", omittedFiles)
		}
	}
	if len(symbols) > 0 {
		b.WriteString("changed_exported_symbols:\n")
		for i := range symbols {
			line := &symbols[i]
			if kept == nil || kept[lineKey(line)] {
				b.WriteString(line.text)
			}
		}
		if omittedSymbols > 0 {
			_, _ = fmt.Fprintf(&b, "- ... (%d more changed symbols omitted)\n", omittedSymbols)
		}
	}
	b.WriteString(suffix)
	return b.String()
}

func buildGlobalHeaderFiles(manifest *DiffManifest, symbols []ctxpack.ChangedSymbol) []globalHeaderLine {
	if manifest == nil || len(manifest.Files) == 0 {
		return nil
	}
	pathRisk := make(map[string]int)
	for i := range symbols {
		p := normalizeRepoPath(symbols[i].Path)
		risk := clampSymbolRisk(symbols[i].Risk)
		cur, ok := pathRisk[p]
		if !ok || risk < cur {
			pathRisk[p] = risk
		}
	}
	out := make([]globalHeaderLine, 0, len(manifest.Files))
	for i := range manifest.Files {
		f := &manifest.Files[i]
		p := normalizeRepoPath(f.Path)
		if p == "" {
			continue
		}
		risk := 2
		if symbolRisk, ok := pathRisk[p]; ok {
			risk = min(risk, symbolRisk)
		}
		switch f.Status {
		case "D":
			risk = 0
		case "R":
			risk = min(risk, 1)
		}
		status := f.Status
		if status == "" {
			status = "M"
		}
		var text string
		if status == "R" && strings.TrimSpace(f.OldPath) != "" {
			text = fmt.Sprintf("- [R] %s -> %s\n", normalizeRepoPath(f.OldPath), p)
		} else {
			text = fmt.Sprintf("- [%s] %s\n", status, p)
		}
		out = append(out, globalHeaderLine{
			section: globalHeaderSectionFile,
			order:   len(out),
			risk:    risk,
			text:    text,
		})
	}
	return out
}

func buildGlobalHeaderSymbols(symbols []ctxpack.ChangedSymbol) []globalHeaderLine {
	if len(symbols) == 0 {
		return nil
	}
	out := make([]globalHeaderLine, 0, len(symbols))
	for i := range symbols {
		entry := &symbols[i]
		line := strings.TrimSpace(entry.SingleLine())
		if line == "" {
			continue
		}
		out = append(out, globalHeaderLine{
			section: globalHeaderSectionSymbol,
			order:   len(out),
			risk:    clampSymbolRisk(entry.Risk),
			text:    "- " + line + "\n",
		})
	}
	return out
}

func clampSymbolRisk(risk int) int {
	switch {
	case risk < 0:
		return 0
	case risk > 2:
		return 2
	default:
		return risk
	}
}

func globalHeaderFits(s string) bool {
	return diffpack.EffectivePromptBytes(s) <= maxGlobalHeaderEffBytes && len(s) <= maxGlobalHeaderEffBytes
}

func selectGlobalHeaderLines(
	prefix, suffix string,
	files, symbols []globalHeaderLine,
) (kept map[globalHeaderLineKey]bool, omittedFiles, omittedSymbols int) {
	reserveEff := diffpack.EffectivePromptBytes(prefix) + diffpack.EffectivePromptBytes(suffix)
	reserveRaw := len(prefix) + len(suffix)
	if len(files) > 0 {
		heading := "wave_files:\n"
		marker := fmt.Sprintf("- ... (%d more files omitted)\n", len(files))
		reserveEff += diffpack.EffectivePromptBytes(heading) + diffpack.EffectivePromptBytes(marker)
		reserveRaw += len(heading) + len(marker)
	}
	if len(symbols) > 0 {
		heading := "changed_exported_symbols:\n"
		marker := fmt.Sprintf("- ... (%d more changed symbols omitted)\n", len(symbols))
		reserveEff += diffpack.EffectivePromptBytes(heading) + diffpack.EffectivePromptBytes(marker)
		reserveRaw += len(heading) + len(marker)
	}
	budgetEff := maxGlobalHeaderEffBytes - reserveEff
	budgetRaw := maxGlobalHeaderEffBytes - reserveRaw
	if budgetEff < 0 {
		budgetEff = 0
	}
	if budgetRaw < 0 {
		budgetRaw = 0
	}
	candidates := make([]globalHeaderLine, 0, len(files)+len(symbols))
	candidates = append(candidates, files...)
	candidates = append(candidates, symbols...)
	slices.SortStableFunc(candidates, compareGlobalHeaderLines)

	kept = make(map[globalHeaderLineKey]bool, len(candidates))
	usedEff, usedRaw := 0, 0
	for i := range candidates {
		line := &candidates[i]
		lineEff := diffpack.EffectivePromptBytes(line.text)
		lineRaw := len(line.text)
		if usedEff+lineEff > budgetEff || usedRaw+lineRaw > budgetRaw {
			continue
		}
		kept[lineKey(line)] = true
		usedEff += lineEff
		usedRaw += lineRaw
	}
	omittedFiles = len(files)
	omittedSymbols = len(symbols)
	for key := range kept {
		if key.section == globalHeaderSectionFile {
			omittedFiles--
			continue
		}
		omittedSymbols--
	}
	return kept, omittedFiles, omittedSymbols
}

func compareGlobalHeaderLines(a, b globalHeaderLine) int {
	if a.risk != b.risk {
		return a.risk - b.risk
	}
	if a.section != b.section {
		return a.section - b.section
	}
	return a.order - b.order
}

func lineKey(line *globalHeaderLine) globalHeaderLineKey {
	return globalHeaderLineKey{section: line.section, order: line.order}
}
