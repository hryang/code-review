package reviewer

import (
	"encoding/json"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

const (
	stageDiagnosticsSchemaVersion  = 1
	stageDiagnosticsMaxBytes       = 16 * kib
	stageDiagnosticsMaxStringRunes = 120
)

func buildStageDiagnostics(
	gate *gateResult,
	falsifier *falsifierStageResult,
	preTrimFindings []protocol.LeadNewFinding,
	postTrimFindings []protocol.LeadNewFinding,
	trimmedFindings []protocol.LeadNewFinding,
) *protocol.StageDiagnostics {
	d := &protocol.StageDiagnostics{
		SchemaVersion:              stageDiagnosticsSchemaVersion,
		Stage1Candidates:           gate.RawCount,
		Stage2ADroppedCount:        sumStage2ADropped(gate.Dropped),
		Stage2ASurvivingCandidates: gate.ValidCount,
		Stage2AClusters:            len(gate.Clusters),
		Stage2ADropped:             append([]protocol.Stage2ADroppedEntry{}, gate.Dropped...),
		Stage2BDropped:             []protocol.Stage2BDroppedEntry{},
		Stage2BMerged:              []protocol.Stage2BMergedEntry{},
		Stage2BSuppressed:          []protocol.Stage2BSuppressedEntry{},
		AdvisoryTrimmed:            []protocol.AdvisoryTrimmedEntry{},
	}
	if falsifier != nil {
		d.Stage2SyntheticClusters = falsifier.SyntheticClusters
		d.Stage2SyntheticCandidates = falsifier.SyntheticCandidates
		collectStage2BDiagnostics(d, falsifier.Batches)
	}
	for i := range trimmedFindings {
		f := &trimmedFindings[i]
		d.AdvisoryTrimmed = append(d.AdvisoryTrimmed, protocol.AdvisoryTrimmedEntry{
			File:   f.File,
			Line:   max(max(0, f.StartLine), 0),
			Title:  f.Title,
			Reason: "advisory_session_cap",
		})
	}
	d.AdvisoryTrimmedFindings = len(trimmedFindings)
	d.FinalKeptFindingsEmitted = len(preTrimFindings)
	d.FinalFindings = len(postTrimFindings)
	return FinalizeStageDiagnostics(d)
}

func sumStage2ADropped(entries []protocol.Stage2ADroppedEntry) int {
	total := 0
	for i := range entries {
		count := entries[i].CandidateCount
		if count <= 0 {
			count = 1
		}
		total += count
	}
	return total
}

//nolint:gocognit,gocyclo // explicit per-terminal-category diagnostics aggregation
func collectStage2BDiagnostics(d *protocol.StageDiagnostics, batches []falsifierBatchResult) {
	for bi := range batches {
		batch := &batches[bi]
		clusterMap := make(map[string]*candidateCluster, len(batch.Clusters))
		for i := range batch.Clusters {
			clusterMap[batch.Clusters[i].ID] = &batch.Clusters[i]
		}
		keptAnchors := make(map[string]bool)
		for i := range batch.Output.NewFindings {
			ids := batch.Output.NewFindings[i].SourceClusterIDs
			if len(ids) > 0 {
				keptAnchors[strings.TrimSpace(ids[0])] = true
			}
		}
		refuted := make(map[string]protocol.LeadRefutation, len(batch.Output.Refutations))
		for i := range batch.Output.Refutations {
			refuted[strings.TrimSpace(batch.Output.Refutations[i].ClusterID)] = batch.Output.Refutations[i]
		}
		mergedSources := make(map[string]bool)
		for i := range batch.Output.Merges {
			m := &batch.Output.Merges[i]
			sources := make([]string, 0, len(m.SourceClusterIDs))
			candidateCount := 0
			for _, raw := range m.SourceClusterIDs {
				src := strings.TrimSpace(raw)
				if src == "" {
					continue
				}
				sources = append(sources, src)
				mergedSources[src] = true
				if cl := clusterMap[src]; cl != nil {
					candidateCount += len(cl.Findings)
				}
			}
			d.Stage2BMerged = append(d.Stage2BMerged, protocol.Stage2BMergedEntry{
				SourceClusterIDs: sources,
				TargetClusterID:  strings.TrimSpace(m.TargetClusterID),
				TargetTitle:      m.TargetTitle,
				CandidateCount:   candidateCount,
				Reason:           "mechanism_trigger_fix_same",
			})
			d.Stage2BMergedClusters += len(sources)
			d.Stage2BMergedCandidates += candidateCount
		}
		suppressed := make(map[string]protocol.SuppressedFinding)
		for i := range batch.Output.SuppressedByPrecedent {
			sup := batch.Output.SuppressedByPrecedent[i]
			cid := strings.TrimSpace(sup.ClusterID)
			if cid != "" {
				suppressed[cid] = sup
			}
		}
		for i := range batch.Clusters {
			cl := &batch.Clusters[i]
			cid := cl.ID
			candidates := len(cl.Findings)
			switch {
			case func() bool { _, ok := refuted[cid]; return ok }():
				ref := refuted[cid]
				reason := "refuted_no_mechanism"
				guardRef := ""
				if ref.Basis != protocol.RefutationBasisNoMechanism {
					reason = "refuted_with_guard"
					guardRef = ref.GuardRef
				}
				d.Stage2BDropped = append(d.Stage2BDropped, protocol.Stage2BDroppedEntry{
					ClusterID: cid, File: cl.File, Line: cl.StartLine, CandidateCount: candidates, Reason: reason, GuardRef: guardRef,
				})
				d.Stage2BRefutedClusters++
				d.Stage2BRefutedCandidates += candidates
			case mergedSources[cid]:
				// accounted for in Stage2BMerged entries above.
			case func() bool { _, ok := suppressed[cid]; return ok }():
				sup := suppressed[cid]
				file := cl.File
				line := cl.StartLine
				if strings.TrimSpace(sup.File) != "" {
					file = sup.File
				}
				if sup.StartLine > 0 {
					line = sup.StartLine
				}
				d.Stage2BSuppressed = append(d.Stage2BSuppressed, protocol.Stage2BSuppressedEntry{
					ClusterID: cid, PrecedentID: sup.PrecedentID, File: file, Line: line, CandidateCount: candidates, Reason: sup.Reason,
				})
				d.Stage2BSuppressedClusters++
				d.Stage2BSuppressedCandidates += candidates
			case keptAnchors[cid]:
				d.Stage2BKeptClusters++
				d.Stage2BKeptCandidates += candidates
			default:
				// Should be impossible after coverage validation; keep counts closed by treating unknown as kept only if it produced findings.
				if keptAnchors[cid] {
					d.Stage2BKeptClusters++
					d.Stage2BKeptCandidates += candidates
				}
			}
		}
	}
}

// FinalizeStageDiagnostics bounds every string summary to 120 runes and the
// compact JSON serialization to 16 KiB, truncating detail arrays while keeping
// all counters intact and setting truncated=true when details are dropped.
//
//nolint:gocyclo // bounded array truncation loop handles five detail arrays explicitly
func FinalizeStageDiagnostics(d *protocol.StageDiagnostics) *protocol.StageDiagnostics {
	if d == nil {
		return nil
	}
	d.SchemaVersion = stageDiagnosticsSchemaVersion
	if d.Stage2ADropped == nil {
		d.Stage2ADropped = []protocol.Stage2ADroppedEntry{}
	}
	if d.Stage2BDropped == nil {
		d.Stage2BDropped = []protocol.Stage2BDroppedEntry{}
	}
	if d.Stage2BMerged == nil {
		d.Stage2BMerged = []protocol.Stage2BMergedEntry{}
	}
	if d.Stage2BSuppressed == nil {
		d.Stage2BSuppressed = []protocol.Stage2BSuppressedEntry{}
	}
	if d.AdvisoryTrimmed == nil {
		d.AdvisoryTrimmed = []protocol.AdvisoryTrimmedEntry{}
	}
	for i := range d.Stage2ADropped {
		e := &d.Stage2ADropped[i]
		e.File = truncateRunes(e.File, stageDiagnosticsMaxStringRunes)
		e.Reason = truncateRunes(e.Reason, stageDiagnosticsMaxStringRunes)
		e.PrecedentID = truncateRunes(e.PrecedentID, stageDiagnosticsMaxStringRunes)
	}
	for i := range d.Stage2BDropped {
		e := &d.Stage2BDropped[i]
		e.ClusterID = truncateRunes(e.ClusterID, stageDiagnosticsMaxStringRunes)
		e.File = truncateRunes(e.File, stageDiagnosticsMaxStringRunes)
		e.Reason = truncateRunes(e.Reason, stageDiagnosticsMaxStringRunes)
		e.GuardRef = truncateRunes(e.GuardRef, stageDiagnosticsMaxStringRunes)
	}
	for i := range d.Stage2BMerged {
		e := &d.Stage2BMerged[i]
		e.TargetClusterID = truncateRunes(e.TargetClusterID, stageDiagnosticsMaxStringRunes)
		e.TargetTitle = truncateRunes(e.TargetTitle, stageDiagnosticsMaxStringRunes)
		e.Reason = truncateRunes(e.Reason, stageDiagnosticsMaxStringRunes)
		if e.SourceClusterIDs == nil {
			e.SourceClusterIDs = []string{}
		}
		for j := range e.SourceClusterIDs {
			e.SourceClusterIDs[j] = truncateRunes(e.SourceClusterIDs[j], stageDiagnosticsMaxStringRunes)
		}
	}
	for i := range d.Stage2BSuppressed {
		e := &d.Stage2BSuppressed[i]
		e.ClusterID = truncateRunes(e.ClusterID, stageDiagnosticsMaxStringRunes)
		e.PrecedentID = truncateRunes(e.PrecedentID, stageDiagnosticsMaxStringRunes)
		e.File = truncateRunes(e.File, stageDiagnosticsMaxStringRunes)
		e.Reason = truncateRunes(e.Reason, stageDiagnosticsMaxStringRunes)
	}
	for i := range d.AdvisoryTrimmed {
		e := &d.AdvisoryTrimmed[i]
		e.File = truncateRunes(e.File, stageDiagnosticsMaxStringRunes)
		e.Title = truncateRunes(e.Title, stageDiagnosticsMaxStringRunes)
		e.Reason = truncateRunes(e.Reason, stageDiagnosticsMaxStringRunes)
	}

	// Fit compact JSON under the 16 KiB cap by dropping trailing detail entries.
	limit := stageDiagnosticsMaxBytes - 1 // leave room for a trailing newline in artifacts
	for {
		raw, err := json.Marshal(d)
		if err != nil || len(raw) <= limit {
			return d
		}
		d.Truncated = true
		switch {
		case len(d.AdvisoryTrimmed) > 0:
			d.AdvisoryTrimmed = d.AdvisoryTrimmed[:len(d.AdvisoryTrimmed)-1]
		case len(d.Stage2BSuppressed) > 0:
			d.Stage2BSuppressed = d.Stage2BSuppressed[:len(d.Stage2BSuppressed)-1]
		case len(d.Stage2BMerged) > 0:
			d.Stage2BMerged = d.Stage2BMerged[:len(d.Stage2BMerged)-1]
		case len(d.Stage2BDropped) > 0:
			d.Stage2BDropped = d.Stage2BDropped[:len(d.Stage2BDropped)-1]
		case len(d.Stage2ADropped) > 0:
			d.Stage2ADropped = d.Stage2ADropped[:len(d.Stage2ADropped)-1]
		default:
			return d
		}
	}
}
