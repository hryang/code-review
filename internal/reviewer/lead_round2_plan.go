package reviewer

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	leadDeltaSweepBatchID          = "delta_sweep"
	leadOverflowMaxTurns           = 4
	leadSharedEmpiricalMaxBytes    = 48 * 1024
	leadMinGiantExcerptBytes       = 128
	leadSpecRerunReportMaxBytes    = 48 * 1024
	leadRound2PromptEffectiveLimit = leadBatchMaxEffectiveBytes
	leadRound2DefaultBatchID       = "batch-001"
	leadRound2FinalBatchID         = "final"
	leadEvidenceKindDelta          = "delta"
	leadEvidenceKindEmpirical      = "emp"
)

type leadEmpiricalPlan struct {
	attrs          string
	layers         []string
	originalLayers bool
}

func parseLeadEmpiricalPlan(report string) *leadEmpiricalPlan {
	report = strings.TrimSpace(report)
	if report == "" {
		return nil
	}
	openTag, body := splitEmpiricalBlock(report)
	attrs := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(openTag, "<cr_empirical_test_run"), ">"))
	layers := splitEmpiricalLayers(body)
	if len(layers) == 0 {
		trimmed := strings.TrimSpace(body)
		if trimmed == "" {
			return &leadEmpiricalPlan{attrs: attrs, layers: []string{}}
		}
		return &leadEmpiricalPlan{attrs: attrs, layers: []string{trimmed}}
	}
	clean := make([]string, 0, len(layers))
	for i := range layers {
		if trimmed := strings.TrimSpace(layers[i]); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	return &leadEmpiricalPlan{attrs: attrs, layers: clean, originalLayers: true}
}

type leadRound2FindingPlan struct {
	finding      protocol.Finding
	findingOrder int
	response     *protocol.FindingResponse
	hunks        []int
	empLayers    []int
	symbols      []string
	target       string
}

type leadRound2PlanContext struct {
	req        *protocol.ReplyRoundRequest
	docs       *memory.CanonicalDocs
	precedent  []memory.Precedent
	hunks      []leadDeltaHunk
	emp        *leadEmpiricalPlan
	units      []leadRound2FindingPlan
	unowned    []int
	unrefEmp   []int
	active     []protocol.Finding
	closed     []protocol.Finding
	advisory   []protocol.Finding
	responses  map[string]*protocol.FindingResponse
	finalCheck bool
}

func buildLeadRound2PlanContext(
	req *protocol.ReplyRoundRequest,
	docs *memory.CanonicalDocs,
	precedents []memory.Precedent,
) *leadRound2PlanContext {
	if req == nil {
		req = &protocol.ReplyRoundRequest{}
	}
	ctx := &leadRound2PlanContext{
		req:        req,
		docs:       docs,
		precedent:  precedents,
		hunks:      parseLeadDeltaHunks(req.DeltaDiff),
		emp:        parseLeadEmpiricalPlan(req.EmpiricalTestReport),
		responses:  make(map[string]*protocol.FindingResponse, len(req.Responses)),
		finalCheck: req.IsFinalCheck,
	}
	for i := range req.Responses {
		resp := &req.Responses[i]
		ctx.responses[resp.FindingID] = resp
	}
	ctx.closed, ctx.active, ctx.advisory = partitionRound2Findings(req.Findings)
	pending := pendingBlockingFindings(req.Findings)
	orderByID := make(map[string]int, len(req.Findings))
	for i := range req.Findings {
		orderByID[req.Findings[i].ID] = i
	}
	owned := make([]bool, len(ctx.hunks))
	for i := range pending {
		finding := pending[i]
		target := diffpack.NormalizeRepoPath(finding.File)
		symbols := findingSymbolIdentifiers(&finding)
		unit := leadRound2FindingPlan{
			finding:      finding,
			findingOrder: orderByID[finding.ID],
			response:     ctx.responses[finding.ID],
			symbols:      symbols,
			target:       target,
		}
		if target != "" {
			for h := range ctx.hunks {
				if hunkMatchesFinding(&ctx.hunks[h], &finding, target, symbols) {
					unit.hunks = append(unit.hunks, h)
					owned[h] = true
				}
			}
		}
		unit.empLayers = ctx.empiricalLayersForFinding(&unit)
		ctx.units = append(ctx.units, unit)
	}
	for i := range ctx.hunks {
		if !owned[i] {
			ctx.unowned = append(ctx.unowned, i)
		}
	}
	ctx.unrefEmp = ctx.unreferencedEmpiricalLayers()
	return ctx
}

func (c *leadRound2PlanContext) empiricalLayersForFinding(unit *leadRound2FindingPlan) []int {
	if c == nil || c.emp == nil || len(c.emp.layers) == 0 || unit == nil {
		return nil
	}
	related := make([]string, 0, len(unit.hunks)+1)
	if unit.target != "" {
		related = append(related, unit.target)
	}
	for _, idx := range unit.hunks {
		if idx >= 0 && idx < len(c.hunks) {
			related = append(related, c.hunks[idx].Path)
			if c.hunks[idx].OldPath != "" {
				related = append(related, c.hunks[idx].OldPath)
			}
		}
	}
	tokens := empiricalMatchTokens(&unit.finding, related)
	if len(tokens) == 0 {
		return nil
	}
	out := make([]int, 0)
	for i := range c.emp.layers {
		if textMatchesAnyToken(c.emp.layers[i], tokens) {
			out = append(out, i)
		}
	}
	return out
}

func (c *leadRound2PlanContext) unreferencedEmpiricalLayers() []int {
	if c == nil || c.emp == nil || len(c.emp.layers) == 0 {
		return nil
	}
	referenced := make([]bool, len(c.emp.layers))
	for i := range c.units {
		for _, idx := range c.units[i].empLayers {
			if idx >= 0 && idx < len(referenced) {
				referenced[idx] = true
			}
		}
	}
	out := make([]int, 0)
	for i := range referenced {
		if !referenced[i] {
			out = append(out, i)
		}
	}
	return out
}

type leadRound2BatchSpec struct {
	batchID              string
	findings             []int
	unowned              []int
	unrefEmp             []int
	includeSpecRerun     bool
	includeClosedAnchors bool
	includeAdvisoryHints bool
	finalCheck           bool
	includeNetDiff       bool
	overflow             bool
	allowTruncate        bool
	specRerunReport      string
	routeDeltaDiff       string
}

func planLeadRound2PromptBatches(
	req *protocol.ReplyRoundRequest,
	docs *memory.CanonicalDocs,
	precedents []memory.Precedent,
) []LeadRound2PromptPlan {
	ctx := buildLeadRound2PlanContext(req, docs, precedents)
	if ctx.req.IsFinalCheck {
		return planLeadRound2FinalCheckBatches(ctx)
	}
	specs := buildLeadRound2FindingSpecs(ctx)
	specs = attachLeadRound2TailEvidence(ctx, specs)
	if len(specs) == 0 {
		specs = []leadRound2BatchSpec{{batchID: leadRound2DefaultBatchID}}
	}
	specs[len(specs)-1].includeClosedAnchors = true
	plans := make([]LeadRound2PromptPlan, 0, len(specs))
	for i := range specs {
		if specs[i].batchID == "" {
			if specs[i].allowTruncate || len(specs[i].findings) == 0 && len(specs[i].unowned) > 0 {
				specs[i].batchID = fmt.Sprintf("%s-%d", leadDeltaSweepBatchID, i+1)
			} else {
				specs[i].batchID = fmt.Sprintf("batch-%03d", i+1)
			}
		}
		specs[i].routeDeltaDiff = leadRound2SpecDelta(ctx, &specs[i])
		plan, _ := renderLeadRound2Batch(ctx, &specs[i])
		plan.BatchID = specs[i].batchID
		plans = append(plans, plan)
	}
	assignLeadRound2BatchNumbers(plans)
	return plans
}

