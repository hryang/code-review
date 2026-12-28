package replay

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/testutil"
)

func TestReplayCaptureLimitsRedactionCandidateSnapshotAndOfflineRead(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := f.OpenRepoRoot()
	sessionID := "sess_20261228_01"

	t.Run("session total cap stops writing and emits one diagnostic", func(t *testing.T) {
		var stderr bytes.Buffer
		capture := NewCaptureWithLimits(rr, sessionID, true, &stderr, time.Now, 4096, 260)
		reports := []LensReport{
			{SchemaVersion: protocol.SchemaVersion, Round: 1, LensID: "correctness", Source: "vendored", Report: "A"},
			{SchemaVersion: protocol.SchemaVersion, Round: 1, LensID: "architecture", Source: "vendored", Report: "B"},
			{SchemaVersion: protocol.SchemaVersion, Round: 1, LensID: "standards", Source: "vendored", Report: "C"},
		}
		capture.WriteLensReports(1, reports)
		if strings.Count(stderr.String(), "replay capture:") != 1 {
			t.Fatalf("expected one diagnostic line, got %q", stderr.String())
		}
		dir := filepath.Join(f.Layout().WorktreeStateDir, "sessions", sessionID, DirName, "round-1")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read round dir: %v", err)
		}
		written := 0
		var total int64
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				t.Fatalf("info %s: %v", entry.Name(), infoErr)
			}
			total += info.Size()
			written++
		}
		if written == 0 || total > 260 {
			t.Fatalf("expected >=1 artifact within 260 bytes, got files=%d total=%d", written, total)
		}
		if written >= len(reports) {
			t.Fatalf("expected remaining reports to stop after cap, got %d files", written)
		}
	})

	t.Run("single file cap skips oversized artifact", func(t *testing.T) {
		sid := "sess_20261228_02"
		var stderr bytes.Buffer
		capture := NewCaptureWithLimits(rr, sid, true, &stderr, time.Now, 256, MaxSessionBytes)
		capture.WriteLensReports(1, []LensReport{
			{SchemaVersion: 1, Round: 1, LensID: "correctness", Report: strings.Repeat("x", 500)},
			{SchemaVersion: 1, Round: 1, LensID: "architecture", Report: "later small report"},
		})
		if strings.Count(stderr.String(), "replay capture:") != 1 {
			t.Fatalf("expected one diagnostic, got %q", stderr.String())
		}
		dir := filepath.Join(f.Layout().WorktreeStateDir, "sessions", sid, DirName, "round-1")
		if _, err := os.Stat(filepath.Join(dir, "lens-report-001.json")); !os.IsNotExist(err) {
			t.Fatalf("oversized artifact must not be created, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "lens-report-002.json")); err != nil {
			t.Fatalf("later small artifact must still be captured: %v", err)
		}
	})

	t.Run("oversized artifact does not halt later capture", func(t *testing.T) {
		sid := "sess_20261228_05"
		var stderr bytes.Buffer
		capture := NewCaptureWithLimits(rr, sid, true, &stderr, time.Now, 256, MaxSessionBytes)
		capture.WriteLensReports(1, []LensReport{
			{SchemaVersion: 1, Round: 1, LensID: "correctness", Report: strings.Repeat("x", 500)},
			{SchemaVersion: 1, Round: 1, LensID: "architecture", Report: strings.Repeat("y", 500)},
		})
		capture.WriteLeadInput(1, "", "small prompt after oversized artifact")
		capture.WriteLeadInput(2, "", "later round prompt")
		if strings.Count(stderr.String(), "replay capture:") != 1 {
			t.Fatalf("expected one diagnostic, got %q", stderr.String())
		}
		dir := filepath.Join(f.Layout().WorktreeStateDir, "sessions", sid, DirName)
		if _, err := os.Stat(filepath.Join(dir, "round-1", "lead-input.txt")); err != nil {
			t.Fatalf("same-round later artifact must be captured: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "round-2", "lead-input.txt")); err != nil {
			t.Fatalf("later-round artifact must be captured: %v", err)
		}
	})

	t.Run("disabled capture creates no directory", func(t *testing.T) {
		sid := "sess_20261228_03"
		capture := NewCapture(rr, sid, false, nil, time.Now)
		capture.WriteLensReports(1, []LensReport{{LensID: "correctness", Report: "x"}})
		capture.WriteLeadInput(1, "", "prompt")
		dir := filepath.Join(f.Layout().WorktreeStateDir, "sessions", sid, DirName)
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("disabled capture must not create replay dir, stat err=%v", err)
		}
	})

	t.Run("redacted roundtrip with candidate clusters and pure offline read", func(t *testing.T) {
		sid := "sess_20261228_04"
		var stderr bytes.Buffer
		capture := NewCapture(rr, sid, true, &stderr, time.Now)
		secret := "sk-REPLAYTESTFAKE1234567890" //nolint:gosec // G101: fake test credential
		capture.WriteLensReports(1, []LensReport{
			{SchemaVersion: protocol.SchemaVersion, Round: 1, LensID: "correctness", Source: "vendored", Report: "MARKER token=" + secret + "\npassword: supersecretvalue\n"},
		})
		capture.WriteCandidateClusters(1, []map[string]any{{"cluster_id": "c1", "secret": secret}})
		capture.WriteLeadInput(1, "", "prompt Authorization: Bearer "+secret)
		capture.WriteLeadOutput(1, "", []byte(`{"new_findings":[]}`))
		capture.WriteLeadInput(2, "final", "final prompt password="+secret)
		capture.WriteLeadOutput(2, "final", []byte(`{"finding_updates":[]}`))
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}

		// Read offline through a read-only *os.Root handle.
		layout := f.Layout()
		readOnly, err := statefs.OpenRepoRootReadOnly(layout)
		if err != nil {
			t.Fatalf("OpenRepoRootReadOnly: %v", err)
		}
		defer func() { _ = readOnly.Close() }()
		bundle, err := LoadBundle(readOnly, sid)
		if err != nil {
			t.Fatalf("LoadBundle: %v", err)
		}
		if len(bundle.Rounds) != 2 {
			t.Fatalf("rounds = %d, want 2", len(bundle.Rounds))
		}
		if len(bundle.Rounds[0].LensReports) != 1 {
			t.Fatalf("lens reports = %d, want 1", len(bundle.Rounds[0].LensReports))
		}
		raw, _ := json.Marshal(bundle)
		if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "supersecretvalue") || strings.Contains(string(raw), "jsonsecretvalue") {
			t.Fatalf("offline bundle leaked secret: %s", string(raw))
		}
		if !strings.Contains(string(raw), "MARKER") {
			t.Fatalf("offline bundle lost non-secret report content")
		}
		if len(bundle.Rounds[0].CandidateClusters) == 0 {
			t.Fatalf("candidate cluster snapshot missing")
		}
		if len(bundle.Rounds[0].LeadExchanges) != 1 || bundle.Rounds[0].LeadExchanges[0].Input == "" || bundle.Rounds[0].LeadExchanges[0].Output == "" {
			t.Fatalf("unexpected round1 lead exchanges: %+v", bundle.Rounds[0].LeadExchanges)
		}
		if len(bundle.Rounds[1].LeadExchanges) != 1 || bundle.Rounds[1].LeadExchanges[0].Label != "final" {
			t.Fatalf("unexpected round2 lead exchanges: %+v", bundle.Rounds[1].LeadExchanges)
		}
		reports, err := LoadLensReports(readOnly, sid, 1)
		if err != nil || len(reports) != 1 || reports[0].LensID != "correctness" {
			t.Fatalf("LoadLensReports = %+v, err=%v", reports, err)
		}
		round, err := LoadRound(readOnly, sid, 1)
		if err != nil || round.Round != 1 {
			t.Fatalf("LoadRound = %+v, err=%v", round, err)
		}
	})
}

