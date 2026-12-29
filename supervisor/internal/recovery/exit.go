package recovery

import (
	"context"
	"fmt"
	"time"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// RecordProcessIdentity stores the full (PID, StartTicks, BootID) tuple that VerifyIdentity needs.
// If /proc cannot be read, only PID/PGID are stored and recovery will refuse to claim the process.
func RecordProcessIdentity(ctx context.Context, st *store.SQLiteStore, inspector ProcessInspector, sessionID string, pid, pgid int) error {
	bootID, bootErr := inspector.CurrentBootID()
	ticks, alive, tickErr := inspector.InspectPID(pid)
	if bootErr != nil || tickErr != nil || !alive || bootID == "" {
		return st.UpdateProcessInfo(ctx, sessionID, pid, pgid, nil)
	}
	return st.UpdateProcessIdentity(ctx, sessionID, pid, pgid, &ticks, bootID)
}

// FinalizeOnExit clears live process ownership and, when the provider never reported an end, records
// what can be inferred: a startup failure, a partial execution that failed, or (on exit code 0) an
// unknown outcome. A non-empty stopReason means the supervisor ended the process on purpose, which
// makes the session cancelled; what the agent had done by then is uncertain. Tools still in flight are settled by the store in the same transaction.
func FinalizeOnExit(ctx context.Context, st *store.SQLiteStore, sessionID, provider string, exitCode int, sawTerminalEvent bool, stopReason string) error {
	if err := st.MarkProcessExited(ctx, sessionID, exitCode); err != nil {
		return err
	}
	if sawTerminalEvent {
		return nil
	}
	rec, err := st.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	switch rec.State {
	case schema.SessionCreated, schema.SessionStarting, schema.SessionRunning, schema.SessionAwaitingApproval, schema.SessionDetached:
	default:
		return nil
	}

	state, outcome, reason := schema.SessionFailed, schema.TaskOutcomeUncertain, "process_exited_without_terminal_event"
	if stopReason != "" {
		state, reason = schema.SessionCancelled, stopReason
	} else if exitCode == 0 {
		state = schema.SessionUnknown
	} else if rec.State == schema.SessionCreated || rec.State == schema.SessionStarting {
		outcome, reason = schema.TaskOutcomeFailed, "process_startup_failed"
	}
	_, err = st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("%s:%s:supervisor:exit:%d:r%d", provider, sessionID, exitCode, rec.RunSeq),
		OccurredAtUTC:       time.Now().UTC(),
		SupervisorSessionID: sessionID,
		Provider:            provider,
		Channel:             schema.ChannelSupervisor,
		Provenance:          schema.ProvenanceInferred,
		EventType:           schema.EventSessionStateChanged,
		Payload: map[string]any{
			"to_state":          string(state),
			"task_outcome":      string(outcome),
			"process_exit_code": exitCode,
			"reason":            reason,
		},
	})
	return err
}

// ReportCleanup ends leftover descendants of an exited agent and records what was checked, so "process
// exited" and "nothing it started is still running" stay separate claims.
func ReportCleanup(st *store.SQLiteStore, sessionID, provider, processKey string, tree *Tracker) {
	found, remaining := tree.Cleanup()
	names := []string{}
	for _, p := range remaining {
		names = append(names, p.Name)
	}
	_, _ = st.IngestEvent(context.Background(), schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("cleanup:%s:%s", sessionID, processKey),
		SupervisorSessionID: sessionID, Provider: provider,
		Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceObserved, EventType: schema.EventProcessCleanup,
		Payload: map[string]any{"ended_leftovers": found - len(remaining), "still_running": names},
	})
}
