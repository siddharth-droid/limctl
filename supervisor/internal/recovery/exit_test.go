package recovery

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

func TestFinalizeOnExitDistinguishesStartupFailureFromPartialExecution(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "exit.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	// Case 1: Startup failure (still in 'starting') -> failed + task_outcome='failed', live PID cleared.
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "s_start_fail", Provider: "claude-code", State: schema.SessionStarting, WorktreePath: "/tmp/wt"})
	_ = st.UpdateProcessInfo(ctx, "s_start_fail", 1234, 1234, nil)
	if err := FinalizeOnExit(ctx, st, "s_start_fail", "claude-code", 1, false, ""); err != nil {
		t.Fatalf("finalize startup failure: %v", err)
	}
	r1, _ := st.GetSession(ctx, "s_start_fail")
	if r1.State != schema.SessionFailed || r1.TaskOutcome != schema.TaskOutcomeFailed || r1.PID != nil || r1.ProcessExitCode == nil || *r1.ProcessExitCode != 1 {
		t.Fatalf("unexpected startup failure record: %+v", r1)
	}

	// Case 2: Non-zero exit after entering 'running' without terminal event -> failed + task_outcome='uncertain'.
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "s_partial_fail", Provider: "claude-code", State: schema.SessionRunning, WorktreePath: "/tmp/wt"})
	_ = st.UpdateProcessInfo(ctx, "s_partial_fail", 5678, 5678, nil)
	if err := FinalizeOnExit(ctx, st, "s_partial_fail", "claude-code", 137, false, ""); err != nil {
		t.Fatalf("finalize partial failure: %v", err)
	}
	r2, _ := st.GetSession(ctx, "s_partial_fail")
	if r2.State != schema.SessionFailed || r2.TaskOutcome != schema.TaskOutcomeUncertain || r2.PID != nil {
		t.Fatalf("unexpected partial failure record: %+v", r2)
	}
}

func startTool(t *testing.T, st *store.SQLiteStore, sess string) {
	t.Helper()
	if _, err := st.IngestEvent(context.Background(), schema.NormalizedEvent{
		DedupKey: sess + ":start", SupervisorSessionID: sess, Provider: "codex", ProviderToolCallID: "exec-1",
		Channel: schema.ChannelJSONRPC, Provenance: schema.ProvenanceObserved, EventType: schema.EventToolStarted,
		Tool: &schema.ToolPayload{ToolName: "commandExecution", Category: "shell", Status: schema.ToolStatusRunning},
	}); err != nil {
		t.Fatal(err)
	}
}

func assertToolUnknown(t *testing.T, st *store.SQLiteStore, sess string) {
	t.Helper()
	tools, err := st.ListToolExecutions(context.Background(), sess)
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools=%v err=%v", tools, err)
	}
	if tl := tools[0]; tl.Status != "unknown" || tl.StatusProvenance != "inferred" || tl.SideEffects != "uncertain" || tl.ExitCode != nil {
		t.Fatalf("in-flight tool not settled as unknown: %+v", tl)
	}
}

func TestProcessExitWithoutTurnEndSettlesSessionAndTools(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "exit2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for sess, tc := range map[string]struct {
		exit int
		want schema.SessionState
	}{"killed": {-1, schema.SessionFailed}, "clean": {0, schema.SessionUnknown}} {
		_ = st.CreateSession(ctx, store.SessionRecord{SessionID: sess, Provider: "codex", State: schema.SessionRunning, WorktreePath: "/tmp/wt"})
		startTool(t, st, sess)
		if err := FinalizeOnExit(ctx, st, sess, "codex", tc.exit, false, ""); err != nil {
			t.Fatal(err)
		}
		if s, _ := st.GetSession(ctx, sess); s.State != tc.want || s.TaskOutcome != schema.TaskOutcomeUncertain {
			t.Fatalf("%s: %+v", sess, s)
		}
		assertToolUnknown(t, st, sess)
	}
}

func TestRestartKeepsInterruptedSessionResumableAndSettlesLostTools(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "restart.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "interrupted", Provider: "codex", State: schema.SessionInterrupted, WorktreePath: "/tmp/wt"})
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "lost", Provider: "codex", State: schema.SessionRunning, WorktreePath: "/tmp/wt"})
	startTool(t, st, "lost")
	ticks := int64(5)
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "idle", Provider: "codex", State: schema.SessionAwaitingInput, TaskOutcome: schema.TaskOutcomeCompleted, WorktreePath: "/tmp/wt"})
	_ = st.UpdateProcessIdentity(ctx, "idle", 4242, 4242, &ticks, "b")
	insp := fakeInspector{bootID: "b", procs: map[int]int64{}}
	for i := 0; i < 2; i++ {
		if _, err := ReconcileOnStartup(ctx, st, insp); err != nil {
			t.Fatal(err)
		}
	}
	if s, _ := st.GetSession(ctx, "interrupted"); s.State != schema.SessionInterrupted {
		t.Fatalf("resumable interrupted session became %s", s.State)
	}
	assertToolUnknown(t, st, "lost")
	// Its last turn had finished, so losing the idle process changes neither state nor outcome.
	if s, _ := st.GetSession(ctx, "idle"); s.State != schema.SessionAwaitingInput || s.TaskOutcome != schema.TaskOutcomeCompleted || s.PID != nil {
		t.Fatalf("idle session misreported: %+v", s)
	}
}

func TestRecordProcessIdentityMakesLiveProcessVerifiable(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "ident.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "s", Provider: "codex", State: schema.SessionRunning, WorktreePath: "/tmp/wt"})
	pid := os.Getpid()
	insp := fakeInspector{bootID: "b", procs: map[int]int64{pid: 77}}
	if err := RecordProcessIdentity(ctx, st, insp, "s", pid, pid); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetSession(ctx, "s")
	if ok, reason := VerifyIdentity(insp, rec); !ok {
		t.Fatalf("live process not verifiable: %s", reason)
	}
}
