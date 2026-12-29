// Package mcpcmd implements `limctl mcp`, the one tool through which a Claude Code session can ask for a
// command to be run. It runs nothing itself: it passes the text to the supervisor, which has a person
// approve it and then runs it in the sandbox. Claude Code has no shell of its own in these sessions, so
// there is no other way for a command to run.
package mcpcmd

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"agent-supervisor/internal/adapter/claude"
	"agent-supervisor/internal/ipc"
)

const maxLine = 1 << 20

// MaxSeconds is the longest a command may run, and DefaultSeconds how long it gets when the agent does not say.
const (
	MaxSeconds     = 1800
	DefaultSeconds = 600
)

const description = `Runs one shell command (bash) in an isolated sandbox at the root of the workspace. The user must approve every command first, so prefer one complete command over many small ones.
There is no network: installing packages, downloading, and calling services all fail. Do not try.
The workspace is writable, except .git: status, diff, log and show work, but add, commit and switch do not. Leave commits to the user.
Only the workspace, the system's programs and a few configured toolchains exist. The user's home, credentials and other files do not. /tmp is private and starts empty every time.
Files that make other programs run code by themselves are not kept: .git, .claude, .mcp.json, .codex and similar, at any depth. If a command is stopped or runs out of time, none of its changes are kept.
Each command starts fresh: a changed directory, variables and background processes do not last. Output is limited to about 30,000 characters.`

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// Run serves the Model Context Protocol on stdin and stdout until stdin closes.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	config := fs.String("config", "", "private file written by the supervisor")
	if fs.Parse(args) != nil {
		return 2
	}
	var cfg claude.HookConfig
	if b, err := os.ReadFile(*config); err != nil || json.Unmarshal(b, &cfg) != nil {
		fmt.Fprintln(stderr, "limctl mcp: started without the supervisor's configuration")
		return 2
	}

	ctx, cancel := context.WithCancel(context.Background())
	var calls sync.WaitGroup
	defer calls.Wait()
	defer cancel() // the agent has gone: withdraw what is still waiting

	var out, mu sync.Mutex
	running := map[string]context.CancelFunc{}
	reply := func(id json.RawMessage, result, fault any) {
		m := map[string]any{"jsonrpc": "2.0", "id": id}
		if fault != nil {
			m["error"] = fault
		} else {
			m["result"] = result
		}
		b, _ := json.Marshal(m)
		out.Lock()
		defer out.Unlock()
		_, _ = stdout.Write(append(b, '\n'))
	}

	in := bufio.NewScanner(stdin)
	in.Buffer(nil, maxLine)
	for in.Scan() {
		var m message
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		switch m.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(m.Params, &p)
			reply(m.ID, map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "limctl", "version": "0.4.0"}}, nil)
		case "ping":
			reply(m.ID, map[string]any{}, nil)
		case "tools/list":
			reply(m.ID, map[string]any{"tools": []any{map[string]any{
				"name": "run", "description": description,
				"inputSchema": map[string]any{
					"type": "object", "required": []string{"command"}, "additionalProperties": false,
					"properties": map[string]any{
						"command":         map[string]any{"type": "string", "description": "The bash command."},
						"description":     map[string]any{"type": "string", "description": "What it is for, in a few words. The user sees this next to the command."},
						"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": MaxSeconds, "description": fmt.Sprintf("How long it may run. Default %d.", DefaultSeconds)},
					},
				},
			}}}, nil)
		case "tools/call":
			call, stop := context.WithCancel(ctx)
			mu.Lock()
			running[string(m.ID)] = stop
			mu.Unlock()
			calls.Add(1)
			go func() {
				defer calls.Done()
				r := run(call, cfg, m.Params)
				stop()
				mu.Lock()
				delete(running, string(m.ID))
				mu.Unlock()
				reply(m.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": r.Text}}, "isError": r.Failed}, nil)
			}()
		case "notifications/cancelled":
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			mu.Lock()
			if stop := running[string(p.RequestID)]; stop != nil {
				stop()
			}
			mu.Unlock()
		default:
			if len(m.ID) > 0 {
				reply(m.ID, nil, map[string]any{"code": -32601, "message": "method not found"})
			}
		}
	}
	return 0
}

func run(ctx context.Context, cfg claude.HookConfig, params json.RawMessage) ipc.RunResult {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ToolUseID string `json:"claudecode/toolUseId"`
		} `json:"_meta"`
	}
	refuse := func(why string) ipc.RunResult {
		return ipc.RunResult{Text: "Not run: " + why + ".", Failed: true}
	}
	if json.Unmarshal(params, &p) != nil || p.Name != "run" {
		return refuse("the request could not be read")
	}
	r, err := ipc.AskRun(ctx, cfg.Socket, ipc.HookEnvelope{
		Token: cfg.Token, SupervisorSessionID: cfg.Session, EventName: "Run", OccurredAtUTC: time.Now().UTC().Format(time.RFC3339Nano), PID: os.Getpid(),
		Payload: map[string]any{"tool_use_id": p.Meta.ToolUseID}, ToolInput: p.Arguments,
	})
	if err != nil {
		return refuse(err.Error())
	}
	return r
}