// planLeadRound2FinalCheckBatches enforces the same <=64 KiB eff and <=15
// decision-item caps for final_check as every other Round 2..N batch. When the
// final check needs more than one batch, a dedicated scan batch carries the
// whole net_diff/delta_diff so it is reviewed exactly once within the cap.
func planLeadRound2FinalCheckBatches(ctx *leadRound2PlanContext) []LeadRound2PromptPlan {
	specs := buildLeadRound2FindingSpecs(ctx)
	specs = attachLeadRound2TailEvidence(ctx, specs)
	if len(specs) == 0 {
		specs = []leadRound2BatchSpec{{batchID: leadRound2FinalBatchID}}
	}
	for i := range specs {
		specs[i].finalCheck = true
	}
	if len(specs) == 1 {
		specs[0].includeNetDiff = true
		specs[0].includeClosedAnchors = true
		specs[0].includeAdvisoryHints = true
	} else {
		specs = append(specs, leadRound2BatchSpec{
			batchID:              "final-scan",
			finalCheck:           true,
			includeNetDiff:       true,
			includeClosedAnchors: true,
			includeAdvisoryHints: true,
		})
	}
	plans := make([]LeadRound2PromptPlan, 0, len(specs))
	for i := range specs {
		if specs[i].batchID == "" {
			if len(specs) == 1 {
				specs[i].batchID = leadRound2FinalBatchID
			} else {
				specs[i].batchID = fmt.Sprintf("final-%03d", i+1)
			}
		}
		specs[i].routeDeltaDiff = leadRound2SpecDelta(ctx, &specs[i])
		if specs[i].includeNetDiff {
			specs[i].routeDeltaDiff = ctx.req.DeltaDiff
		}
		plan, ok := renderLeadRound2Batch(ctx, &specs[i])
		if !ok {
			// Defensive fallback: never emit an over-cap prompt; relax
			// evidence trimming for this batch while keeping the hard cap.
			specs[i].allowTruncate = true
			plan, _ = renderLeadRound2Batch(ctx, &specs[i])
		}
		plan.BatchID = specs[i].batchID
		plans = append(plans, plan)
	}
	assignLeadRound2BatchNumbers(plans)
	return plans
}

func assignLeadRound2BatchNumbers(plans []LeadRound2PromptPlan) {
	for i := range plans {
		plans[i].BatchIndex = i + 1
		plans[i].BatchTotal = len(plans)
	}
}

func renderLeadRound2Batch(
	ctx *leadRound2PlanContext,
	spec *leadRound2BatchSpec,
) (LeadRound2PromptPlan, bool) {
	if ctx == nil || spec == nil {
		return LeadRound2PromptPlan{}, false
	}
	allowTruncate := spec.overflow || spec.allowTruncate
	enableTools := spec.finalCheck || allowTruncate
	maxTurns := 0
	if spec.overflow {
		maxTurns = leadOverflowMaxTurns
	}
	catalog := buildLeadRound2EvidenceCatalog(ctx, spec)
	prefix := renderLeadRound2Prefix(ctx, spec, enableTools, maxTurns)
	prefixEff := diffpack.EffectivePromptBytes(prefix)
	summaryTruncated := allowTruncate && len(spec.unowned) > 0
	suffixBase := renderLeadRound2Suffix(ctx, spec, catalog, summaryTruncated, 0)
	baseSuffixEff := diffpack.EffectivePromptBytes(suffixBase)
	shared, ok := fitLeadRound2Evidence(catalog, spec, allowTruncate, prefixEff, baseSuffixEff)
	if !ok {
		return LeadRound2PromptPlan{}, false
	}
	prompt, ok := renderLeadRound2PromptWithDiff(ctx, spec, catalog, prefix, shared, suffixBase, summaryTruncated, prefixEff, baseSuffixEff)
	if !ok {
		return LeadRound2PromptPlan{}, false
	}
	effective := diffpack.EffectivePromptBytes(prompt)
	truncated := leadRound2BatchTruncated(spec, catalog, allowTruncate, prompt)
	plan := LeadRound2PromptPlan{
		Prompt:           prompt,
		EnableTools:      enableTools || truncated,
		MaxTurns:         maxTurns,
		Truncated:        truncated,
		PendingFindings:  len(spec.findings),
		FindingIDs:       leadRound2SpecFindingIDs(ctx, spec),
		IsDeltaSweep:     len(spec.findings) == 0 && (len(spec.unowned) > 0 || len(spec.unrefEmp) > 0 || spec.includeSpecRerun),
		Overflow:         spec.overflow,
		EffectiveBytes:   effective,
		includeSpecRerun: spec.includeSpecRerun,
		routeDeltaDiff:   spec.routeDeltaDiff,
	}
	return plan, true
}

func leadRound2BatchTruncated(
	spec *leadRound2BatchSpec,
	catalog *leadRound2EvidenceCatalog,
	allowTruncate bool,
	prompt string,
) bool {
	if allowTruncate && catalog.anyTruncated() {
		return true
	}
	if spec.includeSpecRerun && len(strings.TrimSpace(spec.specRerunReport)) > leadSpecRerunReportMaxBytes {
		return true
	}
	if !spec.finalCheck || !spec.includeNetDiff {
		return false
	}
	return strings.Contains(prompt, "... [diff truncated") ||
		strings.Contains(prompt, "diff omitted") ||
		strings.Contains(prompt, "diff exceeds 64 KiB")
}

func fitLeadRound2Evidence(
	catalog *leadRound2EvidenceCatalog,
	spec *leadRound2BatchSpec,
	allowTruncate bool,
	prefixEff, baseSuffixEff int,
) (string, bool) {
	available := leadRound2PromptEffectiveLimit - prefixEff - baseSuffixEff
	if len(catalog.renderOrder) > 0 {
		available -= diffpack.EffectivePromptBytes("<shared_evidence>\n</shared_evidence>\n")
	}
	if !allowTruncate {
		if catalog.fullEvidenceEff() > available {
			return "", false
		}
		catalog.applyFullBodies()
	} else {
		catalog.fitEvidenceToBudget(available)
	}
	return renderLeadRound2SharedEvidenceBlock(catalog, spec), true
}

func renderLeadRound2PromptWithDiff(
	ctx *leadRound2PlanContext,
	spec *leadRound2BatchSpec,
	catalog *leadRound2EvidenceCatalog,
	prefix, shared, suffixBase string,
	summaryTruncated bool,
	prefixEff, baseSuffixEff int,
) (string, bool) {
	diffBudget := 0
	if spec.finalCheck && spec.includeNetDiff {
		diffBudget = max(leadRound2PromptEffectiveLimit-prefixEff-diffpack.EffectivePromptBytes(shared)-baseSuffixEff, 0)
	}
	suffix := suffixBase
	if spec.finalCheck && spec.includeNetDiff {
		suffix = renderLeadRound2Suffix(ctx, spec, catalog, summaryTruncated, diffBudget)
	}
	prompt := prefix + shared + suffix
	effective := diffpack.EffectivePromptBytes(prompt)
	for effective > leadRound2PromptEffectiveLimit && diffBudget > 0 {
		over := max(effective-leadRound2PromptEffectiveLimit, 64)
		diffBudget = max(diffBudget-over, 0)
		suffix = renderLeadRound2Suffix(ctx, spec, catalog, summaryTruncated, diffBudget)
		prompt = prefix + shared + suffix
		effective = diffpack.EffectivePromptBytes(prompt)
	}
	if effective > leadRound2PromptEffectiveLimit {
		return "", false
	}
	return prompt, true
}

func leadRound2SpecFindingIDs(ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) []string {
	ids := make([]string, 0, len(spec.findings))
	for _, idx := range spec.findings {
		if idx >= 0 && idx < len(ctx.units) {
			ids = append(ids, ctx.units[idx].finding.ID)
		}
	}
	return ids
}

func leadRound2SpecDelta(ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) string {
	var b strings.Builder
	seen := make(map[int]bool)
	appendHunk := func(idx int) {
		if seen[idx] || idx < 0 || idx >= len(ctx.hunks) {
			return
		}
		seen[idx] = true
		hunk := &ctx.hunks[idx]
		if strings.TrimSpace(hunk.FileHeader) != "" {
			b.WriteString(hunk.FileHeader)
			if !strings.HasSuffix(hunk.FileHeader, "\n") {
				b.WriteByte('\n')
			}
		}
		b.WriteString(strings.TrimRight(hunk.Raw, "\n"))
		b.WriteByte('\n')
	}
	for _, unitIdx := range spec.findings {
		if unitIdx < 0 || unitIdx >= len(ctx.units) {
			continue
		}
		for _, hunkIdx := range ctx.units[unitIdx].hunks {
			appendHunk(hunkIdx)
		}
	}
	for _, hunkIdx := range spec.unowned {
		appendHunk(hunkIdx)
	}
	return b.String()
}

