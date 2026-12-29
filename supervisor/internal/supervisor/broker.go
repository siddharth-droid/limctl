package supervisor

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"

	"agent-supervisor/internal/approval"
	"agent-supervisor/internal/schema"
)

var (
	ErrApprovalGone     = errors.New("this approval request is no longer pending")
	ErrApprovalMismatch = errors.New("the decision does not match the pending request")
	ErrApprovalTooSoon  = errors.New("that request had only just been opened; read it, then approve it")
	ErrApprovalNoReview = errors.New("open this request's review again, then approve it there")
)

// PendingApproval is a request waiting for a person. It exists only in memory.
type PendingApproval struct {
	ID          string        `json:"id"`
	SessionID   string        `json:"session_id"`
	Provider    string        `json:"provider"`
	Digest      string        `json:"digest"`
	RequestedAt time.Time     `json:"requested_at"`
	ExpiresAt   time.Time     `json:"expires_at"`
	Scope       approval.View `json:"scope"`

	decision chan bool
	// confirm is the secret handed out by the latest review of this request, and reviewedAt its time.
	confirm    string
	reviewedAt time.Time
}

// broker connects provider approval requests to people. A decision is accepted once, for the exact
// request that was shown. Anything else ends in a decline.
type broker struct {
	mu      sync.Mutex
	pending map[string]*PendingApproval
	changed func()
	// review is how long a review must have been open before it can approve. It only backs up the review
	// step itself, against a double click that goes through both. Declining is always possible.
	review time.Duration
}

func newBroker(changed func(), review time.Duration) *broker {
	return &broker{pending: map[string]*PendingApproval{}, changed: changed, review: review}
}

// Authorize implements approval.Authorizer.
func (b *broker) Authorize(ctx context.Context, req approval.Request) (*approval.Grant, error) {
	view, err := approval.Describe(req)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	p := &PendingApproval{
		ID: hex.EncodeToString(raw), SessionID: req.SupervisorSessionID, Provider: req.Provider, Digest: req.Digest,
		RequestedAt: now, ExpiresAt: now, Scope: view, decision: make(chan bool, 1),
	}
	if d, ok := ctx.Deadline(); ok {
		p.ExpiresAt = d.UTC()
	}
	b.mu.Lock()
	b.pending[p.ID] = p
	b.mu.Unlock()
	b.changed()
	defer func() {
		b.mu.Lock()
		delete(b.pending, p.ID)
		b.mu.Unlock()
		b.changed()
	}()

	select {
	case approved := <-p.decision:
		if !approved {
			return nil, nil
		}
		return &approval.Grant{RequestDigest: p.Digest, ApprovedBy: schema.DeciderHuman}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// find returns the pending request that id and digest both name. The caller holds the lock.
func (b *broker) find(id, digest string) (*PendingApproval, error) {
	p, ok := b.pending[id]
	if !ok || !time.Now().Before(p.ExpiresAt) {
		return nil, ErrApprovalGone
	}
	if digest == "" || digest != p.Digest {
		return nil, ErrApprovalMismatch
	}
	return p, nil
}

// Review starts a deliberate review of one request and returns the confirmation that approving it needs.
// The confirmation is random and belongs to this request alone, so nothing left over from another request
// can approve it. A newer review replaces it.
func (b *broker) Review(id, digest string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p, err := b.find(id, digest)
	if err != nil {
		return "", err
	}
	p.confirm, p.reviewedAt = hex.EncodeToString(raw), time.Now()
	return p.confirm, nil
}

// Decide records a person's choice. The digest proves which request they were shown, and approving also
// needs the confirmation from that request's latest review.
func (b *broker) Decide(id, digest, confirm string, approve bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, err := b.find(id, digest)
	if err != nil {
		return err
	}
	if approve {
		if p.confirm == "" || subtle.ConstantTimeCompare([]byte(confirm), []byte(p.confirm)) != 1 {
			return ErrApprovalNoReview // still pending
		}
		if time.Since(p.reviewedAt) < b.review {
			return ErrApprovalTooSoon // still pending
		}
	}
	delete(b.pending, id) // exactly once
	p.decision <- approve
	return nil
}

func (b *broker) List() []PendingApproval {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]PendingApproval, 0, len(b.pending))
	for _, p := range b.pending {
		out = append(out, PendingApproval{ID: p.ID, SessionID: p.SessionID, Provider: p.Provider, Digest: p.Digest, RequestedAt: p.RequestedAt, ExpiresAt: p.ExpiresAt, Scope: p.Scope})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestedAt.Before(out[j].RequestedAt) })
	return out
}
