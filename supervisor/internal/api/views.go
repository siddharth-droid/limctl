package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	"agent-supervisor/internal/build"
	"agent-supervisor/internal/store"
	"agent-supervisor/internal/supervisor"
)

// Views are explicit allowlists: a column added to the store is not exposed until it is added here.

type sessionView struct {
	ID              string            `json:"id"`
	Provider        string            `json:"provider"`
	ProviderVersion string            `json:"provider_version"`
	Model           string            `json:"model"`
	Title           string            `json:"title"`
	Workspace       string            `json:"workspace"`
	Branch          string            `json:"branch"`
	State           string            `json:"state"`
	Outcome         string            `json:"outcome"`
	Runs            int               `json:"runs"`
	ExitCode        *int              `json:"exit_code"`
	CreatedAt       string            `json:"created_at"`
	UpdatedAt       string            `json:"updated_at"`
	EndedAt         string            `json:"ended_at,omitempty"`
	ProcessStarted  string            `json:"process_started_at,omitempty"`
	Live            supervisor.Status `json:"live"`
	Control         *controlView      `json:"control"`
	Isolation       isolationView     `json:"isolation"`
	Usage           usageView         `json:"usage"`
}

// controlView separates what was asked for from what was confirmed.
type controlView struct {
	Requested string  `json:"requested"`
	Confirmed *string `json:"confirmed"`
}

// isolationView keeps three different claims apart.
type isolationView struct {
	RequestedRuntime string          `json:"requested_runtime"`
	ActualRuntime    string          `json:"actual_runtime"`
	Configured       string          `json:"configured"`        // what we asked the provider for
	ProviderReported json.RawMessage `json:"provider_reported"` // what the provider says it applied
	Verified         json.RawMessage `json:"verified"`          // what this supervisor enforced and checked; null = nothing
}

type usageView struct {
	Scope      string   `json:"scope"`
	Models     string   `json:"models"`
	Total      *int64   `json:"total"`
	Input      *int64   `json:"input"`
	Cached     *int64   `json:"cached_input"`
	CacheWrite *int64   `json:"cache_write"`
	Output     *int64   `json:"output"`
	Reasoning  *int64   `json:"reasoning"`
	Context    *int64   `json:"context_window"`
	CostUSD    *float64 `json:"cost_usd"`
	CostBasis  string   `json:"cost_basis"`
	ObservedAt string   `json:"observed_at,omitempty"`
}

func raw(s *string) json.RawMessage {
	if s == nil || !json.Valid([]byte(*s)) {
		return nil
	}
	return json.RawMessage(*s)
}

func (s *Server) sessionView(r *http.Request, rec store.SessionRecord) (sessionView, error) {
	u, err := s.sup.Store.GetSessionUsageSummary(r.Context(), rec.SessionID)
	if err != nil {
		return sessionView{}, err
	}
	v := sessionView{
		ID: rec.SessionID, Provider: rec.Provider, ProviderVersion: rec.ProviderVersion, Model: rec.Model, Title: rec.Title,
		Workspace: rec.WorktreePath, Branch: rec.Branch, State: string(rec.State), Outcome: string(rec.TaskOutcome), Runs: rec.RunSeq,
		ExitCode: rec.ProcessExitCode, CreatedAt: rec.CreatedAtUTC, UpdatedAt: rec.UpdatedAtUTC, EndedAt: rec.EndedAtUTC, ProcessStarted: rec.ProcessStartedAtUTC,
		Live: s.sup.Status(rec),
		Isolation: isolationView{RequestedRuntime: rec.RequestedRuntime, ActualRuntime: rec.RuntimeDriverID, Configured: rec.AccessMode,
			ProviderReported: raw(rec.ReportedSandboxJSON), Verified: raw(rec.VerifiedEnforcementJSON)},
		Usage: usageView{Scope: string(u.AuthoritativeScope), Models: u.Model, Total: u.TotalTokens, Input: u.InputTokens, Cached: u.CachedInputTokens,
			CacheWrite: u.CacheWriteTokens, Output: u.OutputTokens, Reasoning: u.ReasoningTokens, Context: u.ContextWindowTokens,
			CostUSD: u.CostUSD, CostBasis: string(u.CostBasis), ObservedAt: u.ObservedAtUTC},
	}
	if rec.ControlRequestedAction != nil {
		v.Control = &controlView{Requested: *rec.ControlRequestedAction, Confirmed: rec.ControlConfirmedOutcome}
	}
	return v, nil
}