func buildLeadRound2FindingSpecs(ctx *leadRound2PlanContext) []leadRound2BatchSpec {
	if len(ctx.units) == 0 {
		return nil
	}
	specs := make([]leadRound2BatchSpec, 0)
	current := leadRound2BatchSpec{}
	flush := func() {
		if len(current.findings) == 0 {
			return
		}
		specs = append(specs, current)
		current = leadRound2BatchSpec{}
	}
	addUnit := func(unitIdx int) {
		trial := current
		trial.finalCheck = ctx.finalCheck
		trial.findings = append(append([]int(nil), current.findings...), unitIdx)
		if len(trial.findings) > leadBatchMaxDecisionItems {
			flush()
			trial = leadRound2BatchSpec{findings: []int{unitIdx}, finalCheck: ctx.finalCheck}
		} else if len(current.findings) > 0 {
			if _, fits := renderLeadRound2Batch(ctx, &trial); !fits {
				flush()
				trial = leadRound2BatchSpec{findings: []int{unitIdx}, finalCheck: ctx.finalCheck}
			}
		}
		if len(trial.findings) == 1 && len(current.findings) == 0 {
			if _, fits := renderLeadRound2Batch(ctx, &trial); !fits {
				overflowSpec := leadRound2BatchSpec{
					findings:      []int{unitIdx},
					overflow:      true,
					allowTruncate: true,
					finalCheck:    ctx.finalCheck,
				}
				specs = append(specs, overflowSpec)
				current = leadRound2BatchSpec{finalCheck: ctx.finalCheck}
				return
			}
		}
		current = trial
	}
	for i := range ctx.units {
		addUnit(i)
	}
	flush()
	return specs
}

func attachLeadRound2TailEvidence(ctx *leadRound2PlanContext, specs []leadRound2BatchSpec) []leadRound2BatchSpec {
	needsTail := len(ctx.unowned) > 0 || len(ctx.unrefEmp) > 0 || strings.TrimSpace(ctx.req.SpecRerunReport) != ""
	if !needsTail {
		return specs
	}
	report := strings.TrimSpace(ctx.req.SpecRerunReport)
	if updated, ok := tryAttachTailToLastBatch(ctx, specs, report); ok {
		return updated
	}
	sweepSpecs := buildLeadRound2SweepSpecs(ctx, ctx.unowned, ctx.unrefEmp, report)
	return append(specs, sweepSpecs...)
}

func tryAttachTailToLastBatch(
	ctx *leadRound2PlanContext,
	specs []leadRound2BatchSpec,
	report string,
) ([]leadRound2BatchSpec, bool) {
	if len(specs) == 0 || specs[len(specs)-1].overflow {
		return specs, false
	}
	trial := specs[len(specs)-1]
	trial.unowned = append(append([]int(nil), trial.unowned...), ctx.unowned...)
	trial.unrefEmp = append(append([]int(nil), trial.unrefEmp...), ctx.unrefEmp...)
	if report != "" {
		trial.includeSpecRerun = true
		trial.specRerunReport = report
	}
	if _, fits := renderLeadRound2Batch(ctx, &trial); fits {
		specs[len(specs)-1] = trial
		return specs, true
	}
	if len(specs) != 1 {
		return specs, false
	}
	trial.allowTruncate = true
	if _, ok := renderLeadRound2Batch(ctx, &trial); !ok {
		return specs, false
	}
	specs[0] = trial
	return specs, true
}

type leadSweepFileGroup struct {
	path  string
	hunks []int
}

func buildLeadRound2SweepSpecs(
	ctx *leadRound2PlanContext,
	unowned []int,
	unrefEmp []int,
	report string,
) []leadRound2BatchSpec {
	groups := groupSweepHunksByFile(ctx, unowned)
	specs, current := buildSweepFileGroupSpecs(ctx, groups)
	specs, current = attachSweepUnrefEmp(ctx, specs, current, unrefEmp)
	return appendSweepSpecRerun(ctx, specs, current, report)
}

func leadRound2BaseSpec(ctx *leadRound2PlanContext) leadRound2BatchSpec {
	if ctx == nil {
		return leadRound2BatchSpec{}
	}
	return leadRound2BatchSpec{finalCheck: ctx.finalCheck}
}

func groupSweepHunksByFile(ctx *leadRound2PlanContext, unowned []int) []leadSweepFileGroup {
	groups := make([]leadSweepFileGroup, 0)
	byPath := make(map[string]int)
	for _, idx := range unowned {
		if idx < 0 || idx >= len(ctx.hunks) {
			continue
		}
		filePath := ctx.hunks[idx].Path
		groupIdx, ok := byPath[filePath]
		if !ok {
			groupIdx = len(groups)
			byPath[filePath] = groupIdx
			groups = append(groups, leadSweepFileGroup{path: filePath})
		}
		groups[groupIdx].hunks = append(groups[groupIdx].hunks, idx)
	}
	return groups
}

func buildSweepFileGroupSpecs(
	ctx *leadRound2PlanContext,
	groups []leadSweepFileGroup,
) (specs []leadRound2BatchSpec, current *leadRound2BatchSpec) {
	specs = make([]leadRound2BatchSpec, 0)
	initial := leadRound2BaseSpec(ctx)
	current = &initial
	for _, group := range groups {
		trial := *current
		trial.unowned = append(append([]int(nil), current.unowned...), group.hunks...)
		if _, fits := renderLeadRound2Batch(ctx, &trial); fits {
			current = &trial
			continue
		}
		if len(current.unowned) > 0 {
			specs = append(specs, *current)
			trial = leadRound2BatchSpec{unowned: append([]int(nil), group.hunks...), finalCheck: ctx.finalCheck}
			if _, fits := renderLeadRound2Batch(ctx, &trial); fits {
				current = &trial
				continue
			}
		}
		specs = append(specs, leadRound2BatchSpec{unowned: append([]int(nil), group.hunks...), allowTruncate: true, finalCheck: ctx.finalCheck})
		empty := leadRound2BaseSpec(ctx)
		current = &empty
	}
	return specs, current
}

func attachSweepUnrefEmp(
	ctx *leadRound2PlanContext,
	specs []leadRound2BatchSpec,
	current *leadRound2BatchSpec,
	unrefEmp []int,
) (updated []leadRound2BatchSpec, next *leadRound2BatchSpec) {
	if len(unrefEmp) == 0 {
		return specs, current
	}
	if len(specs) > 0 && len(current.unowned) == 0 && len(current.unrefEmp) == 0 && !current.includeSpecRerun {
		last := specs[len(specs)-1]
		last.unrefEmp = append(append([]int(nil), last.unrefEmp...), unrefEmp...)
		if _, fits := renderLeadRound2Batch(ctx, &last); fits {
			specs[len(specs)-1] = last
			return specs, current
		}
		specs = append(specs, leadRound2BatchSpec{unrefEmp: append([]int(nil), unrefEmp...), allowTruncate: true, finalCheck: ctx.finalCheck})
		return specs, current
	}
	trial := *current
	trial.unrefEmp = append(append([]int(nil), current.unrefEmp...), unrefEmp...)
	if _, fits := renderLeadRound2Batch(ctx, &trial); fits {
		return specs, &trial
	}
	if len(current.unowned) > 0 || len(current.unrefEmp) > 0 {
		specs = append(specs, *current)
	}
	specs = append(specs, leadRound2BatchSpec{unrefEmp: append([]int(nil), unrefEmp...), allowTruncate: true, finalCheck: ctx.finalCheck})
	empty := leadRound2BaseSpec(ctx)
	return specs, &empty
}

func appendSweepSpecRerun(
	ctx *leadRound2PlanContext,
	specs []leadRound2BatchSpec,
	current *leadRound2BatchSpec,
	report string,
) []leadRound2BatchSpec {
	if len(current.unowned) > 0 || len(current.unrefEmp) > 0 || current.includeSpecRerun {
		specs = append(specs, *current)
	}
	if report != "" {
		if len(specs) > 0 {
			last := specs[len(specs)-1]
			last.includeSpecRerun = true
			last.specRerunReport = report
			if _, fits := renderLeadRound2Batch(ctx, &last); fits {
				specs[len(specs)-1] = last
				return specs
			}
		}
		trial := leadRound2BatchSpec{includeSpecRerun: true, specRerunReport: report, finalCheck: ctx.finalCheck}
		if _, fits := renderLeadRound2Batch(ctx, &trial); !fits {
			trial.allowTruncate = true
		}
		specs = append(specs, trial)
		return specs
	}
	if len(specs) == 0 {
		specs = append(specs, leadRound2BaseSpec(ctx))
	}
	return specs
}

// leadRound2EvidenceCatalog deduplicates delta hunks and empirical layers for a
// single emitted batch and assigns readable d_N / emp_N IDs and refs.
type leadRound2EvidenceCatalog struct {
	deltaEntries []leadRound2DeltaEntry
	empEntries   []leadRound2EmpEntry
	deltaByHunk  map[int]int
	deltaByBody  map[string]int
	empByLayer   map[int]int
	empByBody    map[string]int
	renderOrder  []leadRound2EvidenceRef
}

type leadRound2EvidenceRef struct {
	kind  string
	index int
}

