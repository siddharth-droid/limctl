// Package hookcmd implements `limctl hook`, which Claude Code runs for each lifecycle hook.
package hookcmd

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"agent-supervisor/internal/adapter/claude"
	"agent-supervisor/internal/ipc"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/replay"
)

// fileTools are confined to the workspace by Claude Code's --restricted mode and need no decision here.
var fileTools = map[string]bool{"Read": true, "Grep": true, "Glob": true, "Edit": true, "Write": true}

// readTools may go on when the supervisor is gone. Everything else then stops.
var readTools = map[string]bool{"Read": true, "Grep": true, "Glob": true}

// Run handles one hook event and returns the exit code. Most events are only reported. Before a tool
// runs, the supervisor is asked first, and any failure to get an answer blocks the tool: exit code 2.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	config := fs.String("config", "", "private hook configuration file")
	event := fs.String("event", "", "hook event name")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var cfg claude.HookConfig
	raw, err := os.ReadFile(*config)
	if err == nil {
		err = json.Unmarshal(raw, &cfg)
	}
	if err != nil {
		fmt.Fprintf(stderr, "limctl hook: cannot read configuration: %v\n", err)
		return 2
	}

	in, _ := io.ReadAll(io.LimitReader(stdin, 32<<20))
	var payload map[string]any
	if err := json.Unmarshal(in, &payload); err != nil {
		payload = map[string]any{"raw_parse_error": true}
	}
	if *event == "PreToolUse" {
		return gate(cfg, in, stdout, stderr)
	}
	defer fmt.Fprintln(stdout, "{}")
	// File contents and tool output are never used, so drop them before redacting and sending.
	payload = replay.ProjectHookPayload(payload)

	if cfg.SampleOut != "" && *event == "PostToolUseFailure" {
		b, _ := json.MarshalIndent(map[string]any{"event_name": *event, "payload": redact.Map(payload)}, "", "  ")
		_ = os.WriteFile(cfg.SampleOut, b, 0o600)
	}
	err = ipc.SendHookEvent(cfg.Socket, ipc.HookEnvelope{
		Token: cfg.Token, SupervisorSessionID: cfg.Session, EventName: *event,
		OccurredAtUTC: time.Now().UTC().Format(time.RFC3339Nano), PID: os.Getpid(), Payload: payload,
	}, 2*time.Second)
	if err != nil && !errors.Is(err, ipc.ErrAckTimeout) {
		fmt.Fprintf(stderr, "limctl hook: event not delivered: %v\n", err)
	}
	return 0
}

func gate(cfg claude.HookConfig, in []byte, stdout, stderr io.Writer) int {
	var p struct {
		ToolName  string          `json:"tool_name"`
		ToolInput json.RawMessage `json:"tool_input"`
	}
	var payload map[string]any
	if json.Unmarshal(in, &p) != nil || json.Unmarshal(in, &payload) != nil || p.ToolName == "" {
		fmt.Fprintln(stderr, "limctl hook: the tool call could not be read, so it was blocked")
		return 2
	}
	slim := replay.ProjectHookPayload(payload)
	slim["cwd"] = payload["cwd"]
	env := ipc.HookEnvelope{
		Token: cfg.Token, SupervisorSessionID: cfg.Session, EventName: "PreToolUse",
		OccurredAtUTC: time.Now().UTC().Format(time.RFC3339Nano), PID: os.Getpid(), Payload: slim,
	}
	wait := 5 * time.Second
	if !fileTools[p.ToolName] {
		env.ToolInput, wait = p.ToolInput, time.Duration(cfg.GateSeconds+30)*time.Second
	}
	decision, reason, err := ipc.AskGate(cfg.Socket, env, wait)
	out := map[string]any{"hookEventName": "PreToolUse"}
	switch {
	case err != nil && readTools[p.ToolName], err == nil && decision == ipc.Defer:
		fmt.Fprintln(stdout, "{}")
		return 0
	case err == nil && decision == ipc.Allow:
		// Returning the input pins execution to exactly what was approved.
		out["permissionDecision"], out["updatedInput"] = "allow", p.ToolInput
	case err == nil && decision == ipc.Deny:
		out["permissionDecision"], out["permissionDecisionReason"] = "deny", reason
	default:
		fmt.Fprintf(stderr, "limctl hook: no decision, so the tool was blocked: %v\n", err)
		return 2
	}
	b, err := json.Marshal(map[string]any{"hookSpecificOutput": out})
	if err != nil {
		return 2
	}
	fmt.Fprintln(stdout, string(b))
	return 0
}