func (s *Server) sessionViews(r *http.Request, recs []store.SessionRecord) ([]sessionView, error) {
	out := make([]sessionView, 0, len(recs))
	for _, rec := range recs {
		v, err := s.sessionView(r, rec)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) listSessions(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit := 100
	if q := r.URL.Query().Get("limit"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 || n > 500 {
			return nil, supervisor.InvalidInput("limit must be between 1 and 500")
		}
		limit = n
	}
	recs, err := s.sup.Store.ListSessions(r.Context(), limit)
	if err != nil {
		return nil, err
	}
	return s.sessionViews(r, recs)
}

func (s *Server) attention(_ http.ResponseWriter, r *http.Request) (any, error) {
	recs, err := s.sup.Store.ListSessions(r.Context(), 100)
	if err != nil {
		return nil, err
	}
	quotas, err := s.sup.Quotas(r.Context())
	if err != nil {
		return nil, err
	}
	return s.sup.Attention(r.Context(), recs, quotas)
}

// overview is one consistent snapshot of everything the dashboard's lists need.
func (s *Server) overview(_ http.ResponseWriter, r *http.Request) (any, error) {
	var recs []store.SessionRecord // an observer has no sessions, whatever an earlier supervisor left here
	var err error
	if !s.sup.ObserverOnly() {
		if recs, err = s.sup.Store.ListSessions(r.Context(), 100); err != nil {
			return nil, err
		}
	}
	sessions, err := s.sessionViews(r, recs)
	if err != nil {
		return nil, err
	}
	quotas, err := s.sup.Quotas(r.Context())
	if err != nil {
		return nil, err
	}
	items, err := s.sup.Attention(r.Context(), recs, quotas)
	if err != nil {
		return nil, err
	}
	if s.sup.ObserverOnly() {
		items = slices.DeleteFunc(items, func(a supervisor.AttentionItem) bool { return a.Kind != "quota" })
	}
	return map[string]any{
		"observer_only": s.sup.ObserverOnly(), "setup": s.sup.Setup(), "version": build.Version,
		"now": time.Now().UTC(), "demo": s.sup.Demo(), "sessions": sessions, "quotas": quotas, "attention": items,
		"approvals": s.sup.Approvals(), "providers": s.sup.Providers(), "runtimes": s.sup.Runtimes(), "external": s.sup.Observed(), "sandbox": s.sup.Sandbox(),
		"preferences": map[string]bool{"save_conversations": s.sup.History.SaveByDefault()},
	}, nil
}

type event struct {
	Seq        int64           `json:"seq"`
	SessionID  string          `json:"session_id"`
	Type       string          `json:"type"`
	Channel    string          `json:"channel"`
	Provenance string          `json:"provenance"`
	At         string          `json:"at"`
	TurnID     string          `json:"turn_id,omitempty"`
	ToolID     string          `json:"tool_id,omitempty"`
	Payload    json.RawMessage `json:"payload"`
}

func eventView(e store.EventRecord) event {
	return event{Seq: e.Seq, SessionID: e.SessionID, Type: e.EventType, Channel: e.Channel, Provenance: e.Provenance, At: e.OccurredAtUTC, TurnID: e.TurnID, ToolID: e.ToolID, Payload: raw(&e.PayloadJSON)}
}

type toolView struct {
	ID          string `json:"id"`
	TurnID      string `json:"turn_id"`
	Name        string `json:"name"`
	Category    string `json:"category"`
	Summary     string `json:"summary"`
	Status      string `json:"status"`
	Provenance  string `json:"status_provenance"`
	Reason      string `json:"status_reason,omitempty"`
	SideEffects string `json:"side_effects,omitempty"`
	ExitCode    *int   `json:"exit_code"`
	DurationMS  *int64 `json:"duration_ms"`                // running only
	WaitMS      *int64 `json:"approval_wait_ms,omitempty"` // waiting for a person
	CombinedMS  *int64 `json:"combined_ms,omitempty"`      // both together, from before they were kept apart
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at,omitempty"`
}

type turnView struct {
	ID          string `json:"id"`
	Index       int    `json:"index"`
	State       string `json:"state"`
	Outcome     string `json:"outcome"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at,omitempty"`
	DurationMS  *int64 `json:"duration_ms"`
}

func (s *Server) getSession(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx, id := r.Context(), r.PathValue("id")
	rec, err := s.sup.Store.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	v, err := s.sessionView(r, rec)
	if err != nil {
		return nil, err
	}
	turns, err := s.sup.Store.ListTurns(ctx, id)
	if err != nil {
		return nil, err
	}
	tools, err := s.sup.Store.ListToolExecutions(ctx, id)
	if err != nil {
		return nil, err
	}
	const maxEvents = 500
	evs, err := s.sup.Store.ListRecentSessionEvents(ctx, id, maxEvents)
	if err != nil {
		return nil, err
	}
	tv, uv, ev := []toolView{}, []turnView{}, []event{}
	for _, t := range tools {
		tv = append(tv, toolView{ID: t.ToolID, TurnID: t.TurnID, Name: t.ToolName, Category: t.Category, Summary: t.Summary, Status: t.Status, Provenance: t.StatusProvenance,
			Reason: t.StatusReason, SideEffects: t.SideEffects, ExitCode: t.ExitCode, DurationMS: t.DurationMS, WaitMS: t.ApprovalWaitMS, CombinedMS: t.CombinedMS, StartedAt: t.StartedAtUTC, CompletedAt: t.CompletedAtUTC})
	}
	for _, t := range turns {
		uv = append(uv, turnView{ID: t.TurnID, Index: t.Index, State: t.State, Outcome: t.Outcome, StartedAt: t.StartedAtUTC, CompletedAt: t.CompletedAtUTC, DurationMS: t.DurationMS})
	}
	for _, e := range evs {
		ev = append(ev, eventView(e))
	}
	return map[string]any{"session": v, "turns": uv, "tools": tv, "events": ev, "events_truncated": len(evs) == maxEvents, "running_commands": s.sup.RunningCommands(id)}, nil
}
