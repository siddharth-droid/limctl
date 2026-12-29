// Package approval decides provider requests that ask the supervisor to authorize an action.
//
// The default is to decline. Nothing here inspects command text to judge whether it is safe: shell
// strings cannot be classified reliably, so the only way to approve is an explicit human grant for
// one exact request.
package approval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// Request is one provider request for authorization. Params is the full, unredacted request and must
// only be shown to the approver, never persisted or logged.
type Request struct {
	SupervisorSessionID string
	Provider            string
	Key                 string // unique per provider process and request; used for deduplication
	Method              string
	ActionType          string // see ActionUnknown etc.
	Approvable          bool   // false: the supervisor does not support approving this type at all
	ProviderSessionID   string
	ProviderTurnID      string
	ItemID              string
	ApprovalID          string
	Params              map[string]any
	Digest              string // binds a Grant to exactly this request
	// Context is transient detail the request refers to but does not contain, such as the diff of a
	// proposed file change. It is part of the digest and is never persisted.
	Context map[string]any
	// Unrepresentable says why a person could not be shown the full scope. Non-empty means decline.
	Unrepresentable string
	// Forbidden says why nobody may approve this request. Non-empty means decline.
	Forbidden string
	// Recheck, if set, runs after a person approved and before the provider is told. It says what is no longer
	// as it was when they were asked; anything but "" means decline.
	Recheck func() string
}

const (
	ActionCommand     = "command"
	ActionFileChange  = "file_change"
	ActionPermissions = "permissions"
	ActionUserInput   = "user_input"
	ActionUnknown     = "unknown"
)

// Grant is an explicit human approval of one exact request.
type Grant struct {
	RequestDigest string
	ApprovedBy    schema.ApprovalDecider
}

// Authorizer asks a human. It returns nil to decline. It must respect ctx cancellation.
type Authorizer interface {
	Authorize(ctx context.Context, req Request) (*Grant, error)
}

// Decision is the outcome. The zero value declines.
type Decision struct {
	Allow     bool
	DecidedBy schema.ApprovalDecider
	Reason    string
}

// Digest identifies a request by session, method and complete parameters.
func Digest(sessionID, key, method string, params, reqContext map[string]any) (string, error) {
	b, err := json.Marshal([]any{sessionID, key, method, params, reqContext}) // map keys are sorted
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func decide(ctx context.Context, auth Authorizer, req Request) Decision {
	decline := func(by schema.ApprovalDecider, reason string) Decision {
		return Decision{DecidedBy: by, Reason: reason}
	}
	switch {
	case req.ActionType == ActionUnknown:
		return decline(schema.DeciderPolicy, "unknown_request_type")
	case !req.Approvable:
		return decline(schema.DeciderPolicy, "unsupported_request_type")
	case req.Unrepresentable != "":
		return decline(schema.DeciderPolicy, "scope_not_representable")
	case req.Forbidden != "":
		return decline(schema.DeciderPolicy, "forbidden_change")
	case auth == nil:
		return decline(schema.DeciderPolicy, "no_authorizer")
	}
	grant, err := auth.Authorize(ctx, req)
	switch {
	case ctx.Err() != nil:
		return decline(schema.DeciderPolicy, "authorization_timed_out")
	case err != nil:
		return decline(schema.DeciderPolicy, "authorizer_error")
	case grant == nil:
		return decline(schema.DeciderHuman, "declined_by_human")
	case grant.ApprovedBy != schema.DeciderHuman:
		return decline(schema.DeciderPolicy, "grant_not_from_human")
	case req.Digest == "" || grant.RequestDigest != req.Digest:
		return decline(schema.DeciderPolicy, "grant_does_not_match_request")
	case req.Recheck != nil && req.Recheck() != "":
		return decline(schema.DeciderPolicy, "changed_since_request")
	}
	return Decision{Allow: true, DecidedBy: schema.DeciderHuman, Reason: "explicit_grant"}
}

// Resolve decides req and records both the request and the decision. An approval that cannot be
// recorded is turned into a decline, so there is never an unaudited approval.
func Resolve(ctx context.Context, st *store.SQLiteStore, auth Authorizer, req Request) (Decision, error) {
	reqErr := record(st, req, schema.EventApprovalRequested, nil)
	d := Decision{DecidedBy: schema.DeciderPolicy, Reason: "audit_unavailable"}
	if reqErr == nil {
		d = decide(ctx, auth, req)
	}
	if err := record(st, req, schema.EventApprovalDecided, &d); err != nil {
		return Decision{DecidedBy: schema.DeciderPolicy, Reason: "audit_unavailable"}, err
	}
	return d, reqErr
}

// record persists metadata only: no command, path, reason text or parameter digest (a digest of a
// short command could be guessed).
func record(st *store.SQLiteStore, req Request, typ schema.EventType, d *Decision) error {
	payload := map[string]any{
		"approval_id": redact.TruncateSummary(req.ApprovalID, 80),
		"action_type": req.ActionType,
		"method":      redact.TruncateSummary(req.Method, 80),
	}
	channel := schema.ChannelJSONRPC
	if d != nil {
		channel = schema.ChannelSupervisor
		payload["decision"] = "deny"
		if d.Allow {
			payload["decision"] = "allow"
		}
		payload["decided_by"] = string(d.DecidedBy)
		payload["reason"] = d.Reason
	}
	// Not the caller's ctx: a timed-out request must still leave an audit record.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("approval:%s:%s:%s", req.SupervisorSessionID, req.Key, typ),
		SupervisorSessionID: req.SupervisorSessionID,
		Provider:            req.Provider,
		ProviderSessionID:   req.ProviderSessionID,
		ProviderTurnID:      req.ProviderTurnID,
		ProviderToolCallID:  req.ItemID,
		Channel:             channel,
		Provenance:          schema.ProvenanceObserved,
		EventType:           typ,
		Payload:             payload,
	})
	if err == nil && res.Duplicate {
		return fmt.Errorf("duplicate approval request key")
	}
	return err
}

// CloseUndecided records a denial for requests a previous supervisor never decided. Their provider
// connection is gone, so they can no longer be approved.
func CloseUndecided(ctx context.Context, st *store.SQLiteStore) (int, error) {
	open, err := st.ListUndecidedApprovals(ctx)
	if err != nil {
		return 0, err
	}
	for _, u := range open {
		var p map[string]any
		if err := json.Unmarshal([]byte(u.PayloadJSON), &p); err != nil {
			p = map[string]any{}
		}
		p["decision"], p["decided_by"], p["reason"] = "deny", string(schema.DeciderPolicy), "supervisor_restarted"
		if _, err := st.IngestEvent(ctx, schema.NormalizedEvent{
			DedupKey:            strings.TrimSuffix(u.RequestDedupKey, string(schema.EventApprovalRequested)) + string(schema.EventApprovalDecided),
			SupervisorSessionID: u.SessionID, SupervisorTurnID: u.TurnID, SupervisorToolID: u.ToolID, Provider: u.Provider,
			Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceInferred,
			EventType: schema.EventApprovalDecided, Payload: p,
		}); err != nil {
			return 0, err
		}
	}
	return len(open), nil
}
