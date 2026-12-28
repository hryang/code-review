package session

import (
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
)

func TestDeltaFindingInScopeSpecModeDownstreamBreakage(t *testing.T) {
	deltaDiff := snapshot.DiffResult{Files: []snapshot.ChangedFile{{
		Path:          "foo.go",
		ChangedRanges: []snapshot.LineRange{{Start: 10, End: 12}},
	}}}
	specDelta := &specDeltaInfo{
		specPaths:    []string{"docs/spec.md"},
		changedPaths: []string{"docs/spec.md"},
		triggered:    true,
		expandedRanges: map[string][]snapshot.LineRange{
			"docs/spec.md": {{Start: 20, End: 30}},
		},
	}
	cases := []struct {
		name      string
		finding   protocol.LeadDeltaFinding
		specDelta *specDeltaInfo
		want      bool
	}{
		{
			name: "non-spec downstream caller admitted in triggered spec round",
			finding: protocol.LeadDeltaFinding{
				Lenses:               []string{"correctness"},
				File:                 "caller.go",
				StartLine:            50,
				EndLine:              52,
				Evidence:             "caller.go:50 uses changed signature",
				IsDownstreamBreakage: true,
			},
			specDelta: specDelta,
			want:      true,
		},
		{
			name: "spec downstream finding citing changed clause admitted",
			finding: protocol.LeadDeltaFinding{
				Lenses:               []string{"spec"},
				File:                 "caller.go",
				StartLine:            50,
				EndLine:              52,
				Evidence:             "docs/spec.md:22 and caller.go:50",
				RuleOrSpecRef:        "docs/spec.md:22",
				IsDownstreamBreakage: true,
			},
			specDelta: specDelta,
			want:      true,
		},
		{
			name: "spec downstream finding citing unchanged old clause blocked",
			finding: protocol.LeadDeltaFinding{
				Lenses:               []string{"spec"},
				File:                 "caller.go",
				StartLine:            50,
				EndLine:              52,
				Evidence:             "docs/spec.md:5 and caller.go:50",
				RuleOrSpecRef:        "docs/spec.md:5",
				IsDownstreamBreakage: true,
			},
			specDelta: specDelta,
			want:      false,
		},
		{
			name: "non-spec downstream finding citing unchanged old clause blocked",
			finding: protocol.LeadDeltaFinding{
				Lenses:               []string{"correctness"},
				File:                 "caller.go",
				StartLine:            50,
				EndLine:              52,
				Evidence:             "docs/spec.md:5 and caller.go:50",
				RuleOrSpecRef:        "docs/spec.md:5",
				IsDownstreamBreakage: true,
			},
			specDelta: specDelta,
			want:      false,
		},
		{
			name: "spec mode finding outside delta without downstream flag blocked",
			finding: protocol.LeadDeltaFinding{
				Lenses:    []string{"spec"},
				File:      "caller.go",
				StartLine: 50,
				EndLine:   52,
				Evidence:  "caller.go:50",
			},
			specDelta: specDelta,
			want:      false,
		},
		{
			name: "non-spec downstream caller admitted outside spec mode",
			finding: protocol.LeadDeltaFinding{
				Lenses:               []string{"correctness"},
				File:                 "caller.go",
				StartLine:            50,
				EndLine:              52,
				Evidence:             "caller.go:50",
				IsDownstreamBreakage: true,
			},
			specDelta: &specDeltaInfo{},
			want:      true,
		},
		{
			name: "in-delta line admitted regardless of spec clause",
			finding: protocol.LeadDeltaFinding{
				Lenses:        []string{"spec"},
				File:          "foo.go",
				StartLine:     10,
				EndLine:       10,
				Evidence:      "docs/spec.md:5 and foo.go:10",
				RuleOrSpecRef: "docs/spec.md:5",
			},
			specDelta: specDelta,
			want:      true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deltaFindingInScope(&tc.finding, deltaDiff, tc.specDelta); got != tc.want {
				t.Fatalf("deltaFindingInScope() = %v, want %v", got, tc.want)
			}
		})
	}
}