func TestRedactSecretAssignments(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain token",
			in:   "token=abcdef123",
			want: "token=[REDACTED]",
		},
		{
			name: "access token with underscore",
			in:   "access_token: abcdef123",
			want: "access_token: [REDACTED]",
		},
		{
			name: "refresh token in JSON",
			in:   `"refresh_token": "abcdef123"`,
			want: `"refresh_token": "[REDACTED]"`,
		},
		{
			name: "client secret with underscore",
			in:   "client_secret=abcdef123",
			want: "client_secret=[REDACTED]",
		},
		{
			name: "camelCase access token",
			in:   "accessToken: abcdef123",
			want: "accessToken: [REDACTED]",
		},
		{
			name: "camelCase client secret",
			in:   "clientSecret=abcdef123",
			want: "clientSecret=[REDACTED]",
		},
		{
			name: "camelCase refresh token",
			in:   "refreshToken = abcdef123",
			want: "refreshToken = [REDACTED]",
		},
		{
			name: "camelCase API key",
			in:   "apiKey: abcdef123",
			want: "apiKey: [REDACTED]",
		},
		{
			name: "camelCase private key",
			in:   "privateKey: abcdef123",
			want: "privateKey: [REDACTED]",
		},
		{
			name: "dash prefixed API key",
			in:   "x-api-key: abcdef123",
			want: "x-api-key: [REDACTED]",
		},
		{
			name: "password assignment",
			in:   "password: supersecretvalue",
			want: "password: [REDACTED]",
		},
		{
			name: "short value preserved",
			in:   "token=abc",
			want: "token=abc",
		},
		{
			name: "token count preserved",
			in:   "token_count: 12345678",
			want: "token_count: 12345678",
		},
		{
			name: "plural tokens preserved",
			in:   "max_tokens: 12345678",
			want: "max_tokens: 12345678",
		},
		{
			name: "tokenizer preserved",
			in:   "tokenizer: abcdef123",
			want: "tokenizer: abcdef123",
		},
		{
			name: "secretary preserved",
			in:   "secretary: abcdef123",
			want: "secretary: abcdef123",
		},
		{
			name: "prose preserved",
			in:   "the token is required",
			want: "the token is required",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Redact(tc.in); got != tc.want {
				t.Fatalf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRedactAuthorizationHeaders(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "bearer",
			in:   "Authorization: Bearer abcdef123456",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "basic",
			in:   "Authorization: Basic dXNlcjpwYXNzd29yZA==",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "token",
			in:   "Authorization: Token abcdef123456",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "generic scheme",
			in:   "Authorization: CustomScheme abcdef123456",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "short scheme value",
			in:   "Authorization: Basic abc",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "equals separator and lowercase key",
			in:   "authorization=Token abcdef123456",
			want: "authorization=[REDACTED]",
		},
		{
			name: "quoted JSON header",
			in:   `"Authorization": "Basic dXNlcjpwYXNz"`,
			want: `"Authorization": "[REDACTED]"`,
		},
		{
			name: "bare authorization value",
			in:   "Authorization: abcdef123456",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "non-header prose preserved",
			in:   "Basic authentication is required",
			want: "Basic authentication is required",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Redact(tc.in); got != tc.want {
				t.Fatalf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
