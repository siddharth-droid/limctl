package replay

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

const intSess = "sess_codex_interrupt"

// openInterrupted replays the synthetic sequence: item/started for exec-inflight,
// then turn/completed(status=interrupted) with no item/completed in between.
func openInterrupted(t *testing.T) (*store.SQLiteStore, *CodexRPCMapper) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "int.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateSession(ctx, store.SessionRecord{SessionID: intSess, Provider: "codex", State: schema.SessionStarting, WorktreePath: "/tmp/wt"}); err != nil {
		t.Fatal(err)
	}
	rctx := ReplayContext{SupervisorSessionID: intSess}
	evs, err := MapCodexRPCFile(filepath.Join(portableFixturesDir, "codex-interrupt-rpc.jsonl"), rctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if _, err := st.IngestEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	return st, NewCodexRPCMapper(rctx)
}

func feed(t *testing.T, st *store.SQLiteStore, m *CodexRPCMapper, method string, params map[string]any) {
	t.Helper()
	params["threadId"] = "synth-int-thread"
	for _, ev := range m.MapServerMessage(map[string]any{"method": method, "params": params}, time.Now()) {
		if _, err := st.IngestEvent(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
}

func item(id, status string, extra map[string]any) map[string]any {
	it := map[string]any{"id": id, "type": "commandExecution", "status": status, "command": "sleep 6"}
	for k, v := range extra {
		it[k] = v
	}
	return map[string]any{"turnId": "synth-int-turn-1", "item": it}
}

func tool(t *testing.T, st *store.SQLiteStore, callID string) store.ToolExecutionRecord {
	t.Helper()
	tools, err := st.ListToolExecutions(context.Background(), intSess)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools {
		if tl.ProviderToolCallID == callID {
			return tl
		}
	}
	t.Fatalf("tool %s not found", callID)
	return store.ToolExecutionRecord{}
}

func assertInferredUnknown(t *testing.T, tl store.ToolExecutionRecord) {
	t.Helper()
	if tl.Status != "unknown" || tl.StatusProvenance != "inferred" || tl.StatusReason != "turn_interrupted" || tl.SideEffects != "uncertain" {
		t.Fatalf("want an inferred unknown result with uncertain side effects, got %+v", tl)
	}
	if tl.ExitCode != nil || tl.DurationMS != nil || tl.CompletedAtUTC != "" {
		t.Fatalf("fabricated completion data: %+v", tl)
	}
}

func TestInterruptedTurnReconcilesOnlyInFlightTools(t *testing.T) {
	ctx := context.Background()
	st, _ := openInterrupted(t)

	assertInferredUnknown(t, tool(t, st, "exec-inflight"))
	if done := tool(t, st, "exec-done"); done.Status != "succeeded" || done.StatusProvenance != "observed" || done.ExitCode == nil || *done.ExitCode != 0 {
		t.Fatalf("finished tool must be untouched: %+v", done)
	}
	s, _ := st.GetSession(ctx, intSess)
	if s.State != schema.SessionInterrupted || s.TaskOutcome != schema.TaskOutcomeUncertain {
		t.Fatalf("unexpected session: %+v", s)
	}

	evs, err := st.ListEvents(ctx, intSess)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, ev := range evs {
		count[fmt.Sprintf("%s/%s/%s", ev.EventType, ev.Channel, ev.Provenance)]++
	}
	// Provider events are preserved as observed; the inference is one separate supervisor event.
	for k, want := range map[string]int{
		"tool.started/json_rpc/observed":       2,
		"tool.completed/json_rpc/observed":     1,
		"turn.interrupted/json_rpc/observed":   1,
		"tool.reconciled/supervisor/inferred":  1,
		"tool.completed/supervisor/inferred":   0,
		"turn.interrupted/supervisor/inferred": 0,
	} {
		if count[k] != want {
			t.Errorf("%s: got %d want %d (all: %v)", k, count[k], want, count)
		}
	}
}

func TestLateProviderCompletionSupersedesInference(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
		exit      any
	}{{"completed", "succeeded", 0.0}, {"failed", "failed", 130.0}, {"declined", "denied", nil}} {
		t.Run(tc.raw, func(t *testing.T) {
			st, m := openInterrupted(t)
			feed(t, st, m, "item/completed", item("exec-inflight", tc.raw, map[string]any{"exitCode": tc.exit}))
			tl := tool(t, st, "exec-inflight")
			if tl.Status != tc.want || tl.StatusProvenance != "observed" || tl.StatusReason != "" || tl.SideEffects != "" || tl.CompletedAtUTC == "" {
				t.Fatalf("observed result must win: %+v", tl)
			}
			if (tl.ExitCode != nil) != (tc.exit != nil) {
				t.Fatalf("exit code mismatch: %+v", tl)
			}
			// A repeated interruption must not downgrade the observed result.
			feed(t, st, m, "turn/completed", map[string]any{"turn": map[string]any{"id": "synth-int-turn-1", "status": "interrupted"}})
			if again := tool(t, st, "exec-inflight"); again.Status != tc.want || again.StatusProvenance != "observed" {
				t.Fatalf("observed result downgraded: %+v", again)
			}
		})
	}
}

func TestLateToolStartsAfterInterruptionDoNotLookLive(t *testing.T) {
	st, m := openInterrupted(t)
	// First sight of this tool arrives after its turn was already interrupted.
	feed(t, st, m, "item/started", item("exec-late", "inProgress", nil))
	assertInferredUnknown(t, tool(t, st, "exec-late"))
}

func TestFollowUpTurnAfterInterruptionKeepsAttributionAndSessionState(t *testing.T) {
	ctx := context.Background()
	st, m := openInterrupted(t)

	feed(t, st, m, "turn/started", map[string]any{"turn": map[string]any{"id": "synth-int-turn-2"}})
	if s, _ := st.GetSession(ctx, intSess); s.State != schema.SessionRunning {
		t.Fatalf("new turn must make the interrupted session running, got %s", s.State)
	}
	it := item("exec-t2", "inProgress", nil)
	it["turnId"] = "synth-int-turn-2"
	feed(t, st, m, "item/started", it)
	// A straggler from turn 1 must not steal attribution or touch turn 2's live tool.
	feed(t, st, m, "item/completed", item("exec-inflight", "failed", nil))
	if live := tool(t, st, "exec-t2"); live.Status != "running" {
		t.Fatalf("turn 2 tool disturbed: %+v", live)
	}
	if a, b := tool(t, st, "exec-t2").TurnID, tool(t, st, "exec-inflight").TurnID; a == "" || b == "" || a == b {
		t.Fatalf("tools not attributed to their own turns: %q %q", a, b)
	}
	it = item("exec-t2", "completed", map[string]any{"exitCode": 0.0})
	it["turnId"] = "synth-int-turn-2"
	feed(t, st, m, "item/completed", it)
	feed(t, st, m, "turn/completed", map[string]any{"turn": map[string]any{"id": "synth-int-turn-2", "status": "completed"}})
	if s, _ := st.GetSession(ctx, intSess); s.State != schema.SessionAwaitingInput || s.TaskOutcome != schema.TaskOutcomeCompleted {
		t.Fatalf("session stuck after follow-up turn: %+v", s)
	}
	// The interrupted turn's own start arriving again out of order must not revive anything.
	feed(t, st, m, "turn/started", map[string]any{"turn": map[string]any{"id": "synth-int-turn-1"}})
	if s, _ := st.GetSession(ctx, intSess); s.State != schema.SessionAwaitingInput {
		t.Fatalf("stale turn/started revived session: %s", s.State)
	}
}

func TestReconcileScopeByTurnOutcomeAndSessionEnd(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ turnStatus, toolStatus, reason string }{
		{"failed", "unknown", "turn_failed"},
		// A normally completed turn says nothing about a tool that never reported: do not guess.
		{"completed", "running", ""},
	} {
		t.Run(tc.turnStatus, func(t *testing.T) {
			st, m := openInterrupted(t)
			feed(t, st, m, "turn/started", map[string]any{"turn": map[string]any{"id": "t9"}})
			it := item("exec-t9", "inProgress", nil)
			it["turnId"] = "t9"
			feed(t, st, m, "item/started", it)
			feed(t, st, m, "turn/completed", map[string]any{"turn": map[string]any{"id": "t9", "status": tc.turnStatus}})
			if tl := tool(t, st, "exec-t9"); tl.Status != tc.toolStatus || tl.StatusReason != tc.reason || tl.ExitCode != nil {
				t.Fatalf("got %+v", tl)
			}
			if tc.turnStatus != "completed" {
				return
			}
			// Once the session itself is lost, the leftover tool becomes explicitly unknown.
			if _, err := st.IngestEvent(ctx, schema.NormalizedEvent{
				DedupKey: "lost", SupervisorSessionID: intSess, Provider: "codex",
				Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceInferred,
				EventType: schema.EventSessionRecovered, Payload: map[string]any{"to_state": "unknown"},
			}); err != nil {
				t.Fatal(err)
			}
			if tl := tool(t, st, "exec-t9"); tl.Status != "unknown" || tl.StatusProvenance != "inferred" || tl.SideEffects != "uncertain" {
				t.Fatalf("got %+v", tl)
			}
		})
	}
}

func TestCodexItemStatusNeverDefaultsToSuccess(t *testing.T) {
	// Enum from `codex app-server generate-json-schema` 0.177.3, plus an unrecognised future value.
	for raw, want := range map[string]schema.ToolStatus{
		"completed": schema.ToolStatusSucceeded, "failed": schema.ToolStatusFailed,
		"declined": schema.ToolStatusDenied, "somethingNew": schema.ToolStatusUnknown, "": schema.ToolStatusUnknown,
	} {
		m := NewCodexRPCMapper(ReplayContext{SupervisorSessionID: intSess})
		evs := m.MapServerMessage(map[string]any{"method": "item/completed", "params": item("x", raw, nil)}, time.Now())
		if len(evs) != 1 || evs[0].Tool.Status != want {
			t.Errorf("%q: got %+v want %s", raw, evs[0].Tool, want)
		}
	}
}
