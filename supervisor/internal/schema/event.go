package schema

import "time"

const SchemaVersionV1 = "1.0"

// Provenance explicitly distinguishes observed, inferred, and enforced evidence.
type Provenance string

const (
	ProvenanceObserved Provenance = "observed"
	ProvenanceInferred Provenance = "inferred"
	ProvenanceEnforced Provenance = "enforced"
)

// Channel identifies the ingestion pathway for multi-channel correlation.
type Channel string

const (
	ChannelStreamJSON Channel = "stream_json"
	ChannelJSONRPC    Channel = "json_rpc"
	ChannelHook       Channel = "hook"
	ChannelOTel       Channel = "otel"
	ChannelSupervisor Channel = "supervisor"
)

// ManagementState indicates how much visibility/control the supervisor has over a session.
type ManagementState string

const (
	ManagementManaged          ManagementState = "managed"
	ManagementPartiallyManaged ManagementState = "partially_managed"
	ManagementUnmanaged        ManagementState = "unmanaged"
	ManagementUnknown          ManagementState = "unknown"
)

// EventType enumerates normalized v1 event types across all 8 event families.
type EventType string

const (
	// 1. Session lifecycle
	EventSessionCreated      EventType = "session.created"
	EventSessionStateChanged EventType = "session.state_changed"
	EventSessionRecovered    EventType = "session.recovered"
	EventSessionEnded        EventType = "session.ended"
	// EventSessionResumed starts a new run of an existing session at the user's explicit request. It is
	// the only event that may leave a terminal state.
	EventSessionResumed EventType = "session.resumed"

	// 2. Turn lifecycle
	EventTurnStarted     EventType = "turn.started"
	EventTurnCompleted   EventType = "turn.completed"
	EventTurnInterrupted EventType = "turn.interrupted"
	EventTurnFailed      EventType = "turn.failed"

	// 3. Tool execution
	EventToolRequested EventType = "tool.requested"
	EventToolStarted   EventType = "tool.started"
	EventToolProgress  EventType = "tool.progress"
	EventToolCompleted EventType = "tool.completed"
	// EventToolReconciled is supervisor-inferred: the provider ended the turn or session without
	// ever reporting a result for this tool. It is never a substitute for tool.completed.
	EventToolReconciled EventType = "tool.reconciled"

	// 4. Approvals & control actions (requested separated from confirmed outcomes)
	EventApprovalRequested EventType = "approval.requested"
	EventApprovalDecided   EventType = "approval.decided"
	EventControlRequested  EventType = "control.requested"
	EventControlConfirmed  EventType = "control.confirmed"
	// EventControlAcknowledged means the provider accepted a control request, not that it took effect.
	EventControlAcknowledged EventType = "control.acknowledged"
	// EventProcessCleanup reports whether anything an exited agent started was still running.
	EventProcessCleanup EventType = "process.cleanup"

	// 5. Usage updates
	EventUsageUpdated EventType = "usage.updated"

	// 6. Quota updates
	EventQuotaUpdated EventType = "quota.updated"

	// 7. Errors, warnings, and interruptions
	EventErrorRaised        EventType = "error.raised"
	EventWarningRaised      EventType = "warning.raised"
	EventInterruptRequested EventType = "interrupt.requested"
	EventInterruptCompleted EventType = "interrupt.completed"

	// 8. Reliability alerts
	EventReliabilityLoopDetected   EventType = "reliability.loop_detected"
	EventReliabilityThrashDetected EventType = "reliability.thrash_detected"
	EventReliabilityActionTaken    EventType = "reliability.action_taken"
)

// ApprovalDecider records who made an approval decision.
type ApprovalDecider string

const (
	DeciderHuman  ApprovalDecider = "human"
	DeciderPolicy ApprovalDecider = "policy"
)

// CapabilityStatus explicitly separates verified support from untested or unavailable features.
type CapabilityStatus string

const (
	CapSupported   CapabilityStatus = "supported"
	CapUnavailable CapabilityStatus = "unavailable"
	CapUntested    CapabilityStatus = "untested"
	CapUnsupported CapabilityStatus = "unsupported"
)

// CapabilityManifest declares what a provider supports, as observed. It does not mean the supervisor
// implements or exposes the capability; docs/CAPABILITIES.md tracks that.
type CapabilityManifest struct {
	Provider                string           `json:"provider"`
	Version                 string           `json:"version"`
	StreamingEvents         CapabilityStatus `json:"streaming_events"`
	InProcessTurnInterrupt  CapabilityStatus `json:"in_process_turn_interrupt"`
	ProcessSignalTerminate  CapabilityStatus `json:"process_signal_terminate"`
	SessionResume           CapabilityStatus `json:"session_resume"`
	InteractiveApprovals    CapabilityStatus `json:"interactive_approvals"`
	DistinctToolFailureHook CapabilityStatus `json:"distinct_tool_failure_hook"`
	PerStepTokenUsage       CapabilityStatus `json:"per_step_token_usage"`
	ActualBilledCost        CapabilityStatus `json:"actual_billed_cost"`
	ListEquivalentCost      CapabilityStatus `json:"list_equivalent_cost"`
	QuotaWindowsPush        CapabilityStatus `json:"quota_windows_push"`
	QuotaWindowsOnDemand    CapabilityStatus `json:"quota_windows_on_demand"`
	NativeSandboxReported   CapabilityStatus `json:"native_sandbox_reported"`
}

