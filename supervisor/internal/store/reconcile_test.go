package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"agent-supervisor/internal/schema"
)

func TestMigrationsPreserveExistingToolRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v2.db")
	all := migrations
	migrations = all[:2]
	st, err := Open(ctx, path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO sessions (session_id, provider, management_state, state, task_outcome, worktree_path, runtime_driver_id, created_at_utc, updated_at_utc)
		VALUES ('s', 'codex', 'managed', 'running', 'pending', '/tmp', 'native-agent-sandbox', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO tool_executions (tool_id, session_id, provider_tool_call_id, tool_name, category, status, exit_code, channels_seen_json, started_at_utc)
		VALUES ('t', 's', 'c', 'Bash', 'shell', 'failed', 1, '[]', 'x')`); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	st, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tools, err := st.ListToolExecutions(ctx, "s")
	if err != nil || len(tools) != 1 || tools[0].Status != "failed" || tools[0].StatusProvenance != "observed" || *tools[0].ExitCode != 1 {
		t.Fatalf("v2 row not preserved: %+v err=%v", tools, err)
	}
}

// The interruption and the inference drawn from it must commit or roll back together.
func TestReconciliationIsAtomicWithInterruption(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "atomic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateSession(ctx, SessionRecord{SessionID: "s", Provider: "codex", State: schema.SessionRunning, WorktreePath: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	ev := func(typ schema.EventType, dedup string) schema.NormalizedEvent {
		return schema.NormalizedEvent{DedupKey: dedup, SupervisorSessionID: "s", Provider: "codex", ProviderTurnID: "t",
			Channel: schema.ChannelJSONRPC, Provenance: schema.ProvenanceObserved, EventType: typ}
	}
	// The tool is seen before any turn row exists; it must still be matched to the interrupted turn.
	start := ev(schema.EventToolStarted, "start")
	start.ProviderToolCallID = "c"
	start.Tool = &schema.ToolPayload{ToolName: "commandExecution", Category: "shell", Status: schema.ToolStatusRunning}
	if _, err := st.IngestEvent(ctx, start); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		tools, _ := st.ListToolExecutions(ctx, "s")
		return tools[0].Status
	}

	boom := errors.New("boom")
	st.beforeCommitHook = func(context.Context, *sql.Tx, schema.NormalizedEvent) error { return boom }
	if _, err := st.IngestEvent(ctx, ev(schema.EventTurnInterrupted, "int")); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if n, _ := st.CountRows(ctx, "events"); n != 1 || status() != "running" {
		t.Fatalf("partial commit: events=%d status=%s", n, status())
	}
	st.beforeCommitHook = nil
	if _, err := st.IngestEvent(ctx, ev(schema.EventTurnInterrupted, "int")); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountRows(ctx, "events"); n != 3 || status() != "unknown" {
		t.Fatalf("events=%d status=%s", n, status())
	}
}
