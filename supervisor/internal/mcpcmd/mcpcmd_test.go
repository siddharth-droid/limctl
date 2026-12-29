package mcpcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-supervisor/internal/adapter/claude"
	"agent-supervisor/internal/ipc"
)

func TestToolServer(t *testing.T) {
	srv, err := ipc.NewServer(t.TempDir(), func(context.Context, ipc.HookEnvelope) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.RegisterSession("s1")
	asked, withdrawn := make(chan ipc.HookEnvelope, 4), make(chan bool, 4)
	srv.SetRun(func(ctx context.Context, env ipc.HookEnvelope) ipc.RunResult {
		asked <- env
		if strings.Contains(string(env.ToolInput), "wait") {
			<-ctx.Done()
			withdrawn <- true
		}
		return ipc.RunResult{Text: "said <b>&\n", Failed: true}
	})
	config := func(token string) string {
		p := filepath.Join(t.TempDir(), "hook.json")
		b, _ := json.Marshal(claude.HookConfig{Socket: srv.SocketPath(), Token: token, Session: "s1"})
		_ = os.WriteFile(p, b, 0o600)
		return p
	}
	stdin, in := io.Pipe()
	out, stdout := io.Pipe()
	done := make(chan int, 1)
	go func() { done <- Run([]string{"--config", config(srv.Token())}, stdin, stdout, io.Discard) }()
	dec := json.NewDecoder(out)
	ask := func(line string) (m map[string]any) {
		t.Helper()
		_, _ = io.WriteString(in, line+"\n")
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := ask(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`); m["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Errorf("%v", m)
	}
	tools := ask(`{"jsonrpc":"2.0","id":"a","method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "run" {
		t.Errorf("%v", tools)
	}
	if m := ask(`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`); m["error"] == nil {
		t.Errorf("%v", m)
	}
	m := ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run","arguments":{"command":"ls"},"_meta":{"claudecode/toolUseId":"toolu_1"}}}`)
	if env := <-asked; env.Payload["tool_use_id"] != "toolu_1" || string(env.ToolInput) != `{"command":"ls"}` {
		t.Errorf("%+v", env)
	}
	if b, _ := json.Marshal(m); m["result"].(map[string]any)["isError"] != true || !strings.Contains(string(b), `said`) {
		t.Errorf("%s", b)
	}
	if m := ask(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"other","arguments":{}}}`); m["result"].(map[string]any)["isError"] != true || len(asked) != 0 {
		t.Errorf("another tool: %v", m)
	}
	// Cancelling, and the agent going away, both withdraw a request that is still waiting.
	_, _ = io.WriteString(in, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"run","arguments":{"command":"wait"}}}`+"\n")
	<-asked
	ask(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`)
	_, _ = io.WriteString(in, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"run","arguments":{"command":"wait"}}}`+"\n")
	<-asked
	go func() { _, _ = io.Copy(io.Discard, out) }()
	_ = in.Close()
	for range 2 {
		select {
		case <-withdrawn:
		case <-time.After(5 * time.Second):
			t.Fatal("a request outlived its caller")
		}
	}
	if code := <-done; code != 0 {
		t.Errorf("exit %d", code)
	}

	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run","arguments":{"command":"ls"}}}` + "\n"
	var b bytes.Buffer
	if Run([]string{"--config", config("wrong")}, strings.NewReader(call), &b, io.Discard); len(asked) != 0 || !strings.Contains(b.String(), "Not run") {
		t.Errorf("wrong token: %s", b.String())
	}
	if code := Run([]string{"--config", "/nonexistent"}, strings.NewReader(call), io.Discard, io.Discard); code != 2 {
		t.Errorf("no configuration: exit %d", code)
	}
}