// ClaudeCodeObservedManifest reflects strictly verified capabilities; untested items stay untested.
func ClaudeCodeObservedManifest(version string) CapabilityManifest {
	return CapabilityManifest{
		Provider:                "claude-code",
		Version:                 version,
		StreamingEvents:         CapSupported,
		InProcessTurnInterrupt:  CapUnsupported,
		ProcessSignalTerminate:  CapSupported,
		SessionResume:           CapSupported, // Verified empirically (--resume <session_id>)
		InteractiveApprovals:    CapUntested,  // PreToolUse exit 2 policy block verified; live human prompt untested
		DistinctToolFailureHook: CapSupported, // Verified empirically (PostToolUseFailure)
		PerStepTokenUsage:       CapSupported,
		ActualBilledCost:        CapUnavailable,
		ListEquivalentCost:      CapSupported,
		QuotaWindowsPush:        CapSupported,
		QuotaWindowsOnDemand:    CapUnsupported,
		NativeSandboxReported:   CapSupported,
	}
}

// CodexObservedManifest reflects strictly verified capabilities; untested items stay untested.
func CodexObservedManifest(version string) CapabilityManifest {
	return CapabilityManifest{
		Provider:                "codex",
		Version:                 version,
		StreamingEvents:         CapSupported,
		InProcessTurnInterrupt:  CapSupported, // Verified empirically (turn/interrupt -> turn/completed status=interrupted)
		ProcessSignalTerminate:  CapSupported,
		SessionResume:           CapSupported, // Verified empirically (thread/resume across app-server restart)
		InteractiveApprovals:    CapUntested,  // Schema verified; live requestApproval round-trip not yet exercised
		DistinctToolFailureHook: CapSupported,
		PerStepTokenUsage:       CapSupported,
		ActualBilledCost:        CapUnavailable,
		ListEquivalentCost:      CapUnsupported,
		QuotaWindowsPush:        CapSupported,
		QuotaWindowsOnDemand:    CapSupported,
		NativeSandboxReported:   CapSupported,
	}
}

// UsageScope tracks the exact accounting granularity of a usage snapshot.
type UsageScope string

const (
	UsageScopeMessage UsageScope = "message"
	UsageScopeTurn    UsageScope = "turn"
	UsageScopeModel   UsageScope = "model"
	UsageScopeSession UsageScope = "session"
)

// AccountingMode preserves provider-specific token reporting semantics.
type AccountingMode string

const (
	AccountingPerMessageDeduped  AccountingMode = "per_message_deduped"
	AccountingCumulativeAndDelta AccountingMode = "cumulative_and_delta"
	AccountingTurnSummary        AccountingMode = "turn_summary"
)

// CostBasis distinguishes confirmed billing from API-equivalent estimates or unavailable cost.
type CostBasis string

const (
	CostBasisActualBilled   CostBasis = "actual_billed"
	CostBasisListEquivalent CostBasis = "list_equivalent"
	CostBasisEstimatedLocal CostBasis = "estimated_local"
	CostBasisUnavailable    CostBasis = "unavailable"
)

// BillingStatus explicitly separates provider-reported estimates from confirmed billing.
type BillingStatus string

const (
	BillingConfirmed           BillingStatus = "confirmed_billed"
	BillingProviderReportedEst BillingStatus = "provider_reported_estimate"
	BillingUnavailable         BillingStatus = "unavailable"
)

// TokenCounts uses nullable pointers so unavailable fields remain NULL rather than fabricated zeros.
type TokenCounts struct {
	Total       *int64 `json:"total,omitempty"`
	Input       *int64 `json:"input,omitempty"`
	CachedInput *int64 `json:"cached_input,omitempty"`
	CacheWrite  *int64 `json:"cache_write,omitempty"`
	Output      *int64 `json:"output,omitempty"`
	Reasoning   *int64 `json:"reasoning,omitempty"`
}

// UsagePayload captures normalized usage metrics without collapsing provider semantics.
type UsagePayload struct {
	DedupKey            string         `json:"dedup_key"`
	Model               string         `json:"model,omitempty"`
	UsageScope          UsageScope     `json:"usage_scope"`
	AccountingMode      AccountingMode `json:"accounting_mode"`
	ProviderMessageID   string         `json:"provider_message_id,omitempty"`
	StepTokens          *TokenCounts   `json:"step_tokens,omitempty"`
	CumulativeTokens    *TokenCounts   `json:"cumulative_tokens,omitempty"`
	ContextWindowTokens *int64         `json:"context_window_tokens,omitempty"`
	CostUSD             *float64       `json:"cost_usd,omitempty"`
	CostBasis           CostBasis      `json:"cost_basis"`
	BillingStatus       BillingStatus  `json:"billing_status"`
}

