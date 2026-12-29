package discovery

import (
	"context"
	"path/filepath"
	"testing"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

type fakeLister struct {
	bootID string
	procs  []ProcessInfo
}

func (f fakeLister) CurrentBootID() (string, error)              { return f.bootID, nil }
func (f fakeLister) ListAgentCandidates() ([]ProcessInfo, error) { return f.procs, nil }

func TestReadOnlyDiscoveryClassifiesManagedPartialUnmanagedAndUnknown(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "disc.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	managedTicks := int64(111222)
	_ = st.CreateSession(ctx, store.SessionRecord{
		SessionID:    "sess_managed_claude",
		Provider:     "claude-code",
		State:        schema.SessionRunning,
		WorktreePath: "/tmp/poc/wt-managed",
	})
	_ = st.UpdateProcessIdentity(ctx, "sess_managed_claude", 1001, 1001, &managedTicks, "boot-1")

	_ = st.CreateSession(ctx, store.SessionRecord{
		SessionID:    "sess_partial_codex",
		Provider:     "codex",
		State:        schema.SessionRunning,
		WorktreePath: "/tmp/poc/wt-partial",
	})

	lister := fakeLister{
		bootID: "boot-1",
		procs: []ProcessInfo{
			{PID: 1001, Comm: "claude", StartTicks: 111222, CWD: "/tmp/poc/wt-managed"},
			{PID: 1002, Comm: "codex", StartTicks: 333444, CWD: "/tmp/poc/wt-partial"},
			{PID: 1003, Comm: "claude", StartTicks: 555666, CWD: "/tmp/poc/wt-external"},
			{PID: 1004, Comm: "codex", StartTicks: 777888, CWD: ""},
			{PID: 1005, Comm: "claude", StartTicks: 999000, CWD: "/home/outside-scope"},
		},
	}

	found, err := DiscoverExternal(ctx, st, lister, "/tmp/poc")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(found) != 4 {
		t.Fatalf("expected 4 in-scope results (excluding /home/outside-scope), got %d: %+v", len(found), found)
	}

	byPID := map[int]DiscoveredSession{}
	for _, f := range found {
		byPID[f.PID] = f
	}
	if byPID[1001].ManagementState != schema.ManagementManaged || byPID[1001].MatchedSession != "sess_managed_claude" {
		t.Fatalf("expected PID 1001 managed, got %+v", byPID[1001])
	}
	if byPID[1002].ManagementState != schema.ManagementPartiallyManaged || byPID[1002].MatchedSession != "sess_partial_codex" {
		t.Fatalf("expected PID 1002 partially_managed, got %+v", byPID[1002])
	}
	if byPID[1003].ManagementState != schema.ManagementUnmanaged || byPID[1003].Provenance != schema.ProvenanceInferred {
		t.Fatalf("expected PID 1003 unmanaged/inferred, got %+v", byPID[1003])
	}
	if byPID[1004].ManagementState != schema.ManagementUnknown {
		t.Fatalf("expected PID 1004 unknown (unreadable cwd), got %+v", byPID[1004])
	}
}
