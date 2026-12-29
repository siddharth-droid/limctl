package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// AttentionItem is something a person should look at. Its ID names one occurrence, so dismissing it
// does not hide the next one. Pending approvals are listed separately and cannot be dismissed.
type AttentionItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // loop | files | uncertain | failed | detached | quota
	SessionID string `json:"session_id,omitempty"`
	Provider  string `json:"provider"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	At        string `json:"at"`
}

// Quota is the latest known reading of one rate-limit window.
type Quota struct {
	Provider        string   `json:"provider"`
	Account         string   `json:"account"` // opaque local identifier
	Bucket          string   `json:"bucket"`
	Plan            *string  `json:"plan"`
	Window          string   `json:"window"`
	DurationSeconds *int64   `json:"duration_seconds"`
	UsedPercent     *float64 `json:"used_percent"`
	ResetsAt        *string  `json:"resets_at"`
	ProviderStatus  *string  `json:"provider_status"`
	ObservedAt      string   `json:"observed_at"`
	Source          string   `json:"source"`
	Stale           bool     `json:"stale"`        // read more than 30 minutes ago
	ResetPassed     bool     `json:"reset_passed"` // the window has reset since, so used_percent is out of date
	// Lower is set when a session reported a lower value and it cannot be told whether that one is newer. Then
	// used_percent must not be shown as certain.
	Lower *float64 `json:"lower_percent,omitempty"`
}

const (
	quotaStaleAfter = 30 * time.Minute
	quotaWarnAt     = 80.0
)

// Quotas returns the latest reading per provider, account and window.
func (s *Supervisor) Quotas(ctx context.Context) ([]Quota, error) {
	recs, err := s.Store.GetLatestQuotas(ctx, "", "")
	if err != nil {
		return nil, err
	}
	now := time.Now()
	recs = s.codexReadings(recs)
	out := []Quota{}
	for _, r := range recs {
		q := Quota{Provider: r.Provider, Account: r.AccountProfileID, Bucket: r.RateLimitBucket, Plan: r.PlanType, Window: r.WindowID,
			DurationSeconds: r.DurationSeconds, UsedPercent: r.UtilizationPct, ResetsAt: r.ResetsAtUTC, ProviderStatus: r.Status, ObservedAt: r.ObservedAtUTC, Source: r.Source, Lower: s.uncertain(r.Source, r.WindowID)}
		if t, err := time.Parse(time.RFC3339Nano, r.ObservedAtUTC); err == nil {
			q.Stale = now.Sub(t) > quotaStaleAfter
		}
		if r.ResetsAtUTC != nil {
			if t, err := time.Parse(time.RFC3339, *r.ResetsAtUTC); err == nil {
				q.ResetPassed = now.After(t)
			}
		}
		out = append(out, q)
	}
	return out, nil
}

// label names the window for a person.
func (q Quota) label() string {
	name := q.Window
	if q.DurationSeconds != nil {
		switch *q.DurationSeconds {
		case 5 * 3600:
			name = "5-hour"
		case 7 * 86400:
			name = "weekly"
		}
	}
	if q.Provider == Antigravity {
		return q.Bucket + ", " + name
	}
	return name
}

// Attention collects undismissed items, given the sessions and quotas already loaded.
func (s *Supervisor) Attention(ctx context.Context, sessions []store.SessionRecord, quotas []Quota) ([]AttentionItem, error) {
	dismissed, err := s.Store.DismissedAttention(ctx)
	if err != nil {
		return nil, err
	}
	items := []AttentionItem{}
	add := func(it AttentionItem) {
		if !dismissed[it.ID] {
			items = append(items, it)
		}
	}

	loops, err := s.Store.ListEventsByType(ctx, schema.EventReliabilityLoopDetected, 200)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, ev := range loops { // newest first, so the highest count of a streak wins
		var p struct {
			Count       int    `json:"repeat_count"`
			Fingerprint string `json:"command_fingerprint"`
			Summary     string `json:"command_summary"`
		}
		if json.Unmarshal([]byte(ev.PayloadJSON), &p) != nil || seen[ev.SessionID+p.Fingerprint] {
			continue
		}
		seen[ev.SessionID+p.Fingerprint] = true
		add(AttentionItem{ID: fmt.Sprintf("loop:%s:%d", ev.SessionID, ev.Seq), Kind: "loop", SessionID: ev.SessionID, Provider: ev.Provider, At: ev.OccurredAtUTC,
			Title: fmt.Sprintf("Same command failed %d times with no file changes", p.Count), Detail: p.Summary})
	}

	warnings, err := s.Store.ListEventsByType(ctx, schema.EventWarningRaised, 200)
	if err != nil {
		return nil, err
	}
	for _, ev := range warnings {
		var p struct{ Code, Files string }
		_ = json.Unmarshal([]byte(ev.PayloadJSON), &p)
		it := AttentionItem{ID: fmt.Sprintf("files:%s:%d", ev.SessionID, ev.Seq), Kind: "files", SessionID: ev.SessionID, Provider: ev.Provider, At: ev.OccurredAtUTC, Detail: p.Files}
		switch p.Code {
		case "command_files_runs_later":
			it.Title = "Files were changed that run code, or steer agents, when you use them"
		case "command_files_not_kept":
			it.Title = "A command tried to change files that run by themselves; they were not kept"
		case "command_files_conflict":
			it.Title = "Files changed while a command ran; your version was kept and the command's was not applied"
		case "command_files_failed":
			it.Title = "Some of a command's changes could not be copied"
		case "command_copy_interrupted":
			it.Title = "agctl stopped while copying a command's changes; the copy is incomplete"
		default:
			continue
		}
		add(it)
	}

	for _, r := range sessions {
		it := AttentionItem{ID: fmt.Sprintf("session:%s:r%d:%s:%s", r.SessionID, r.RunSeq, r.State, r.TaskOutcome), SessionID: r.SessionID, Provider: r.Provider, At: r.UpdatedAtUTC}
		switch {
		case r.State == schema.SessionDetached:
			it.Kind, it.Title, it.Detail = "detached", "Still running from an earlier supervisor", "It can be watched but not controlled from here."
		case r.State == schema.SessionInterrupted:
			it.Kind, it.Title, it.Detail = "uncertain", "Turn interrupted", "Its last command may still be running until you stop the process. Check the workspace before continuing."
		case r.State == schema.SessionCancelled:
			it.Kind, it.Title, it.Detail = "uncertain", "Stopped while working", "Work in progress may be partly applied. Check the workspace before continuing."
		case r.State == schema.SessionUnknown:
			it.Kind, it.Title, it.Detail = "uncertain", "Outcome unknown", "The process ended without reporting a result. Nothing was retried."
		case r.State == schema.SessionFailed && r.TaskOutcome == schema.TaskOutcomeUncertain:
			it.Kind, it.Title, it.Detail = "failed", "Agent process failed mid-task", "Work in progress may be partly applied. Check the workspace before continuing."
		case r.State == schema.SessionFailed || r.TaskOutcome == schema.TaskOutcomeFailed && !r.State.IsActive():
			it.Kind, it.Title, it.Detail = "failed", "Agent failed", "Open the session for the reported error."
		default:
			continue
		}
		add(it)
	}

	for _, q := range quotas {
		if q.UsedPercent == nil || *q.UsedPercent < quotaWarnAt || q.ResetPassed || q.Lower != nil {
			continue
		}
		reset := ""
		if q.ResetsAt != nil {
			reset = *q.ResetsAt
		}
		add(AttentionItem{ID: fmt.Sprintf("quota:%s:%s:%s:%s", q.Provider, q.Account, q.Window, reset), Kind: "quota", Provider: q.Provider, At: q.ObservedAt,
			Title: fmt.Sprintf("%.0f%% of a quota window used", *q.UsedPercent), Detail: q.label()})
	}
	return items, nil
}