// QuotaWindow captures one normalized rolling rate-limit window.
type QuotaWindow struct {
	Bucket          string   `json:"bucket"`           // e.g. "codex", "default"
	WindowID        string   `json:"window_id"`        // e.g. "five_hour", "seven_day", "primary", "secondary"
	DurationSeconds *int64   `json:"duration_seconds"` // nullable if provider omits duration
	UtilizationPct  *float64 `json:"utilization_pct"`  // normalized 0.0..100.0, nullable if unavailable
	ResetsAtUTC     *string  `json:"resets_at_utc"`    // RFC3339 UTC, nullable if unavailable
	Status          *string  `json:"status"`           // e.g. "allowed", "allowed_warning"
}

// QuotaPayload captures normalized subscription rate-limit snapshots tied to an opaque profile ID.
type QuotaPayload struct {
	AccountProfileID string        `json:"account_profile_id"`
	PlanType         *string       `json:"plan_type,omitempty"`
	Source           string        `json:"source"`
	OverageEnabled   *bool         `json:"overage_enabled,omitempty"`
	IsUsingOverage   *bool         `json:"is_using_overage,omitempty"`
	Windows          []QuotaWindow `json:"windows"`
}

// ToolStatus enumerates tool execution states.
type ToolStatus string

const (
	ToolStatusRequested ToolStatus = "requested"
	ToolStatusRunning   ToolStatus = "running"
	ToolStatusSucceeded ToolStatus = "succeeded"
	ToolStatusFailed    ToolStatus = "failed"
	ToolStatusDenied    ToolStatus = "denied"
	ToolStatusCancelled ToolStatus = "cancelled"
	ToolStatusUnknown   ToolStatus = "unknown"
)

func (s ToolStatus) IsTerminal() bool {
	switch s {
	case ToolStatusSucceeded, ToolStatusFailed, ToolStatusDenied, ToolStatusCancelled:
		return true
	default:
		return false
	}
}

// IsSettled reports whether the tool is no longer considered in flight. "unknown" is settled but not
// terminal: we stopped waiting for a result without learning what it was.
func (s ToolStatus) IsSettled() bool { return s.IsTerminal() || s == ToolStatusUnknown }

// SideEffectsUncertain marks tools that may have partially or fully executed without a known result.
const SideEffectsUncertain = "uncertain"

// ToolPayload holds allowlisted tool metadata (never raw file contents or raw stdout).
type ToolPayload struct {
	ToolName        string     `json:"tool_name"`
	Category        string     `json:"category"` // shell | file_read | file_write | mcp | other
	Summary         string     `json:"summary"`
	Fingerprint     string     `json:"fingerprint,omitempty"`
	Status          ToolStatus `json:"status"`
	ExitCode        *int       `json:"exit_code,omitempty"`
	DurationMS      *int64     `json:"duration_ms,omitempty"`      // running only
	ApprovalWaitMS  *int64     `json:"approval_wait_ms,omitempty"` // from asking a person to the decision
	WorkspaceBefore *string    `json:"workspace_hash_before,omitempty"`
	WorkspaceAfter  *string    `json:"workspace_hash_after,omitempty"`
}

// NormalizedEvent is the immutable v1 envelope persisted in SQLite.
type NormalizedEvent struct {
	SchemaVersion string    `json:"schema_version"`
	EventID       string    `json:"event_id"`
	DedupKey      string    `json:"dedup_key"`
	OccurredAtUTC time.Time `json:"occurred_at_utc"`
	IngestedAtUTC time.Time `json:"ingested_at_utc"`

	// Supervisor-generated IDs
	SupervisorSessionID string `json:"supervisor_session_id"`
	SupervisorTurnID    string `json:"supervisor_turn_id,omitempty"`
	SupervisorToolID    string `json:"supervisor_tool_id,omitempty"`

	// Provider-native IDs (strictly separated from supervisor IDs)
	Provider           string `json:"provider"`
	ProviderVersion    string `json:"provider_version,omitempty"`
	AccountProfileID   string `json:"account_profile_id,omitempty"`
	ProviderSessionID  string `json:"provider_session_id,omitempty"`
	ProviderTurnID     string `json:"provider_turn_id,omitempty"`
	ProviderToolCallID string `json:"provider_tool_call_id,omitempty"`
	ProviderEventID    string `json:"provider_event_id,omitempty"`

	// Workspace attribution
	RepoID       string `json:"repo_id,omitempty"`
	WorktreePath string `json:"worktree_path,omitempty"`
	Branch       string `json:"branch,omitempty"`

	// Epistemic & channel tagging
	Channel    Channel    `json:"channel"`
	Provenance Provenance `json:"provenance"`
	EventType  EventType  `json:"event_type"`
	Redacted   bool       `json:"redacted"`

	// Typed optional payloads (allowlisted only)
	Payload      map[string]any `json:"payload"`
	ProviderMeta map[string]any `json:"provider_meta,omitempty"`

	// Optional typed helpers populated by mappers for clean transactional materialization
	Usage *UsagePayload `json:"-"`
	Quota *QuotaPayload `json:"-"`
	Tool  *ToolPayload  `json:"-"`
}