type leadRound2DeltaEntry struct {
	ID           string
	Path         string
	StartLine    int
	EndLine      int
	Status       string
	AddedLines   int
	DeletedLines int
	Raw          string
	FullBytes    int
	Body         string
	Truncated    bool
	Full         bool
	InlineStart  int
	InlineEnd    int
	Pointer      string
	AnchorLine   int
}

func (e *leadRound2DeltaEntry) rawBody() string {
	return e.Raw
}

func (e *leadRound2DeltaEntry) ref() string {
	return sharedEvidenceRef(e.ID, e.Path, e.StartLine, e.EndLine)
}

type leadRound2EmpEntry struct {
	ID        string
	FullBody  string
	Attrs     string
	FullBytes int
	Body      string
	Truncated bool
	Full      bool
	Notice    string
	Pointer   string
}

func (e *leadRound2EmpEntry) ref() string {
	return e.ID
}

func buildLeadRound2EvidenceCatalog(
	ctx *leadRound2PlanContext,
	spec *leadRound2BatchSpec,
) *leadRound2EvidenceCatalog {
	catalog := &leadRound2EvidenceCatalog{
		deltaByHunk: make(map[int]int),
		deltaByBody: make(map[string]int),
		empByLayer:  make(map[int]int),
		empByBody:   make(map[string]int),
	}
	anchorLine := leadRound2OverflowAnchorLine(ctx, spec)
	catalog.addDeltaHunks(ctx, leadRound2OrderedHunks(ctx, spec, anchorLine), anchorLine)
	catalog.addEmpiricalLayers(ctx, leadRound2OrderedEmpiricalLayers(ctx, spec))
	return catalog
}

func leadRound2OverflowAnchorLine(ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) int {
	if spec == nil || !spec.overflow || len(spec.findings) == 0 {
		return 0
	}
	unitIdx := spec.findings[0]
	if unitIdx < 0 || unitIdx >= len(ctx.units) {
		return 0
	}
	return ctx.units[unitIdx].finding.StartLine
}

func leadRound2OrderedHunks(
	ctx *leadRound2PlanContext,
	spec *leadRound2BatchSpec,
	anchorLine int,
) []int {
	order := make([]int, 0)
	for _, unitIdx := range spec.findings {
		if unitIdx < 0 || unitIdx >= len(ctx.units) {
			continue
		}
		unit := &ctx.units[unitIdx]
		unitHunks := append([]int(nil), unit.hunks...)
		if spec.overflow {
			sortOverflowHunks(ctx, unit, unitHunks, anchorLine)
		}
		order = append(order, unitHunks...)
	}
	return append(order, spec.unowned...)
}

func leadRound2OrderedEmpiricalLayers(ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) []int {
	order := make([]int, 0)
	for _, unitIdx := range spec.findings {
		if unitIdx >= 0 && unitIdx < len(ctx.units) {
			order = append(order, ctx.units[unitIdx].empLayers...)
		}
	}
	return append(order, spec.unrefEmp...)
}

func (c *leadRound2EvidenceCatalog) addDeltaHunks(
	ctx *leadRound2PlanContext,
	hunkOrder []int,
	anchorLine int,
) {
	for _, hunkIdx := range hunkOrder {
		if hunkIdx < 0 || hunkIdx >= len(ctx.hunks) {
			continue
		}
		if _, ok := c.deltaByHunk[hunkIdx]; ok {
			continue
		}
		hunk := &ctx.hunks[hunkIdx]
		key := leadDeltaHunkIdentity(hunk)
		if existing, ok := c.deltaByBody[key]; ok {
			c.deltaByHunk[hunkIdx] = existing
			continue
		}
		c.appendDeltaHunk(hunkIdx, hunk, key, anchorLine)
	}
}

func (c *leadRound2EvidenceCatalog) appendDeltaHunk(
	hunkIdx int,
	hunk *leadDeltaHunk,
	key string,
	anchorLine int,
) {
	id := fmt.Sprintf("d_%d", len(c.deltaEntries)+1)
	entry := leadRound2DeltaEntry{
		ID:           id,
		Path:         hunk.Path,
		StartLine:    hunk.StartLine,
		EndLine:      hunk.EndLine,
		Status:       hunk.Status,
		AddedLines:   hunk.AddedLines,
		DeletedLines: hunk.DeletedLines,
		Raw:          hunk.Raw,
		FullBytes:    hunk.EffBytes,
		AnchorLine:   anchorLine,
	}
	entry.FullBytes = diffpack.EffectivePromptBytes(renderLeadRound2DeltaSlice(&entry))
	idx := len(c.deltaEntries)
	c.deltaEntries = append(c.deltaEntries, entry)
	c.deltaByHunk[hunkIdx] = idx
	c.deltaByBody[key] = idx
	c.renderOrder = append(c.renderOrder, leadRound2EvidenceRef{kind: leadEvidenceKindDelta, index: idx})
}

func leadDeltaHunkIdentity(hunk *leadDeltaHunk) string {
	if hunk == nil {
		return ""
	}
	return fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%s\x00%s",
		hunk.Path, hunk.OldPath, hunk.StartLine, hunk.EndLine, hunk.Status, strings.TrimSpace(hunk.Raw))
}

func leadEmpiricalLayerIdentity(attrs, body string) string {
	return strings.TrimSpace(attrs) + "\x00" + body
}

func (c *leadRound2EvidenceCatalog) addEmpiricalLayers(ctx *leadRound2PlanContext, layerOrder []int) {
	if ctx.emp == nil {
		return
	}
	for _, layerIdx := range layerOrder {
		if layerIdx < 0 || layerIdx >= len(ctx.emp.layers) {
			continue
		}
		if _, ok := c.empByLayer[layerIdx]; ok {
			continue
		}
		body := ctx.emp.layers[layerIdx]
		key := leadEmpiricalLayerIdentity(ctx.emp.attrs, body)
		if existing, ok := c.empByBody[key]; ok {
			c.empByLayer[layerIdx] = existing
			continue
		}
		c.appendEmpiricalLayer(layerIdx, body, ctx.emp.attrs)
	}
}

func (c *leadRound2EvidenceCatalog) appendEmpiricalLayer(layerIdx int, body, attrs string) {
	id := fmt.Sprintf("emp_%d", len(c.empEntries)+1)
	entry := leadRound2EmpEntry{
		ID:        id,
		FullBody:  body,
		Attrs:     attrs,
		FullBytes: diffpack.EffectivePromptBytes(renderLeadRound2EmpiricalBlock(&leadRound2EmpEntry{ID: id, FullBody: body, Attrs: attrs})),
	}
	idx := len(c.empEntries)
	c.empEntries = append(c.empEntries, entry)
	c.empByLayer[layerIdx] = idx
	c.empByBody[leadEmpiricalLayerIdentity(attrs, body)] = idx
	c.renderOrder = append(c.renderOrder, leadRound2EvidenceRef{kind: leadEvidenceKindEmpirical, index: idx})
}

func sortOverflowHunks(ctx *leadRound2PlanContext, unit *leadRound2FindingPlan, hunks []int, anchorLine int) {
	sort.SliceStable(hunks, func(i, j int) bool {
		hi := &ctx.hunks[hunks[i]]
		hj := &ctx.hunks[hunks[j]]
		di := hunkAnchorDistance(hi, unit.target, anchorLine)
		dj := hunkAnchorDistance(hj, unit.target, anchorLine)
		if di != dj {
			return di < dj
		}
		return hi.Order < hj.Order
	})
}

func hunkAnchorDistance(hunk *leadDeltaHunk, target string, anchorLine int) int {
	base := 0
	if target != "" && hunk.Path != target && hunk.OldPath != target {
		base = 1 << 20
	}
	if anchorLine <= 0 {
		return base
	}
	if anchorLine < hunk.StartLine {
		return base + hunk.StartLine - anchorLine
	}
	if anchorLine > hunk.EndLine {
		return base + anchorLine - hunk.EndLine
	}
	return base
}

func (c *leadRound2EvidenceCatalog) applyFullBodies() {
	for i := range c.deltaEntries {
		c.deltaEntries[i].Body = c.deltaEntries[i].rawBody()
		c.deltaEntries[i].Full = true
	}
	for i := range c.empEntries {
		c.empEntries[i].Body = c.empEntries[i].FullBody
		c.empEntries[i].Full = true
	}
}

func (c *leadRound2EvidenceCatalog) fullEvidenceEff() int {
	total := 0
	for i := range c.deltaEntries {
		total += c.deltaEntries[i].FullBytes
	}
	for i := range c.empEntries {
		total += c.empEntries[i].FullBytes
	}
	return total
}

