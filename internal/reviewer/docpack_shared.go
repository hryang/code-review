package reviewer

import (
	"fmt"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

type docPackOptions struct {
	openTag       string
	closeTag      string
	docTag        string
	truncateFirst bool
	omitEmpty     bool
}

type docPackResult struct {
	block    string
	omitted  []string
	included int
	wroteAny bool
}

func packDocuments(
	ordered []string,
	maxEff, maxRaw int,
	read func(string) (string, error),
	opts docPackOptions,
) docPackResult {
	res := docPackResult{}
	var body strings.Builder
	usedEff := diffpack.EffectivePromptBytes(opts.openTag) + diffpack.EffectivePromptBytes(opts.closeTag)
	usedRaw := len(opts.openTag) + len(opts.closeTag)
	firstRel := ""
	firstData := ""
	for _, rel := range ordered {
		data, err := read(rel)
		if err != nil || strings.TrimSpace(data) == "" {
			if opts.omitEmpty || err != nil {
				res.omitted = append(res.omitted, rel)
			}
			continue
		}
		if firstRel == "" {
			firstRel = rel
			firstData = data
		}
		header := fmt.Sprintf("<%s path=%q>\n", opts.docTag, rel)
		footer := fmt.Sprintf("\n</%s>\n", opts.docTag)
		trimmed := strings.TrimRight(data, "\n")
		entryEff := diffpack.EffectivePromptBytes(header) + diffpack.EffectivePromptBytes(trimmed) + diffpack.EffectivePromptBytes(footer)
		entryRaw := len(header) + len(trimmed) + len(footer)
		if usedEff+entryEff > maxEff || usedRaw+entryRaw > maxRaw {
			res.omitted = append(res.omitted, rel)
			continue
		}
		body.WriteString(header)
		body.WriteString(trimmed)
		body.WriteString(footer)
		usedEff += entryEff
		usedRaw += entryRaw
		res.included++
		res.wroteAny = true
	}
	if opts.truncateFirst && !res.wroteAny && firstRel != "" {
		if appendTruncatedDocument(&body, firstRel, firstData, opts, maxEff, maxRaw, usedEff, usedRaw) {
			res.wroteAny = true
		}
	}
	if !res.wroteAny {
		return res
	}
	var block strings.Builder
	block.WriteString(opts.openTag)
	block.WriteString(body.String())
	block.WriteString(opts.closeTag)
	res.block = block.String()
	return res
}

func appendTruncatedDocument(
	body *strings.Builder,
	rel, data string,
	opts docPackOptions,
	maxEff, maxRaw, usedEff, usedRaw int,
) bool {
	header := fmt.Sprintf("<%s path=%q truncated=\"true\">\n", opts.docTag, rel)
	footer := fmt.Sprintf("\n</%s>\n", opts.docTag)
	trimmed := strings.TrimRight(data, "\n")
	availEff := maxEff - usedEff - diffpack.EffectivePromptBytes(header) - diffpack.EffectivePromptBytes(footer)
	availRaw := maxRaw - usedRaw - len(header) - len(footer)
	if availEff <= 0 || availRaw <= 0 {
		return false
	}
	cut, _ := diffpack.CutDualCapLineAndUTF8Safe(trimmed, availEff, availRaw)
	if cut == "" {
		return false
	}
	body.WriteString(header)
	body.WriteString(cut)
	body.WriteString(footer)
	return true
}
