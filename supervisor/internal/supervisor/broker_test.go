package supervisor

import (
	"context"
	"errors"
	"testing"
	"time"

	"agent-supervisor/internal/approval"
)

func TestBrokerAcceptsOneDecisionEvenBeforeItIsCollected(t *testing.T) {
	b := newBroker(func() {}, 0)
	// No goroutine is receiving, so only the broker itself can prevent a second decision.
	p := &PendingApproval{ID: "a", Digest: "d", ExpiresAt: time.Now().Add(time.Minute), decision: make(chan bool, 2)}
	b.pending["a"] = p
	if err := b.Decide("a", "other", "", true); !errors.Is(err, ErrApprovalMismatch) {
		t.Fatalf("wrong digest: %v", err)
	}
	if err := b.Decide("a", "d", "", false); err != nil {
		t.Fatal(err)
	}
	if err := b.Decide("a", "d", "", true); !errors.Is(err, ErrApprovalGone) {
		t.Fatalf("second decision: %v", err)
	}
	if len(p.decision) != 1 || <-p.decision {
		t.Fatal("the first decision must stand")
	}
	b.pending["old"] = &PendingApproval{ID: "old", Digest: "d", ExpiresAt: time.Now().Add(-time.Second), decision: make(chan bool, 1)}
	if err := b.Decide("old", "d", "", true); !errors.Is(err, ErrApprovalGone) {
		t.Fatalf("expired request: %v", err)
	}
}

func TestBrokerForgetsWithdrawnRequests(t *testing.T) {
	b := newBroker(func() {}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		g, err := b.Authorize(ctx, approval.Request{ActionType: approval.ActionCommand, Digest: "d", Params: map[string]any{"command": "ls", "cwd": "/w"}})
		if g != nil {
			err = errors.New("granted")
		}
		done <- err
	}()
	for len(b.List()) == 0 {
		time.Sleep(time.Millisecond)
	}
	id := b.List()[0].ID
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := b.Decide(id, "d", "", true); !errors.Is(err, ErrApprovalGone) {
		t.Fatal(err)
	}
}

func TestApprovingNeedsItsOwnReview(t *testing.T) {
	b := newBroker(func() {}, 150*time.Millisecond)
	add := func(id, digest string, life time.Duration) *PendingApproval {
		p := &PendingApproval{ID: id, Digest: digest, ExpiresAt: time.Now().Add(life), decision: make(chan bool, 1)}
		b.pending[id] = p
		return p
	}
	review := func(id, digest string) string {
		t.Helper()
		c, err := b.Review(id, digest)
		if err != nil || c == "" {
			t.Fatalf("review %s: %q %v", id, c, err)
		}
		return c
	}
	refused := func(what string, p *PendingApproval, confirm string, want error) {
		t.Helper()
		if err := b.Decide(p.ID, p.Digest, confirm, true); !errors.Is(err, want) || len(p.decision) != 0 {
			t.Fatalf("%s: %v", what, err)
		}
	}
	p, q := add("a", "d", time.Minute), add("b", "d", time.Minute) // identical requests are still two requests
	refused("no review", p, "", ErrApprovalNoReview)
	if _, err := b.Review("a", "other"); !errors.Is(err, ErrApprovalMismatch) {
		t.Fatalf("review of other content: %v", err)
	}
	old := review("a", "d")
	refused("a double click through the review", p, old, ErrApprovalTooSoon)
	now := review("a", "d")
	time.Sleep(170 * time.Millisecond)
	refused("a replaced review", p, old, ErrApprovalNoReview)
	refused("another request's review", q, now, ErrApprovalNoReview)
	other := review("b", "d")
	refused("another request's review, once both are open", p, other, ErrApprovalNoReview)
	if err := b.Decide("a", "d", now, true); err != nil || !<-p.decision {
		t.Fatalf("after reading: %v", err)
	}
	refused("the same confirmation again", p, now, ErrApprovalGone)

	if err := b.Decide("b", "d", "", false); err != nil || <-q.decision {
		t.Fatalf("declining must be immediate and need no review: %v", err)
	}

	p = add("c", "d", 200*time.Millisecond)
	now = review("c", "d")
	time.Sleep(220 * time.Millisecond)
	refused("expired while its review was open", p, now, ErrApprovalGone)
	if _, err := b.Review("c", "d"); !errors.Is(err, ErrApprovalGone) {
		t.Fatalf("review of an expired request: %v", err)
	}
}