func (c *leadRound2EvidenceCatalog) deltaRawBodies() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.deltaEntries))
	for i := range c.deltaEntries {
		if raw := strings.TrimSpace(c.deltaEntries[i].Raw); raw != "" {
			out = append(out, raw)
		}
	}
	return out
}

func filterNetDiffHunks(netDiff string, hunkRaws []string) string {
	filtered := netDiff
	for _, raw := range hunkRaws {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if replaced := strings.ReplaceAll(filtered, raw+"\n", ""); replaced != filtered {
			filtered = replaced
			continue
		}
		filtered = strings.ReplaceAll(filtered, raw, "")
	}
	return filtered
}

func (c *leadRound2EvidenceCatalog) anyTruncated() bool {
	for i := range c.deltaEntries {
		if c.deltaEntries[i].Truncated {
			return true
		}
	}
	for i := range c.empEntries {
		if c.empEntries[i].Truncated {
			return true
		}
	}
	return false
}

func (c *leadRound2EvidenceCatalog) fitEvidenceToBudget(available int) {
	if c == nil {
		return
	}
	minTotal := 0
	minimums := make([]int, len(c.renderOrder))
	for i, ref := range c.renderOrder {
		minimums[i] = c.minimumRenderCost(ref)
		minTotal += minimums[i]
	}
	slack := max(available-minTotal, 0)
	for i, ref := range c.renderOrder {
		budget := minimums[i] + slack
		remaining := budget
		switch ref.kind {
		case leadEvidenceKindDelta:
			fitDeltaEntry(&c.deltaEntries[ref.index], &remaining)
		case leadEvidenceKindEmpirical:
			fitEmpEntry(&c.empEntries[ref.index], &remaining)
		}
		used := budget - remaining
		if extra := max(used-minimums[i], 0); extra > 0 {
			slack = max(slack-extra, 0)
		}
	}
}

func (c *leadRound2EvidenceCatalog) minimumRenderCost(ref leadRound2EvidenceRef) int {
	switch ref.kind {
	case leadEvidenceKindDelta:
		if ref.index < 0 || ref.index >= len(c.deltaEntries) {
			return 0
		}
		copied := c.deltaEntries[ref.index]
		copied.Body = ""
		copied.Pointer = ""
		copied.InlineStart = 0
		copied.InlineEnd = 0
		copied.Truncated = true
		copied.Full = false
		return diffpack.EffectivePromptBytes(renderLeadRound2DeltaSlice(&copied))
	case leadEvidenceKindEmpirical:
		if ref.index < 0 || ref.index >= len(c.empEntries) {
			return 0
		}
		copied := c.empEntries[ref.index]
		copied.Body = ""
		copied.Notice = ""
		copied.Pointer = ""
		copied.Truncated = true
		return diffpack.EffectivePromptBytes(renderLeadRound2EmpiricalBlock(&copied))
	default:
		return 0
	}
}

func fitDeltaEntry(entry *leadRound2DeltaEntry, remaining *int) {
	if entry == nil || remaining == nil {
		return
	}
	entry.Body = entry.Raw
	entry.Truncated = false
	entry.Pointer = ""
	entry.Full = false
	entry.InlineStart = 0
	entry.InlineEnd = 0
	if entry.FullBytes <= *remaining {
		entry.Full = true
		*remaining -= entry.FullBytes
		return
	}
	// Minimal truncated header must be accounted for even when no body or
	// pointer fits; otherwise the rendered shared_evidence block overruns the
	// batch budget.
	entry.Body = ""
	entry.Truncated = true
	baseCost := diffpack.EffectivePromptBytes(renderLeadRound2DeltaSlice(entry))
	if baseCost > *remaining {
		*remaining -= baseCost
		return
	}
	*remaining -= baseCost
	budget := *remaining
	if budget < leadMinGiantExcerptBytes {
		return
	}
	anchor := entry.AnchorLine
	if anchor <= 0 {
		anchor = entry.StartLine
	}
	for range 3 {
		entry.Body = ""
		entry.Pointer = ""
		entry.InlineStart = 0
		entry.InlineEnd = 0
		entry.Truncated = true
		cost, ok := applyDeltaExcerpt(entry, anchor, budget)
		if !ok {
			break
		}
		incremental := cost - baseCost
		if incremental <= *remaining {
			if incremental > 0 {
				*remaining -= incremental
			}
			return
		}
		over := incremental - *remaining
		if budget-over-64 < leadMinGiantExcerptBytes {
			break
		}
		budget -= over + 64
	}
	entry.Body = ""
	entry.InlineStart = 0
	entry.InlineEnd = 0
	entry.Truncated = true
	entry.Pointer = renderLeadDeltaPointer(entry, 0, 0, nil)
	pointerCost := diffpack.EffectivePromptBytes(entry.Pointer)
	if pointerCost <= *remaining {
		*remaining -= pointerCost
		return
	}
	entry.Pointer = ""
}

func applyDeltaExcerpt(entry *leadRound2DeltaEntry, anchor, bodyBudget int) (int, bool) {
	if bodyBudget < leadMinGiantExcerptBytes {
		return 0, false
	}
	excerpt, inlineStart, inlineEnd, omitted := extractHunkExcerpt(entry.Raw, anchor, bodyBudget)
	if strings.TrimSpace(excerpt) == "" {
		return 0, false
	}
	entry.Body = excerpt
	entry.InlineStart = inlineStart
	entry.InlineEnd = inlineEnd
	entry.Pointer = renderLeadDeltaPointer(entry, inlineStart, inlineEnd, omitted)
	cost := diffpack.EffectivePromptBytes(renderLeadRound2DeltaSlice(entry)) + diffpack.EffectivePromptBytes(entry.Pointer)
	return cost, true
}

func fitEmpEntry(entry *leadRound2EmpEntry, remaining *int) {
	if entry == nil || remaining == nil {
		return
	}
	entry.Body = entry.FullBody
	entry.Truncated = false
	entry.Notice = ""
	entry.Pointer = ""
	if entry.FullBytes <= *remaining {
		*remaining -= entry.FullBytes
		return
	}
	entry.Body = ""
	entry.Truncated = true
	entry.Notice = ""
	baseCost := diffpack.EffectivePromptBytes(renderLeadRound2EmpiricalBlock(entry))
	if baseCost > *remaining {
		*remaining -= baseCost
		return
	}
	*remaining -= baseCost
	entry.Notice = empiricalTruncNotice
	noticeCost := diffpack.EffectivePromptBytes(renderLeadRound2EmpiricalBlock(entry)) - baseCost
	if noticeCost > *remaining {
		entry.Notice = ""
		return
	}
	bodyBudget := *remaining - noticeCost
	if bodyBudget <= 0 {
		entry.Body = ""
		*remaining -= noticeCost
		return
	}
	entry.Body = capPromptText(entry.FullBody, bodyBudget)
	if strings.TrimSpace(entry.Body) == "" {
		*remaining -= noticeCost
		return
	}
	cost := diffpack.EffectivePromptBytes(renderLeadRound2EmpiricalBlock(entry))
	if incremental := cost - baseCost; incremental > *remaining {
		entry.Body = ""
		*remaining -= noticeCost
		return
	}
	*remaining -= max(cost-baseCost, 0)
}

func renderLeadRound2DeltaSlice(entry *leadRound2DeltaEntry) string {
	if entry == nil {
		return ""
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "<delta_slice id=%q path=%q lines=%q", entry.ID, entry.Path, sharedLineSpanText(entry.StartLine, entry.EndLine))
	if entry.Truncated {
		b.WriteString(" truncated=\"true\"")
		if entry.InlineStart > 0 && entry.InlineEnd > 0 {
			_, _ = fmt.Fprintf(&b, " inline_lines=%q", sharedLineSpanText(entry.InlineStart, entry.InlineEnd))
		}
	}
	b.WriteString(">\n")
	body := entry.Body
	if !entry.Full && !entry.Truncated && body == "" {
		body = entry.rawBody()
	}
	if strings.TrimSpace(body) != "" {
		b.WriteString(strings.TrimRight(body, "\n"))
		b.WriteByte('\n')
	}
	b.WriteString("</delta_slice>\n")
	return b.String()
}

