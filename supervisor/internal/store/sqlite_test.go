package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-supervisor/internal/schema"
)

func TestMigrationsFreshAndReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open fresh db: %v", err)
	}
	v1, err := st.SchemaVersion(ctx)
	if err != nil || v1 != 6 {
		t.Fatalf("expected schema version 6, got %d (err=%v)", v1, err)
	}
	if err := st.CreateSession(ctx, SessionRecord{
		SessionID:    "sess_persist",
		Provider:     "codex",
		State:        schema.SessionCreated,
		WorktreePath: "/tmp/wt",
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	st2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()
	v2, err := st2.SchemaVersion(ctx)
	if err != nil || v2 != 6 {
		t.Fatalf("expected schema version 6 on reopen, got %d (err=%v)", v2, err)
	}
	got, err := st2.GetSession(ctx, "sess_persist")
	if err != nil || got.SessionID != "sess_persist" {
		t.Fatalf("expected persisted session on reopen, got %+v (err=%v)", got, err)
	}
}

func TestTransactionRollbackAtomicity(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "atomic.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	if err := st.CreateSession(ctx, SessionRecord{
		SessionID:    "sess_atomic",
		Provider:     "claude-code",
		State:        schema.SessionRunning,
		WorktreePath: "/tmp/wt",
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	injectedErr := errors.New("simulated commit failure")
	st.beforeCommitHook = func(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent) error {
		return injectedErr
	}

	_, err = st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            "atomic:tool:1",
		OccurredAtUTC:       time.Now().UTC(),
		SupervisorSessionID: "sess_atomic",
		Provider:            "claude-code",
		ProviderToolCallID:  "toolu_atomic_1",
		Channel:             schema.ChannelStreamJSON,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventToolRequested,
		Tool: &schema.ToolPayload{
			ToolName: "Bash",
			Category: "shell",
			Summary:  "python3 -m unittest",
			Status:   schema.ToolStatusRequested,
		},
		Payload: map[string]any{"tool_name": "Bash"},
	})
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected error, got %v", err)
	}

	evCount, _ := st.CountRows(ctx, "events")
	toolCount, _ := st.CountRows(ctx, "tool_executions")
	if evCount != 0 || toolCount != 0 {
		t.Fatalf("transaction failed to roll back atomically: events=%d tools=%d", evCount, toolCount)
	}
}

func TestOutOfOrderAndInvalidLifecycleTransitions(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "lifecycle.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	if err := st.CreateSession(ctx, SessionRecord{
		SessionID:    "sess_ooo",
		Provider:     "claude-code",
		State:        schema.SessionRunning,
		WorktreePath: "/tmp/wt",
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Complete the session.
	res, err := st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            "ooo:sess:complete",
		SupervisorSessionID: "sess_ooo",
		Provider:            "claude-code",
		Channel:             schema.ChannelStreamJSON,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventSessionEnded,
		Payload:             map[string]any{"to_state": string(schema.SessionCompleted), "task_outcome": string(schema.TaskOutcomeCompleted)},
	})
	if err != nil || res.StateTransitionErr != nil {
		t.Fatalf("complete session failed: res=%+v err=%v", res, err)
	}

	// Send a late out-of-order transition back to "running" -> MUST NOT regress terminal state!
	res2, err := st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            "ooo:sess:late_running",
		SupervisorSessionID: "sess_ooo",
		Provider:            "claude-code",
		Channel:             schema.ChannelStreamJSON,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventSessionStateChanged,
		Payload:             map[string]any{"to_state": string(schema.SessionRunning)},
	})
	if err != nil {
		t.Fatalf("unexpected fatal error on out-of-order event: %v", err)
	}
	if res2.StateTransitionErr == nil {
		t.Fatalf("expected StateTransitionErr for completed -> running regression")
	}
	got, _ := st.GetSession(ctx, "sess_ooo")
	if got.State != schema.SessionCompleted {
		t.Fatalf("session state silently regressed to %q", got.State)
	}

	// Tool out-of-order: completion arrives BEFORE PreToolUse hook -> status must stay 'failed', channels must merge!
	exitOne := 1
	_, err = st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            "ooo:tool:done",
		SupervisorSessionID: "sess_ooo",
		Provider:            "claude-code",
		ProviderToolCallID:  "toolu_race_1",
		Channel:             schema.ChannelStreamJSON,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventToolCompleted,
		Tool:                &schema.ToolPayload{ToolName: "Bash", Category: "shell", Summary: "unittest", Status: schema.ToolStatusFailed, ExitCode: &exitOne},
		Payload:             map[string]any{"status": "failed"},
	})
	if err != nil {
		t.Fatalf("ingest tool completed: %v", err)
	}
	_, err = st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            "ooo:tool:late_pre",
		SupervisorSessionID: "sess_ooo",
		Provider:            "claude-code",
		ProviderToolCallID:  "toolu_race_1",
		Channel:             schema.ChannelHook,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventToolStarted,
		Tool:                &schema.ToolPayload{ToolName: "Bash", Category: "shell", Summary: "unittest", Status: schema.ToolStatusRunning},
		Payload:             map[string]any{"status": "running"},
		ProviderMeta:        map[string]any{"hook_event_name": "PreToolUse"},
	})
	if err != nil {
		t.Fatalf("ingest late pre-tool: %v", err)
	}

	var status, channels string
	if err := st.db.QueryRowContext(ctx, `SELECT status, channels_seen_json FROM tool_executions WHERE provider_tool_call_id = 'toolu_race_1'`).Scan(&status, &channels); err != nil {
		t.Fatalf("query tool: %v", err)
	}
	if status != "failed" {
		t.Fatalf("terminal tool status regressed to %q", status)
	}
	if !strings.Contains(channels, "stream_json") || !strings.Contains(channels, "hook:PreToolUse") {
		t.Fatalf("expected merged multi-channel provenance, got %s", channels)
	}
}

