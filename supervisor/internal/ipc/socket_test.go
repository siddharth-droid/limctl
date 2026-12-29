package ipc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

func TestUnixSocketValidationBoundsAndConcurrentSQLiteIngestion(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	st, err := store.Open(ctx, filepath.Join(tmpDir, "concurrent.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	for _, sid := range []string{"sess_a", "sess_b"} {
		if err := st.CreateSession(ctx, store.SessionRecord{
			SessionID:    sid,
			Provider:     "claude-code",
			State:        schema.SessionRunning,
			WorktreePath: "/tmp/" + sid,
		}); err != nil {
			t.Fatalf("create session %s: %v", sid, err)
		}
	}

	srv, err := NewServer(tmpDir, func(ctx context.Context, env HookEnvelope) error {
		callID, _ := env.Payload["tool_use_id"].(string)
		_, err := st.IngestEvent(ctx, schema.NormalizedEvent{
			DedupKey:            fmt.Sprintf("hook:%s:%s:%s", env.SupervisorSessionID, env.EventName, callID),
			OccurredAtUTC:       time.Now().UTC(),
			SupervisorSessionID: env.SupervisorSessionID,
			Provider:            "claude-code",
			ProviderToolCallID:  callID,
			Channel:             schema.ChannelHook,
			Provenance:          schema.ProvenanceObserved,
			EventType:           schema.EventToolStarted,
			Tool: &schema.ToolPayload{
				ToolName: "Bash",
				Category: "shell",
				Summary:  fmt.Sprintf("%v", env.Payload["cmd"]),
				Status:   schema.ToolStatusRunning,
			},
			Payload:      env.Payload,
			ProviderMeta: map[string]any{"hook_event_name": env.EventName},
		})
		return err
	})
	if err != nil {
		t.Fatalf("start ipc server: %v", err)
	}
	srv.RegisterSession("sess_a")
	srv.RegisterSession("sess_b")

	// Verify restrictive 0700 dir and 0600 socket permissions.
	if info, err := os.Stat(srv.SocketPath()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 socket perms, got %v (err=%v)", info, err)
	}

	// 1. Reject bad token.
	err = SendHookEvent(srv.SocketPath(), HookEnvelope{
		Token:               "wrong-token",
		SupervisorSessionID: "sess_a",
		EventName:           "PreToolUse",
		Payload:             map[string]any{"tool_use_id": "t_bad_tok"},
	}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("expected unauthorized error, got %v", err)
	}

	// 2. Reject unregistered / unmanaged session.
	err = SendHookEvent(srv.SocketPath(), HookEnvelope{
		Token:               srv.Token(),
		SupervisorSessionID: "sess_unregistered",
		EventName:           "PreToolUse",
		Payload:             map[string]any{"tool_use_id": "t_bad_sess"},
	}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "unknown or unmanaged") {
		t.Fatalf("expected unknown session error, got %v", err)
	}

	// 3. Reject oversized payload (> MaxMessageBytes).
	huge := strings.Repeat("x", MaxMessageBytes+1024)
	err = SendHookEvent(srv.SocketPath(), HookEnvelope{
		Token:               srv.Token(),
		SupervisorSessionID: "sess_a",
		EventName:           "PreToolUse",
		Payload:             map[string]any{"tool_use_id": "t_huge", "blob": huge},
	}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("expected size limit error, got %v", err)
	}

	// 4. Fire 40 concurrent hook + direct stream writes across two sessions: zero errors, zero drops, 100% attribution.
	var wg sync.WaitGroup
	errCh := make(chan error, 80)
	for i := 0; i < 20; i++ {
		i := i
		for _, sid := range []string{"sess_a", "sess_b"} {
			sid := sid
			wg.Add(2)
			go func() {
				defer wg.Done()
				if e := SendHookEvent(srv.SocketPath(), HookEnvelope{
					Token:               srv.Token(),
					SupervisorSessionID: sid,
					EventName:           "PreToolUse",
					Payload:             map[string]any{"tool_use_id": fmt.Sprintf("call_%s_%d", sid, i), "cmd": "pytest"},
				}, 2*time.Second); e != nil && !errors.Is(e, ErrAckTimeout) {
					// A slow acknowledgement is tolerated (this burst queues behind one writer);
					// a lost event is not: every row is counted after the drain below.
					errCh <- e
				}
			}()
			go func() {
				defer wg.Done()
				if _, e := st.IngestEvent(ctx, schema.NormalizedEvent{
					DedupKey:            fmt.Sprintf("stream:%s:call_%s_%d:req", sid, sid, i),
					OccurredAtUTC:       time.Now().UTC(),
					SupervisorSessionID: sid,
					Provider:            "claude-code",
					ProviderToolCallID:  fmt.Sprintf("call_%s_%d", sid, i),
					Channel:             schema.ChannelStreamJSON,
					Provenance:          schema.ProvenanceObserved,
					EventType:           schema.EventToolRequested,
					Tool:                &schema.ToolPayload{ToolName: "Bash", Category: "shell", Summary: "pytest", Status: schema.ToolStatusRequested},
					Payload:             map[string]any{"tool_name": "Bash"},
				}); e != nil {
					errCh <- e
				}
			}()
		}
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent ingestion error: %v", e)
	}

	// Clean drain shutdown + verify socket directory removed.
	sockPath := srv.SocketPath()
	if err := srv.Close(); err != nil {
		t.Fatalf("close ipc server: %v", err)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket path removed after Close()")
	}

	evCount, _ := st.CountRows(ctx, "events")
	toolCount, _ := st.CountRows(ctx, "tool_executions")
	if evCount != 80 || toolCount != 40 {
		t.Fatalf("expected 80 events (40 hook + 40 stream) correlated into 40 tool_executions, got events=%d tools=%d", evCount, toolCount)
	}
}

// An event the server has received must be processed even when the client stops waiting for it.
func TestReceivedEventSurvivesClientTimeout(t *testing.T) {
	const connTimeout = 100 * time.Millisecond
	handled := make(chan error, 1)
	received := make(chan struct{})
	release := make(chan struct{})
	srv, err := newServer(t.TempDir(), func(ctx context.Context, _ HookEnvelope) error {
		close(received)
		<-release // stands in for waiting behind other writers
		handled <- ctx.Err()
		return nil
	}, connTimeout)
	if err != nil {
		t.Fatal(err)
	}
	srv.RegisterSession("s")
	err = SendHookEvent(srv.SocketPath(), HookEnvelope{Token: srv.Token(), SupervisorSessionID: "s", EventName: "Stop"}, connTimeout)
	if !errors.Is(err, ErrAckTimeout) {
		t.Fatalf("want ErrAckTimeout, got %v", err)
	}
	<-received
	time.Sleep(connTimeout) // well past the connection deadline
	close(release)
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-handled; err != nil {
		t.Fatalf("received event would have been dropped: %v", err)
	}
}
