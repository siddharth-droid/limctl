package supervisor

import (
	"context"
	"sync"

	"agent-supervisor/internal/reliability"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// loopWatcher feeds finished shell commands to the alert-only loop detector. Fingerprinting a
// workspace runs git, so it happens here and never delays event ingestion.
type loopWatcher struct {
	st       *store.SQLiteStore
	detector *reliability.LoopDetector

	mu    sync.Mutex
	queue []schema.NormalizedEvent
	wake  chan struct{}
}

func newLoopWatcher(st *store.SQLiteStore) *loopWatcher {
	return &loopWatcher{st: st, detector: reliability.NewLoopDetector(3), wake: make(chan struct{}, 1)}
}

func (w *loopWatcher) observe(ev schema.NormalizedEvent) {
	// Claude's stream reports results without the command; the hook for the same tool has it.
	if ev.EventType != schema.EventToolCompleted || ev.Tool == nil || ev.Tool.Category != "shell" || ev.Tool.Summary == "" {
		return
	}
	if ev.Tool.Status != schema.ToolStatusFailed && ev.Tool.Status != schema.ToolStatusSucceeded {
		return
	}
	w.mu.Lock()
	w.queue = append(w.queue, ev)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *loopWatcher) run(ctx context.Context) {
	for {
		w.mu.Lock()
		batch := w.queue
		w.queue = nil
		w.mu.Unlock()
		for _, ev := range batch {
			w.check(ctx, ev)
		}
		if len(batch) > 0 {
			continue
		}
		select {
		case <-w.wake:
		case <-ctx.Done():
			return
		}
	}
}

func (w *loopWatcher) check(ctx context.Context, ev schema.NormalizedEvent) {
	rec, err := w.st.GetSession(ctx, ev.SupervisorSessionID)
	if err != nil {
		return
	}
	hash, err := reliability.ComputeWorkspaceFingerprint(rec.WorktreePath)
	if err != nil {
		return // without a fingerprint a changed workspace could look like a loop
	}
	alert := w.detector.Observe(reliability.CommandOutcome{
		SessionID: ev.SupervisorSessionID, Provider: ev.Provider, ProviderToolCallID: ev.ProviderToolCallID,
		CommandSummary: ev.Tool.Summary, Failed: ev.Tool.Status == schema.ToolStatusFailed,
		WorkspaceHash: hash, OccurredAtUTC: ev.OccurredAtUTC,
	})
	if alert != nil {
		alert.DedupKey += ":" + ev.ProviderToolCallID // streaks restart with the supervisor
		_, _ = w.st.IngestEvent(ctx, *alert)
	}
}