func TestLegitimateRepeatedEventsAndExplicitErrors(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "repeat.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	if err := st.CreateSession(ctx, SessionRecord{
		SessionID:    "sess_rep",
		Provider:     "codex",
		State:        schema.SessionRunning,
		WorktreePath: "/tmp/wt",
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Two legitimate repeated executions of the identical command have distinct provider_tool_call_id values.
	for _, callID := range []string{"exec-1", "exec-2"} {
		res, err := st.IngestEvent(ctx, schema.NormalizedEvent{
			DedupKey:            "codex:sess_rep:rpc:" + callID + ":started",
			SupervisorSessionID: "sess_rep",
			Provider:            "codex",
			ProviderToolCallID:  callID,
			Channel:             schema.ChannelJSONRPC,
			Provenance:          schema.ProvenanceObserved,
			EventType:           schema.EventToolStarted,
			Tool:                &schema.ToolPayload{ToolName: "commandExecution", Category: "shell", Summary: "python3 -m unittest", Status: schema.ToolStatusRunning},
			Payload:             map[string]any{"summary": "python3 -m unittest"},
		})
		if err != nil || res.Duplicate {
			t.Fatalf("legitimate repeat %s failed or falsely deduplicated: res=%+v err=%v", callID, res, err)
		}
	}
	if n, _ := st.CountRows(ctx, "tool_executions"); n != 2 {
		t.Fatalf("expected 2 distinct tool_executions rows, got %d", n)
	}

	// Foreign-key violation on unknown session MUST return a real error (not be swallowed as a duplicate!).
	_, err = st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            "fk:missing:session",
		SupervisorSessionID: "sess_does_not_exist",
		Provider:            "codex",
		Channel:             schema.ChannelJSONRPC,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventWarningRaised,
		Payload:             map[string]any{"message": "test"},
	})
	if err == nil {
		t.Fatalf("expected foreign key error for nonexistent session, got nil")
	}
}

func TestPrePersistenceSecretRedactionInSQLite(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "redact.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	if err := st.CreateSession(ctx, SessionRecord{
		SessionID:    "sess_sec",
		Provider:     "claude-code",
		State:        schema.SessionRunning,
		WorktreePath: "/tmp/wt",
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	secretKey := "sk_test_synthetic_000000000000000000000000"
	secretPass := "synth_pass_9999"
	_, err = st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            "sec:tool:1",
		SupervisorSessionID: "sess_sec",
		Provider:            "claude-code",
		ProviderToolCallID:  "toolu_sec_1",
		Channel:             schema.ChannelStreamJSON,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventToolRequested,
		Tool: &schema.ToolPayload{
			ToolName: "Bash",
			Category: "shell",
			Summary:  "curl -H 'Authorization: Bearer " + secretKey + "' postgresql://poc_user:" + secretPass + "@127.0.0.1:5432/db",
			Status:   schema.ToolStatusRequested,
		},
		Payload: map[string]any{
			"note": "SYNTH_API_KEY=" + secretKey + " db=postgresql://poc_user:" + secretPass + "@127.0.0.1:5432/db",
		},
	})
	if err != nil {
		t.Fatalf("ingest secret test event: %v", err)
	}

	var pJSON, tSum string
	_ = st.db.QueryRowContext(ctx, `SELECT payload_json FROM events WHERE dedup_key = 'sec:tool:1'`).Scan(&pJSON)
	_ = st.db.QueryRowContext(ctx, `SELECT command_or_target_summary FROM tool_executions WHERE provider_tool_call_id = 'toolu_sec_1'`).Scan(&tSum)

	for _, leaked := range []string{secretKey, secretPass} {
		if strings.Contains(pJSON, leaked) || strings.Contains(tSum, leaked) {
			t.Fatalf("plaintext synthetic secret %q persisted to SQLite! payload=%s summary=%s", leaked, pJSON, tSum)
		}
	}
}
