package replay

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hryang/code-review/internal/statefs"
)

type candidateAnchorJSON struct {
	File      string `json:"file"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// DecodeCandidateClusters decodes candidate-clusters.json from either the
// snapshot_version 2 top-level shared_r0 format or the legacy v1 per-cluster
// embedded code_snippet_r0 format into one normalized offline view.
func DecodeCandidateClusters(data []byte) (CandidateClustersSnapshot, error) {
	var snapshot CandidateClustersSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return CandidateClustersSnapshot{}, fmt.Errorf("parse candidate clusters snapshot: %w", err)
	}
	if snapshot.SnapshotVersion <= 0 {
		snapshot.SnapshotVersion = CandidateClustersSnapshotV1
		for i := range snapshot.Clusters {
			if len(snapshot.Clusters[i].R0Refs) > 0 {
				snapshot.SnapshotVersion = CandidateClustersSnapshotV2
				break
			}
		}
		if len(snapshot.SharedR0) > 0 {
			snapshot.SnapshotVersion = CandidateClustersSnapshotV2
		}
	}
	if snapshot.SharedR0 == nil {
		snapshot.SharedR0 = []SharedR0Slice{}
	}
	if len(snapshot.Clusters) == 0 {
		snapshot.Clusters = []CandidateClusterSnapshotView{}
	}
	if snapshot.SnapshotVersion >= CandidateClustersSnapshotV2 {
		if err := resolveSharedR0Refs(&snapshot); err != nil {
			return CandidateClustersSnapshot{}, err
		}
		return snapshot, nil
	}
	synthesizeSharedR0FromEmbedded(&snapshot)
	return snapshot, nil
}

// LoadCandidateClusters loads and decodes candidate-clusters.json for one round.
func LoadCandidateClusters(root *statefs.RepoRoot, sessionID string, round int) (CandidateClustersSnapshot, error) {
	rb, err := LoadRound(root, sessionID, round)
	if err != nil {
		return CandidateClustersSnapshot{}, err
	}
	if len(rb.CandidateClusters) == 0 {
		return CandidateClustersSnapshot{}, fmt.Errorf("candidate clusters snapshot missing for round %d", round)
	}
	return rb.DecodeCandidateClusters()
}

// DecodeCandidateClusters decodes this round's candidate-clusters.json using
// either the v2 shared_r0 or legacy v1 embedded format.
func (rb *RoundBundle) DecodeCandidateClusters() (CandidateClustersSnapshot, error) {
	if len(rb.CandidateClusters) == 0 {
		return CandidateClustersSnapshot{}, fmt.Errorf("candidate clusters snapshot missing for round %d", rb.Round)
	}
	snapshot, err := DecodeCandidateClusters(rb.CandidateClusters)
	if err != nil {
		return CandidateClustersSnapshot{}, err
	}
	if snapshot.Round <= 0 {
		snapshot.Round = rb.Round
	}
	return snapshot, nil
}

func resolveSharedR0Refs(snapshot *CandidateClustersSnapshot) error {
	byID := make(map[string]SharedR0Slice, len(snapshot.SharedR0))
	for i := range snapshot.SharedR0 {
		entry := &snapshot.SharedR0[i]
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			return fmt.Errorf("shared_r0 entry at index %d is missing id", i)
		}
		if _, exists := byID[id]; exists {
			return fmt.Errorf("duplicate shared_r0 id %q", id)
		}
		byID[id] = *entry
	}
	for i := range snapshot.Clusters {
		cluster := &snapshot.Clusters[i]
		if len(cluster.R0Refs) == 0 {
			continue
		}
		var bodies []string
		for _, ref := range cluster.R0Refs {
			id, _, _ := strings.Cut(strings.TrimSpace(ref), "@")
			if id == "" {
				continue
			}
			entry, ok := byID[id]
			if !ok {
				return fmt.Errorf("cluster %q references missing shared_r0 id %q", cluster.ClusterID, id)
			}
			if strings.TrimSpace(entry.Body) != "" {
				bodies = append(bodies, entry.Body)
			}
		}
		if strings.TrimSpace(cluster.CodeSnippetR0) == "" && len(bodies) > 0 {
			cluster.CodeSnippetR0 = strings.Join(bodies, "\n")
		}
	}
	return nil
}

func synthesizeSharedR0FromEmbedded(snapshot *CandidateClustersSnapshot) {
	byBody := make(map[string]int)
	for i := range snapshot.Clusters {
		cluster := &snapshot.Clusters[i]
		body := cluster.CodeSnippetR0
		if strings.TrimSpace(body) == "" || len(cluster.R0Refs) > 0 {
			continue
		}
		if idx, ok := byBody[body]; ok {
			cluster.R0Refs = []string{sharedR0OfflineRef(&snapshot.SharedR0[idx])}
			continue
		}
		filePath, start, end := clusterAnchorForOfflineSharedR0(cluster)
		entry := SharedR0Slice{
			ID:        fmt.Sprintf("r0_%d", len(snapshot.SharedR0)+1),
			Path:      filePath,
			StartLine: start,
			EndLine:   end,
			Lines:     formatOfflineLineRange(start, end),
			Body:      body,
		}
		snapshot.SharedR0 = append(snapshot.SharedR0, entry)
		byBody[body] = len(snapshot.SharedR0) - 1
		cluster.R0Refs = []string{sharedR0OfflineRef(&entry)}
	}
}

func clusterAnchorForOfflineSharedR0(cluster *CandidateClusterSnapshotView) (filePath string, start, end int) {
	for i := range cluster.Candidates {
		var anchor candidateAnchorJSON
		if err := json.Unmarshal(cluster.Candidates[i], &anchor); err != nil {
			continue
		}
		if strings.TrimSpace(anchor.File) == "" {
			continue
		}
		start = max(1, anchor.StartLine)
		end = max(anchor.EndLine, start)
		return anchor.File, start, end
	}
	return "", 1, 1
}

func sharedR0OfflineRef(entry *SharedR0Slice) string {
	start := max(entry.StartLine, 1)
	end := max(entry.EndLine, start)
	lines := entry.Lines
	if strings.TrimSpace(lines) == "" {
		lines = formatOfflineLineRange(start, end)
	}
	if strings.TrimSpace(entry.Path) == "" {
		return fmt.Sprintf("%s@%s", entry.ID, lines)
	}
	return fmt.Sprintf("%s@%s:%s", entry.ID, entry.Path, lines)
}

func formatOfflineLineRange(start, end int) string {
	if start <= 0 {
		start = 1
	}
	if end < start {
		end = start
	}
	return fmt.Sprintf("%d-%d", start, end)
}