func renderLeadDeltaPointer(entry *leadRound2DeltaEntry, inlineStart, inlineEnd int, omitted []candidateLineRange) string {
	if entry == nil {
		return ""
	}
	var b strings.Builder
	unexpanded := sharedLineSpanText(entry.StartLine, entry.EndLine)
	if len(omitted) > 0 {
		parts := make([]string, 0, len(omitted))
		for i := range omitted {
			parts = append(parts, sharedLineSpanText(omitted[i].start, omitted[i].end))
		}
		unexpanded = strings.Join(parts, ",")
	}
	_, _ = fmt.Fprintf(&b, "<delta_pointer ref=%q path=%q lines=%q bytes=\"%d\"",
		entry.ref(), entry.Path, unexpanded, entry.FullBytes)
	if inlineStart > 0 && inlineEnd > 0 {
		_, _ = fmt.Fprintf(&b, " inline_lines=%q full_lines=%q", sharedLineSpanText(inlineStart, inlineEnd), sharedLineSpanText(entry.StartLine, entry.EndLine))
	}
	b.WriteString(">unexpanded range; inspect with read-only tools</delta_pointer>\n")
	return b.String()
}

func renderLeadRound2EmpiricalBlock(entry *leadRound2EmpEntry) string {
	if entry == nil {
		return ""
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "<cr_empirical_test_run id=%q", entry.ID)
	if strings.TrimSpace(entry.Attrs) != "" {
		b.WriteByte(' ')
		b.WriteString(strings.TrimSpace(entry.Attrs))
	}
	if entry.Truncated {
		b.WriteString(" truncated=\"true\"")
	}
	b.WriteString(">\n")
	body := entry.Body
	if body == "" && !entry.Truncated {
		body = entry.FullBody
	}
	if strings.TrimSpace(body) != "" {
		b.WriteString(strings.TrimRight(body, "\n"))
		b.WriteByte('\n')
	}
	if strings.TrimSpace(entry.Notice) != "" {
		b.WriteString(entry.Notice)
		if !strings.HasSuffix(entry.Notice, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString("</cr_empirical_test_run>\n")
	return b.String()
}

func renderLeadRound2SharedEvidenceBlock(catalog *leadRound2EvidenceCatalog, spec *leadRound2BatchSpec) string {
	if catalog == nil {
		return ""
	}
	if len(catalog.renderOrder) == 0 {
		return ""
	}
	_ = spec
	var b strings.Builder
	b.WriteString("<shared_evidence>\n")
	for _, ref := range catalog.renderOrder {
		switch ref.kind {
		case leadEvidenceKindDelta:
			entry := &catalog.deltaEntries[ref.index]
			b.WriteString(renderLeadRound2DeltaSlice(entry))
			if strings.TrimSpace(entry.Pointer) != "" {
				b.WriteString(entry.Pointer)
			}
		case leadEvidenceKindEmpirical:
			entry := &catalog.empEntries[ref.index]
			b.WriteString(renderLeadRound2EmpiricalBlock(entry))
			if strings.TrimSpace(entry.Pointer) != "" {
				b.WriteString(entry.Pointer)
			}
		}
	}
	b.WriteString("</shared_evidence>\n")
	return b.String()
}

func renderLeadRound2Prefix(
	ctx *leadRound2PlanContext,
	spec *leadRound2BatchSpec,
	enableTools bool,
	maxTurns int,
) string {
	req := ctx.req
	var b strings.Builder
	writeLeadRound2Header(&b, ctx, spec)
	writeLeadRound2Rules(&b, spec, enableTools, maxTurns)
	writeRound2ContextBlocks(&b, req, ctx.docs, ctx.precedent)
	writeLeadRound2ClosedAnchors(&b, ctx, spec)
	writeLeadRound2Ledger(&b, ctx, spec)
	writeLeadRound2AdvisoryHints(&b, ctx, spec)
	return b.String()
}

func writeLeadRound2Header(b *strings.Builder, ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) {
	req := ctx.req
	_, _ = fmt.Fprintf(b, "<cr_lead_reviewer round=\"%d\" final_check=\"%t\"", req.Round, req.IsFinalCheck)
	if spec.batchID != "" && !spec.finalCheck {
		_, _ = fmt.Fprintf(b, " batch=%q", spec.batchID)
	}
	b.WriteString(">\n")
	if req.IsFinalCheck {
		b.WriteString("You are performing the ONE-TIME heavy-rewrite final sweep across the entire latest Net Diff.\n")
	} else {
		b.WriteString("You are the Lead Reviewer evaluating per-Finding verification packets against the active Findings ledger.\n")
	}
	_, _ = fmt.Fprintf(b, "session_id: %s\nbase_ref: %s\ntree_sha: %s\n", req.SessionID, req.BaseRef, req.TreeSHA)
	if req.ResumeToken != "" {
		_, _ = fmt.Fprintf(b, "resume_token: %s\n", req.ResumeToken)
	}
	if req.PatchPath != "" {
		_, _ = fmt.Fprintf(b, "snapshot_patch_path: %s\n", req.PatchPath)
	}
	if strings.TrimSpace(req.ResolvedSpecPath) != "" {
		_, _ = fmt.Fprintf(b, "resolved_spec_path: %s\n", req.ResolvedSpecPath)
	}
	if spec.finalCheck {
		return
	}
	batchID := spec.batchID
	if batchID == "" {
		batchID = leadRound2DefaultBatchID
	}
	ids := leadRound2SpecFindingIDs(ctx, spec)
	_, _ = fmt.Fprintf(b, "batch_id: %s\ndecision_items: %d\n", batchID, len(ids))
	if len(ids) > 0 {
		_, _ = fmt.Fprintf(b, "batch_finding_ids: %s\n", strings.Join(ids, ", "))
	}
	if len(spec.findings) > 0 {
		b.WriteString("This prompt contains only this disjoint batch's Findings; emit finding_updates[] only for batch_finding_ids.\n")
	}
	if len(spec.unowned) > 0 {
		b.WriteString("This delta_sweep batch also reviews the isolated unowned DeltaDiff hunks exactly once.\n")
	}
}

func writeLeadRound2Rules(b *strings.Builder, spec *leadRound2BatchSpec, enableTools bool, maxTurns int) {
	b.WriteString("\n[ROUND 2..N REVIEW RULES]\n")
	b.WriteString("1. Precedence hierarchy: unchanged authority docs & active Precedents > Spec > generic simplification baseline. Drop residual 'simplification' findings that conflict with explicit Spec requirements.\n")
	b.WriteString("2. Verify every eligible fix or evidence-backed Rebuttal inside its matching verification packet. Emit finding_updates[] ONLY for this round's pending blocking Findings listed in batch_finding_ids and this batch's findings ledger (status open or partial): always emit an update for every pending blocking Finding in batch_finding_ids that has an author response this round; omit Findings with no response and never emit updates for advisory or already-closed Findings.\n")
	b.WriteString("3. Only accept a fix ('fixed') when the patch and verification evidence completely resolve the root cause; use 'partial' whenever an action='fix' response modifies the finding's target function or lines in delta_refs (even if only tightening a threshold/guard while leaving part of the defect unresolved) OR when required verification/regression-test evidence is missing/invalid, and use 'open' strictly when no meaningful progress was made because the target function/lines were not modified at all.\n")
	b.WriteString("4. For accepted Rebuttals representing a durable repo convention or exception, populate nominate_precedent.\n")
	b.WriteString("5. Evidence is deduplicated in the top-level shared_evidence sibling block; verification packets reference exact slices via readable foreign keys delta_refs=\"id@path:start-end\" and empirical_ref=\"id\". Resolve referenced bodies from shared_evidence; never assume a packet body is repeated inline.\n")
	b.WriteString("6. When final_check=false, emit delta_new_findings ('blocking' regressions or 'advisory' items passing [ADVISORY QUALITY BAR]) ONLY for lines modified in this batch's referenced delta slices or unowned delta summary (or spillover_diff when present), or broken callers outside those lines with is_downstream_breakage: true; NEVER emit belated findings on untouched Round 1 lines. When final_check=true, inspect all of net_diff.\n")
	b.WriteString("7. Scan every modified line in the verification packets and unowned delta summary (resolving delta_refs/empirical_ref via top-level shared_evidence; and net_diff on final_check) for regressions (including removed guards/nil checks) before emitting the verdict.\n")
	b.WriteString("8. When an active exemption Precedent contradicts a new finding, drop it from delta_new_findings and record it in suppressed_by_precedent; NEVER leave the same issue in both delta_new_findings and suppressed_by_precedent.\n")
	b.WriteString("9. Advisory Findings never appear in the ledger or closed anchors; when final_check=true, advisory dedupe hints list only file:line | title so you do not re-file an existing advisory.\n")
	b.WriteString("10. Respond with ONLY a valid JSON object matching the required Round 2 schema.\n")
	nextRule := 11
	if spec.includeSpecRerun {
		_, _ = fmt.Fprintf(b, "%d. A Spec delta re-review ran this round because a resolved Spec blob changed (spec_rerun_report). You MAY emit delta_new_findings on unchanged code lines when they violate a newly added/modified Spec clause; cite the exact spec_path:start-end clause from the changed/affected section in BOTH rule_or_spec_ref and evidence (is_downstream_breakage: true may be set for unchanged downstream code). Findings citing unchanged old Spec clauses are hard-filtered by Delta Scope Lock even when is_downstream_breakage is true.\n", nextRule)
		nextRule++
	}
	writeLeadRound2ToolBudgetRule(b, nextRule, enableTools, maxTurns, spec.finalCheck, spec.overflow)
	writeArchitecturalArbitrationGuard(b)
	writeBlockingAdmissionAndCompactnessContract(b)
	writeAdvisoryQualityBar(b)
	writeVerificationQualityBar(b)
}

func writeLeadRound2ClosedAnchors(b *strings.Builder, ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) {
	if !spec.includeClosedAnchors || len(ctx.closed) == 0 {
		return
	}
	b.WriteString("\n<closed_findings_anchors>\n")
	for i := range ctx.closed {
		f := &ctx.closed[i]
		_, _ = fmt.Fprintf(b, "- %s [%s] %s %s\n", f.ID, f.Status, formatAnchorLocation(f), f.Title)
	}
	b.WriteString("</closed_findings_anchors>\n")
}

func writeLeadRound2Ledger(b *strings.Builder, ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) {
	findingsJSON, err := json.MarshalIndent(leadRound2LedgerFindings(ctx, spec), "", "  ")
	if err != nil {
		findingsJSON = []byte("[]")
	}
	b.WriteString("\n<findings_ledger>\n")
	b.Write(findingsJSON)
	b.WriteString("\n</findings_ledger>\n")
}

func writeLeadRound2AdvisoryHints(b *strings.Builder, ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) {
	if !spec.includeAdvisoryHints || len(ctx.advisory) == 0 {
		return
	}
	b.WriteString("\n<advisory_dedupe_hints>\n")
	for i := range ctx.advisory {
		f := &ctx.advisory[i]
		_, _ = fmt.Fprintf(b, "- %s\n", formatAdvisoryDedupeHint(f))
	}
	b.WriteString("</advisory_dedupe_hints>\n")
}

func leadRound2LedgerFindings(ctx *leadRound2PlanContext, spec *leadRound2BatchSpec) []protocol.Finding {
	if len(spec.findings) == 0 {
		if len(ctx.units) == 0 {
			return ctx.active
		}
		return []protocol.Finding{}
	}
	out := make([]protocol.Finding, 0, len(spec.findings))
	for _, idx := range spec.findings {
		if idx >= 0 && idx < len(ctx.units) {
			out = append(out, ctx.units[idx].finding)
		}
	}
	return out
}

func renderLeadRound2Suffix(
	ctx *leadRound2PlanContext,
	spec *leadRound2BatchSpec,
	catalog *leadRound2EvidenceCatalog,
	summaryTruncated bool,
	diffBudget int,
) string {
	var b strings.Builder
	writeLeadRound2Packets(&b, ctx, spec, catalog)
	if len(spec.unowned) > 0 {
		writeLeadUnownedDeltaSummary(&b, ctx, spec, catalog, summaryTruncated)
	}
	if spec.includeSpecRerun && strings.TrimSpace(spec.specRerunReport) != "" {
		report := strings.TrimSpace(spec.specRerunReport)
		if len(report) > leadSpecRerunReportMaxBytes {
			report = report[:leadSpecRerunReportMaxBytes] + "\n... [spec rerun report truncated]"
		}
		b.WriteString("\n<spec_rerun_report>\n")
		b.WriteString(report)
		if !strings.HasSuffix(report, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("</spec_rerun_report>\n")
	}
	if spec.finalCheck && spec.includeNetDiff {
		referenced := catalog.deltaRawBodies()
		delta := filterNetDiffHunks(ctx.req.DeltaDiff, referenced)
		net := filterNetDiffHunks(ctx.req.NetDiff, referenced)
		deltaBudget, netBudget := splitLeadDiffBudget(diffBudget, delta, net)
		if deltaBudget >= maxInlineDiffBytes {
			writeRound2DeltaDiff(&b, ctx.req.Round, delta, ctx.req.PatchPath)
		} else {
			writeRound2DeltaDiffLimit(&b, ctx.req.Round, delta, ctx.req.PatchPath, deltaBudget)
		}
		if netBudget >= maxInlineDiffBytes {
			writeLeadNetDiff(&b, net, ctx.req.PatchPath)
		} else {
			writeLeadNetDiffLimit(&b, net, ctx.req.PatchPath, netBudget)
		}
	}
	writeExemptionPrecedentEnforcement(&b, ctx.precedent, "delta_new_findings")
	b.WriteString("</cr_lead_reviewer>\n")
	return b.String()
}

func splitLeadDiffBudget(total int, delta, net string) (deltaBudget, netBudget int) {
	if total <= 0 {
		return 0, 0
	}
	deltaEmpty := strings.TrimSpace(delta) == ""
	netEmpty := strings.TrimSpace(net) == ""
	switch {
	case deltaEmpty && netEmpty:
		return 0, 0
	case deltaEmpty:
		return 0, total
	case netEmpty:
		return total, 0
	}
	deltaEff := diffpack.EffectivePromptBytes(delta)
	netEff := diffpack.EffectivePromptBytes(net)
	if deltaEff+netEff <= total {
		return deltaEff, netEff
	}
	half := total / 2
	if deltaEff <= half {
		return deltaEff, total - deltaEff
	}
	if netEff <= half {
		return total - netEff, netEff
	}
	return half, total - half
}

func writeLeadRound2ToolBudgetRule(
	b *strings.Builder,
	ruleNo int,
	enableTools bool,
	maxTurns int,
	finalCheck bool,
	overflow bool,
) {
	switch {
	case finalCheck:
		_, _ = fmt.Fprintf(b, "%d. Hard turn budget: final_check has tools enabled (DisableTools=false, MaxTurns=0). Use at most 1 parallel Read turn ONLY to inspect paths or line ranges not inlined in net_diff, verification packets, or omitted files; after at most 1 parallel Read turn, call NO tools and output the JSON object immediately.\n", ruleNo)
	case overflow:
		_, _ = fmt.Fprintf(b, "%d. Hard turn budget: read-only tools are enabled ONLY for this oversized Finding overflow batch (DisableTools=false, MaxTurns=%d). Prefer the inlined anchor-neighborhood hunk and use at most 2 parallel Read turns ONLY to inspect paths or line ranges listed in delta_pointer unexpanded pointers; then call NO tools and output the JSON object immediately.\n", ruleNo, maxTurns)
	case enableTools:
		_, _ = fmt.Fprintf(b, "%d. Hard turn budget: some verification input was truncated or split (DisableTools=false, MaxTurns=0). Use at most 1 parallel Read turn ONLY to inspect files or line ranges referenced by delta_pointer unexpanded pointers or omitted empirical output; after at most 1 parallel Read turn, call NO tools and output the JSON object immediately.\n", ruleNo)
	default:
		_, _ = fmt.Fprintf(b, "%d. Hard turn budget: ZERO tool turns (DisableTools=true, MaxTurns=0). All verification packets, shared_evidence slices, and deltas are complete and inlined; do NOT call any tool; output the JSON object immediately.\n", ruleNo)
	}
}

func writeLeadRound2Packets(b *strings.Builder, ctx *leadRound2PlanContext, spec *leadRound2BatchSpec, catalog *leadRound2EvidenceCatalog) {
	if len(spec.findings) == 0 || catalog == nil {
		return
	}
	b.WriteString("\n<verification_packets>\n")
	for _, unitIdx := range spec.findings {
		if unitIdx < 0 || unitIdx >= len(ctx.units) {
			continue
		}
		unit := &ctx.units[unitIdx]
		f := &unit.finding
		deltaRefs := catalog.deltaRefsForHunks(unit.hunks)
		empRefs := catalog.empRefsForLayers(unit.empLayers)
		_, _ = fmt.Fprintf(b, "<verification_packet finding_id=%q status=%q severity=%q location=%q",
			f.ID, string(f.Status), string(f.Severity), formatAnchorLocation(f))
		if len(deltaRefs) > 0 {
			_, _ = fmt.Fprintf(b, " delta_refs=%q", strings.Join(deltaRefs, ","))
		}
		if len(empRefs) > 0 {
			_, _ = fmt.Fprintf(b, " empirical_ref=%q", strings.Join(empRefs, ","))
		}
		touched := ctx.req.FindingTestTouched[f.ID]
		_, _ = fmt.Fprintf(b, " tests_touched=\"%t\">\n", touched)
		writePacketHistorySummary(b, f)
		writePacketAuthorResponse(b, unit.response)
		if len(deltaRefs) == 0 {
			b.WriteString("<delta_refs count=\"0\">(no owned delta hunks matched by exact path, paired test, or changed symbol this round)</delta_refs>\n")
		}
		b.WriteString("</verification_packet>\n")
	}
	b.WriteString("</verification_packets>\n")
}

func (c *leadRound2EvidenceCatalog) deltaRefsForHunks(hunkIndices []int) []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(hunkIndices))
	seen := make(map[string]bool)
	for _, hunkIdx := range hunkIndices {
		entryIdx, ok := c.deltaByHunk[hunkIdx]
		if !ok {
			continue
		}
		ref := c.deltaEntries[entryIdx].ref()
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

func (c *leadRound2EvidenceCatalog) empRefsForLayers(layerIndices []int) []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(layerIndices))
	seen := make(map[string]bool)
	for _, layerIdx := range layerIndices {
		entryIdx, ok := c.empByLayer[layerIdx]
		if !ok {
			continue
		}
		ref := c.empEntries[entryIdx].ref()
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

func writeLeadUnownedDeltaSummary(
	b *strings.Builder,
	ctx *leadRound2PlanContext,
	spec *leadRound2BatchSpec,
	catalog *leadRound2EvidenceCatalog,
	truncated bool,
) {
	if b == nil || ctx == nil || spec == nil || catalog == nil || len(spec.unowned) == 0 {
		return
	}
	totalEff := 0
	for _, hunkIdx := range spec.unowned {
		if hunkIdx >= 0 && hunkIdx < len(ctx.hunks) {
			totalEff += ctx.hunks[hunkIdx].EffBytes
		}
	}
	_, _ = fmt.Fprintf(b, "\n<unowned_delta_summary truncated=\"%t\" effective_bytes=\"%d\">\n", truncated, totalEff)
	b.WriteString("<manifest>\n")
	for _, hunkIdx := range spec.unowned {
		entryIdx, ok := catalog.deltaByHunk[hunkIdx]
		if !ok {
			continue
		}
		entry := &catalog.deltaEntries[entryIdx]
		_, _ = fmt.Fprintf(b, "- [%s] %s %s (+%d/-%d)\n",
			entry.Status, entry.Path, entry.ref(), entry.AddedLines, entry.DeletedLines)
	}
	b.WriteString("</manifest>\n")
	if truncated {
		b.WriteString("... [unowned delta exceeded the single-batch 64 KiB effective cap; inline excerpt trimmed or split by file; inspect delta_pointer ranges with read-only tools in at most 1 parallel Read turn]\n")
	}
	b.WriteString("</unowned_delta_summary>\n")
}

type excerptBodyLine struct {
	raw     string
	newLine int
	oldLine int
	changed bool
}

func extractHunkExcerpt(raw string, anchorLine, budget int) (body string, inlineStart, inlineEnd int, omitted []candidateLineRange) {
	if budget <= 0 {
		return "", 0, 0, nil
	}
	header, newStart, bodyLines, ok := parseExcerptBody(raw)
	if !ok {
		cut, _ := diffpack.CutDualCapLineAndUTF8Safe(strings.TrimRight(raw, "\n"), budget, budget*2)
		return cut, 0, 0, nil
	}
	if len(bodyLines) == 0 {
		return header + "\n", 1, 1, nil
	}
	target := anchorLine
	if target <= 0 {
		target = newStart
	}
	remaining := budget - diffpack.EffectivePromptBytes(header+"\n")
	if remaining <= 0 {
		return header + "\n", 1, 1, nil
	}
	center := findExcerptCenter(bodyLines, target)
	lo, hi, used := selectExcerptWindow(bodyLines, center, remaining)
	if lo == center && hi == center && used > remaining {
		return header + "\n", 1, 1, nil
	}
	body = renderExcerpt(header, bodyLines, lo, hi)
	if lo <= hi {
		inlineStart, inlineEnd = excerptWindowSpan(bodyLines, lo, hi)
	}
	return body, inlineStart, inlineEnd, excerptOmittedRanges(bodyLines, lo, hi)
}

func parseExcerptBody(raw string) (header string, newStart int, bodyLines []excerptBodyLine, ok bool) {
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if len(lines) == 0 {
		return "", 0, nil, false
	}
	header = lines[0]
	match := hunkHeaderRE.FindStringSubmatch(header)
	if match == nil {
		return "", 0, nil, false
	}
	oldStart, _ := parseHunkSpan(match[1], match[2])
	newStart, _ = parseHunkSpan(match[3], match[4])
	oldCur, newCur := oldStart, newStart
	bodyLines = make([]excerptBodyLine, 0, len(lines)-1)
	for _, line := range lines[1:] {
		entry := excerptBodyLine{raw: line, oldLine: oldCur, newLine: newCur}
		switch {
		case strings.HasPrefix(line, "+"):
			entry.changed = true
			newCur++
		case strings.HasPrefix(line, "-"):
			entry.changed = true
			oldCur++
		case strings.HasPrefix(line, " "):
			oldCur++
			newCur++
		}
		bodyLines = append(bodyLines, entry)
	}
	return header, newStart, bodyLines, true
}

func findExcerptCenter(bodyLines []excerptBodyLine, target int) int {
	center := 0
	bestDist := 1 << 30
	for i := range bodyLines {
		lineNo := bodyLines[i].newLine
		if lineNo <= 0 {
			lineNo = bodyLines[i].oldLine
		}
		dist := absInt(lineNo - target)
		if bodyLines[i].changed {
			dist--
		}
		if dist < bestDist {
			bestDist = dist
			center = i
		}
	}
	return center
}

func selectExcerptWindow(bodyLines []excerptBodyLine, center, remaining int) (lo, hi, used int) {
	lo, hi = center, center
	used = excerptLineCost(&bodyLines[center])
	for {
		expanded := false
		if lo > 0 {
			cost := excerptLineCost(&bodyLines[lo-1])
			if used+cost+markerEstimate(lo-1, hi+1, len(bodyLines)) <= remaining {
				lo--
				used += cost
				expanded = true
			}
		}
		if hi+1 < len(bodyLines) {
			cost := excerptLineCost(&bodyLines[hi+1])
			if used+cost+markerEstimate(lo, hi+2, len(bodyLines)) <= remaining {
				hi++
				used += cost
				expanded = true
			}
		}
		if !expanded {
			return lo, hi, used
		}
	}
}

func excerptLineCost(line *excerptBodyLine) int {
	return diffpack.EffectivePromptBytes(line.raw + "\n")
}

func renderExcerpt(header string, bodyLines []excerptBodyLine, lo, hi int) string {
	var out strings.Builder
	out.WriteString(header)
	out.WriteByte('\n')
	if lo > 0 {
		_, _ = fmt.Fprintf(&out, "[... %d earlier diff lines omitted ...]\n", lo)
	}
	for i := lo; i <= hi && i >= 0 && i < len(bodyLines); i++ {
		out.WriteString(bodyLines[i].raw)
		out.WriteByte('\n')
	}
	if hi >= 0 && hi+1 < len(bodyLines) {
		_, _ = fmt.Fprintf(&out, "[... %d later diff lines omitted ...]\n", len(bodyLines)-hi-1)
	}
	return out.String()
}

func excerptWindowSpan(bodyLines []excerptBodyLine, lo, hi int) (inlineStart, inlineEnd int) {
	inlineStart = max(1, excerptLineNumber(&bodyLines[lo]))
	inlineEnd = max(inlineStart, excerptLineNumber(&bodyLines[hi]))
	return inlineStart, inlineEnd
}

func excerptLineNumber(line *excerptBodyLine) int {
	if line.newLine > 0 {
		return line.newLine
	}
	return line.oldLine
}

func excerptOmittedRanges(bodyLines []excerptBodyLine, lo, hi int) []candidateLineRange {
	omitted := make([]candidateLineRange, 0, 2)
	if lo > 0 {
		start := max(1, excerptLineNumber(&bodyLines[0]))
		end := max(start, excerptLineNumber(&bodyLines[lo-1]))
		omitted = append(omitted, candidateLineRange{start: start, end: end})
	}
	if hi >= 0 && hi+1 < len(bodyLines) {
		start := max(1, excerptLineNumber(&bodyLines[hi+1]))
		end := max(start, excerptLineNumber(&bodyLines[len(bodyLines)-1]))
		omitted = append(omitted, candidateLineRange{start: start, end: end})
	}
	return omitted
}

func markerEstimate(lo, hi, total int) int {
	if lo <= 0 && hi >= total {
		return 0
	}
	return diffpack.EffectivePromptBytes("[... 9999 diff lines omitted ...]\n")
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
