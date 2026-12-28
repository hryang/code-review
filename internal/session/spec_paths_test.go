package session

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestResolvedSpecPathsBackwardCompatibleLoadAndEnvelope(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := f.OpenRepoRoot()

	now := time.Now().UTC()
	legacyID := "sess_20261225_01"
	legacyJSON := `{
  "schema_version": 1,
  "session_id": "sess_20261225_01",
  "session_status": "ACTIVE",
  "exit_code": 10,
  "round": 1,
  "resolved_spec_path": "docs/specs/main.md",
  "created_at": "2026-12-25T10:00:00Z",
  "updated_at": "2026-12-25T10:00:00Z"
}`
	rel := filepath.ToSlash(filepath.Join(Rel(rr, legacyID), stateFileName))
	if err := rr.WriteFileAtomic(rel, []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy session: %v", err)
	}
	loaded, err := Load(rr, legacyID)
	if err != nil {
		t.Fatalf("Load legacy session: %v", err)
	}
	if !slices.Equal(loaded.ResolvedSpecPaths, []string{"docs/specs/main.md"}) {
		t.Fatalf("legacy fallback ResolvedSpecPaths = %v", loaded.ResolvedSpecPaths)
	}
	env := ToEnvelope(loaded)
	if !slices.Equal(env.ResolvedSpecPaths, []string{"docs/specs/main.md"}) {
		t.Fatalf("envelope ResolvedSpecPaths = %v", env.ResolvedSpecPaths)
	}

	multi := &State{
		SchemaVersion:     protocol.SchemaVersion,
		SessionID:         "sess_20261225_02",
		SessionStatus:     protocol.SessionStatusActive,
		ExitCode:          protocol.ExitChangesRequested,
		Round:             1,
		ResolvedSpecPath:  "docs/specs/a.md",
		ResolvedSpecPaths: []string{"docs/specs/a.md", "docs/specs/b.md"},
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if saveErr := Save(rr, multi); saveErr != nil {
		t.Fatalf("Save multi-spec session: %v", saveErr)
	}
	raw, err := rr.ReadFile(filepath.ToSlash(filepath.Join(Rel(rr, multi.SessionID), stateFileName)))
	if err != nil {
		t.Fatalf("read multi-spec session: %v", err)
	}
	if !strings.Contains(string(raw), `"resolved_spec_paths"`) || !strings.Contains(string(raw), "docs/specs/b.md") {
		t.Fatalf("resolved_spec_paths not persisted: %s", raw)
	}
	reloaded, err := Load(rr, multi.SessionID)
	if err != nil {
		t.Fatalf("Load multi-spec session: %v", err)
	}
	if !slices.Equal(reloaded.ResolvedSpecPaths, []string{"docs/specs/a.md", "docs/specs/b.md"}) {
		t.Fatalf("reloaded ResolvedSpecPaths = %v", reloaded.ResolvedSpecPaths)
	}
}
