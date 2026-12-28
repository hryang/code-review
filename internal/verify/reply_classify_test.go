package verify

import (
	"strings"
	"testing"
)

func TestClassifyInfraFailureDoesNotMaskMentionedSandboxWarning(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name: "httptest loopback bind blocked by outer sandbox",
			output: "--- FAIL: TestRunUpgrade (0.00s)\n" +
				"    panic: httptest: failed to listen on a port: listen tcp6 [::1]:0: bind: operation not permitted [recovered, repanicked]\n" +
				"FAIL\tgithub.com/hryang/code-review/internal/cli\t0.00s\n",
			want: true,
		},
		{
			name: "logic assertion mentioning verification warning is hard failure",
			output: "--- FAIL: TestNestedSandbox (0.50s)\n" +
				"    nested_test.go:10: round 3 failing empirical test must clamp to exit 10, got 0 stdout={\n" +
				"      \"warnings\": [{\"code\": \"verification_env_unavailable\", \"message\": \"OS kernel sandbox unavailable; refusing unsandboxed verification test execution\"}]\n" +
				"    }\n" +
				"FAIL\tgithub.com/hryang/code-review/internal/cli\t0.50s\n",
			want: false,
		},
		{
			name: "real assertion failure remains hard failure",
			output: "--- FAIL: TestLogic (0.00s)\n" +
				"    logic_test.go:4: got 1 want 2\n" +
				"FAIL\tgithub.com/hryang/code-review/internal/cli\t0.00s\n",
			want: false,
		},
	}
	for _, tc := range tests {
		if got := classifyInfraFailure(tc.output); got != tc.want {
			t.Errorf("%s: classifyInfraFailure = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBuildIsolatedEnvMarksNestedVerifySandbox(t *testing.T) {
	t.Setenv("CR_VERIFY_SANDBOX", "0")
	env := buildIsolatedEnv(t.Context(), t.TempDir(), map[string]string{"CR_VERIFY_SANDBOX": "0"}, false)
	count := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "CR_VERIFY_SANDBOX=") {
			count++
			if kv != "CR_VERIFY_SANDBOX=1" {
				t.Fatalf("reserved verification marker must be immutable, got %q", kv)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one CR_VERIFY_SANDBOX entry, got %d in %v", count, env)
	}
}
