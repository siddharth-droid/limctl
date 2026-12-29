package schema

import "fmt"

// SessionState represents the 11-state supervisor session lifecycle.
type SessionState string

const (
	SessionCreated          SessionState = "created"
	SessionStarting         SessionState = "starting"
	SessionRunning          SessionState = "running"
	SessionAwaitingInput    SessionState = "awaiting_input"
	SessionAwaitingApproval SessionState = "awaiting_approval"
	SessionInterrupted      SessionState = "interrupted"
	SessionCompleted        SessionState = "completed"
	SessionFailed           SessionState = "failed"
	SessionCancelled        SessionState = "cancelled"
	SessionDetached         SessionState = "detached"
	SessionUnknown          SessionState = "unknown"
)

// TaskOutcome separates overall task completion from process exit code and session lifecycle.
type TaskOutcome string

const (
	TaskOutcomePending   TaskOutcome = "pending"
	TaskOutcomeCompleted TaskOutcome = "completed"
	TaskOutcomeFailed    TaskOutcome = "failed"
	TaskOutcomeCancelled TaskOutcome = "cancelled"
	TaskOutcomeUncertain TaskOutcome = "uncertain"
	TaskOutcomeUnknown   TaskOutcome = "unknown"
)

// TurnState represents the 7-state per-turn lifecycle.
type TurnState string

const (
	TurnPending          TurnState = "pending"
	TurnRunning          TurnState = "running"
	TurnAwaitingApproval TurnState = "awaiting_approval"
	TurnInterrupted      TurnState = "interrupted"
	TurnCompleted        TurnState = "completed"
	TurnFailed           TurnState = "failed"
	TurnCancelled        TurnState = "cancelled"
)

// TurnOutcome explicitly tracks individual turn outcome, including crash uncertainty.
type TurnOutcome string

const (
	TurnOutcomePending     TurnOutcome = "pending"
	TurnOutcomeCompleted   TurnOutcome = "completed"
	TurnOutcomeFailed      TurnOutcome = "failed"
	TurnOutcomeInterrupted TurnOutcome = "interrupted"
	TurnOutcomeCancelled   TurnOutcome = "cancelled"
	TurnOutcomeUncertain   TurnOutcome = "uncertain"
	TurnOutcomeUnknown     TurnOutcome = "unknown"
)

func (s SessionState) IsValid() bool {
	switch s {
	case SessionCreated, SessionStarting, SessionRunning, SessionAwaitingInput,
		SessionAwaitingApproval, SessionInterrupted, SessionCompleted,
		SessionFailed, SessionCancelled, SessionDetached, SessionUnknown:
		return true
	default:
		return false
	}
}

func (s SessionState) IsTerminal() bool {
	switch s {
	case SessionCompleted, SessionFailed, SessionCancelled:
		return true
	default:
		return false
	}
}

func (s TurnState) IsValid() bool {
	switch s {
	case TurnPending, TurnRunning, TurnAwaitingApproval, TurnInterrupted,
		TurnCompleted, TurnFailed, TurnCancelled:
		return true
	default:
		return false
	}
}

func (s TurnState) IsTerminal() bool {
	switch s {
	case TurnCompleted, TurnFailed, TurnCancelled:
		return true
	default:
		return false
	}
}

var allowedSessionTransitions = map[SessionState]map[SessionState]bool{
	SessionCreated: {
		SessionStarting:  true,
		SessionRunning:   true,
		SessionFailed:    true,
		SessionCancelled: true,
		SessionUnknown:   true,
	},
	SessionStarting: {
		SessionRunning:   true,
		SessionFailed:    true,
		SessionCancelled: true,
		SessionDetached:  true,
		SessionUnknown:   true,
	},
	SessionRunning: {
		SessionAwaitingApproval: true,
		SessionAwaitingInput:    true,
		SessionInterrupted:      true,
		SessionCompleted:        true,
		SessionFailed:           true,
		SessionCancelled:        true,
		SessionDetached:         true,
		SessionUnknown:          true,
	},
	SessionAwaitingApproval: {
		SessionRunning:     true,
		SessionInterrupted: true,
		SessionCancelled:   true,
		SessionFailed:      true,
		SessionDetached:    true,
		SessionUnknown:     true,
	},
	SessionAwaitingInput: {
		SessionRunning:   true,
		SessionCompleted: true,
		SessionCancelled: true,
		SessionFailed:    true,
		SessionDetached:  true,
		SessionUnknown:   true,
	},
	SessionInterrupted: {
		SessionRunning:   true,
		SessionCompleted: true,
		SessionCancelled: true,
		SessionFailed:    true,
		SessionUnknown:   true,
	},
	SessionDetached: {
		SessionRunning:   true,
		SessionCompleted: true,
		SessionFailed:    true,
		SessionCancelled: true,
		SessionUnknown:   true,
	},
	SessionUnknown: {
		SessionCompleted: true,
		SessionFailed:    true,
		SessionCancelled: true,
	},
	// Terminal states intentionally have no outgoing transitions.
	SessionCompleted: {},
	SessionFailed:    {},
	SessionCancelled: {},
}

// ValidateSessionTransition enforces monotonic lifecycle progression and blocks silent regression.
func ValidateSessionTransition(from, to SessionState) error {
	if !from.IsValid() {
		return fmt.Errorf("invalid source session state %q", from)
	}
	if !to.IsValid() {
		return fmt.Errorf("invalid target session state %q", to)
	}
	if from == to {
		return nil
	}
	if from.IsTerminal() {
		return fmt.Errorf("cannot transition terminal session state %q -> %q", from, to)
	}
	if !allowedSessionTransitions[from][to] {
		return fmt.Errorf("invalid session transition %q -> %q", from, to)
	}
	return nil
}

// IsActive reports whether the state describes work in progress.
func (s SessionState) IsActive() bool {
	return s == SessionCreated || s == SessionStarting || s == SessionRunning || s == SessionAwaitingApproval
}

// CanResume reports whether an explicit resume may start a new run from this state. The caller must
// separately ensure that no process from an earlier run is still alive.
func (s SessionState) CanResume() bool {
	return s.IsTerminal() || s == SessionAwaitingInput || s == SessionInterrupted || s == SessionUnknown
}

var allowedTurnTransitions = map[TurnState]map[TurnState]bool{
	TurnPending: {
		TurnRunning:   true,
		TurnFailed:    true,
		TurnCancelled: true,
	},
	TurnRunning: {
		TurnAwaitingApproval: true,
		TurnInterrupted:      true,
		TurnCompleted:        true,
		TurnFailed:           true,
		TurnCancelled:        true,
	},
	TurnAwaitingApproval: {
		TurnRunning:     true,
		TurnInterrupted: true,
		TurnFailed:      true,
		TurnCancelled:   true,
	},
	TurnInterrupted: {
		TurnCompleted: true,
		TurnFailed:    true,
		TurnCancelled: true,
	},
	TurnCompleted: {},
	TurnFailed:    {},
	TurnCancelled: {},
}

// ValidateTurnTransition enforces monotonic per-turn progression and prevents late-event regression.
func ValidateTurnTransition(from, to TurnState) error {
	if !from.IsValid() {
		return fmt.Errorf("invalid source turn state %q", from)
	}
	if !to.IsValid() {
		return fmt.Errorf("invalid target turn state %q", to)
	}
	if from == to {
		return nil
	}
	if from.IsTerminal() {
		return fmt.Errorf("cannot transition terminal turn state %q -> %q", from, to)
	}
	if !allowedTurnTransitions[from][to] {
		return fmt.Errorf("invalid turn transition %q -> %q", from, to)
	}
	return nil
}
