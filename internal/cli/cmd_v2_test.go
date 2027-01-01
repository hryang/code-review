package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestCmdV2StartTierPlusToReplyApprovedZeroRepoMutation(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / b\n}\n"))
	f.CommitAll("init")
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / (b - 1)\n}\n"))
	before := f.SnapshotRealGitState()

	sr := testutil.NewScriptedRunner()
	sr.OnRole("hunter", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":0,"confidence":0.95,"file":"pkg/calc/calc.go","start_line":4,"end_line":4,"title":"Division by zero when b==1","summary":"b-1 equals 0 when b==1 Fix: guard b==0 before dividing","failure_scenario":"b==1 makes b-1 zero and panics on divide","evidence":"pkg/calc/calc.go:4","rule_or_spec_ref":"","verification_level":"none"}]}`)},
	})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/calc/calc.go","start_line":4,"end_line":4,"title":"Division by zero when b==1","summary":"b-1 equals 0 when b==1 Fix: guard b==0 before dividing","failure_scenario":"b==1 makes b-1 zero and panics on divide","verdict":"confirmed","impact":"crash","source_cluster_ids":["C-001"],"evidence":"pkg/calc/calc.go:4","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)},
	})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"guarded zero divisor"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`)},
	})
	sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`)},
	})

	var startOut, startErr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--tier", "plus", "--no-exec-verify", "--json"}, nil, &startOut, &startErr, Dependencies{
		WorkDir:     f.RepoDir,
		HomeDir:     f.HomeDir,
		CRHome:      f.CRHome,
		Runner:      sr,
		NoTelemetry: true,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d, want %d (stderr=%s)", code, protocol.ExitChangesRequested, startErr.String())
	}

	var env1 protocol.SessionEnvelope
	if err := json.Unmarshal(startOut.Bytes(), &env1); err != nil {
		t.Fatalf("unmarshal start env: %v\nraw=%s", err, startOut.String())
	}
	if len(env1.Findings) != 1 || env1.Findings[0].ID != "F-001" {
		t.Fatalf("unexpected findings: %+v", env1.Findings)
	}
	f.AssertWorkspaceUntouched(before)

	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\tif b == 0 {\n\t\treturn 0\n\t}\n\treturn a / b\n}\n"))
	afterFix := f.SnapshotRealGitState()

	replyPayload := `{"responses":[{"finding_id":"F-001","action":"fix","summary":"Guarded zero divisor","evidence_refs":["pkg/calc/calc.go:4"]}]}`
	var replyOut, replyErr bytes.Buffer
	code = Execute(t.Context(), []string{"reply", env1.SessionID, "--input", "-", "--json"}, strings.NewReader(replyPayload), &replyOut, &replyErr, Dependencies{
		WorkDir:     f.RepoDir,
		HomeDir:     f.HomeDir,
		CRHome:      f.CRHome,
		Runner:      sr,
		NoTelemetry: true,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d, want %d (stderr=%s)", code, protocol.ExitApproved, replyErr.String())
	}

	var env2 protocol.SessionEnvelope
	if err := json.Unmarshal(replyOut.Bytes(), &env2); err != nil {
		t.Fatalf("unmarshal reply env: %v\nraw=%s", err, replyOut.String())
	}
	if env2.SessionStatus != protocol.SessionStatusApproved {
		t.Fatalf("reply status=%s, want APPROVED", env2.SessionStatus)
	}
	f.AssertWorkspaceUntouched(afterFix)
}
