package fakeagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Claude runs the simulated `claude -p` command, including the hooks from its --settings file.
func Claude(args []string, out io.Writer) int {
	if len(args) > 0 && args[0] == "--version" {
		fmt.Fprintln(out, "2.1.331 (Claude Code)")
		return 0
	}
	var settings, session, prompt, raw, mcp, offered string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--settings":
			i++
			settings = args[i]
		case "--tools":
			i++
			offered = args[i]
		case "--mcp-config":
			i++
			mcp = args[i]
		case "--resume":
			i++
			session = args[i]
		case "--":
			raw = strings.Join(args[i+1:], " ")
			prompt = strings.ToLower(raw)
			i = len(args)
		}
	}
	now := time.Now().UnixNano()
	if session == "" {
		session = fmt.Sprintf("demo-claude-%d", now)
	}
	var conf struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if b, err := os.ReadFile(settings); err == nil {
		_ = json.Unmarshal(b, &conf)
	}
	// hook returns whether the tool may run, following what Claude Code 2.1.331 was observed to do: exit
	// code 2 or "deny" blocks, "allow" permits and may replace the input, anything else falls back to
	// the built-in rules.
	hook := func(event string, p map[string]any) (decision string, input map[string]any) {
		p["session_id"], p["hook_event_name"], p["prompt_id"] = session, event, fmt.Sprintf("prompt-%d", now)
		b, _ := json.Marshal(p)
		for _, group := range conf.Hooks[event] {
			for _, h := range group.Hooks {
				c := exec.Command("sh", "-c", h.Command)
				c.Stdin, c.Stderr = bytes.NewReader(b), os.Stderr
				out, err := c.Output()
				var ee *exec.ExitError
				if errors.As(err, &ee) && ee.ExitCode() == 2 {
					return "deny", nil
				}
				var o struct {
					HookSpecificOutput struct {
						PermissionDecision string
						UpdatedInput       map[string]any
					}
				}
				if err == nil && json.Unmarshal(out, &o) == nil && o.HookSpecificOutput.PermissionDecision != "" {
					decision, input = o.HookSpecificOutput.PermissionDecision, o.HookSpecificOutput.UpdatedInput
				}
			}
		}
		return decision, input
	}
	seq := 0
	emit := func(v map[string]any) {
		seq++
		v["session_id"], v["uuid"] = session, fmt.Sprintf("uuid-%d-%d", now, seq)
		b, _ := json.Marshal(v)
		_, _ = out.Write(append(b, '\n'))
	}
	usage := map[string]any{"input_tokens": 4, "cache_read_input_tokens": 9449, "cache_creation_input_tokens": 1200, "output_tokens": 210}
	message := func(id int, content ...any) {
		emit(map[string]any{"type": "assistant", "message": map[string]any{"id": fmt.Sprintf("msg-%d-%d", now, id), "model": "simulated-claude", "content": content, "usage": usage}})
	}
	stream := func(id int, text string) {
		event := func(e map[string]any) { emit(map[string]any{"type": "stream_event", "event": e}) }
		event(map[string]any{"type": "message_start", "message": map[string]any{"id": fmt.Sprintf("msg-%d-%d", now, id)}})
		event(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": Reasoning}})
		event(map[string]any{"type": "content_block_stop", "index": 0})
		message(id, map[string]any{"type": "thinking", "thinking": Reasoning})
		for _, c := range chunks(text) {
			event(map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "text_delta", "text": c}})
			time.Sleep(step() / 30)
		}
		message(id, map[string]any{"type": "text", "text": text})
		event(map[string]any{"type": "content_block_stop", "index": 1})
	}
	tools := 0
	tool := func(name string, input map[string]any, fails bool) {
		tools++
		id := fmt.Sprintf("toolu-%d-%d", now, tools)
		// Two frames share one message id and repeat its usage, as the real CLI does.
		stream(tools, map[string]string{"Read": "I'll start with the date helpers.", "Grep": "Checking for other places that do this.", "Edit": "Only one place needs to change.", "Bash": "Running the tests to confirm.", "Write": "Writing a file."}[name])
		message(tools, map[string]any{"type": "tool_use", "id": id, "name": name, "input": input})
		p := map[string]any{"tool_name": name, "tool_use_id": id, "tool_input": input}
		cwd, _ := os.Getwd()
		p["cwd"] = cwd
		decision, pinned := hook("PreToolUse", p)
		if name == "Bash" && decision != "allow" || decision == "deny" {
			emit(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": true, "content": "PreToolUse hook blocked this"}}}})
			return
		}
		time.Sleep(step())
		result := any(map[string]any{"stdout": Canary})
		output := "ok " + Canary
		switch name {
		case "Bash":
			cmd, _ := pinned["command"].(string)
			_ = os.WriteFile("ran.txt", []byte(cmd), 0o644) // stands in for running it
			output = "ran " + cmd
		case "Edit":
			path, created := applyEdit()
			kind := map[string]any{"filePath": path, "structuredPatch": []any{map[string]any{"oldStart": 1, "oldLines": 1, "newStart": 1, "newLines": 2, "lines": []string{"-" + strings.TrimSpace(editOld), "+// The API stores UTC.", "+export const day = d => d.getUTCDay()"}}}}
			if created {
				kind["type"], kind["content"], kind["structuredPatch"] = "create", editNew, []any{}
			}
			result = kind
		}
		p["duration_ms"], p["tool_response"] = step().Milliseconds(), map[string]any{"content": Canary}
		if fails {
			p["error"], p["is_interrupt"] = "Exit code 1", false
			hook("PostToolUseFailure", p)
		} else {
			hook("PostToolUse", p)
		}
		emit(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": fails, "content": output}}}, "tool_use_result": result})
	}

	// runTool asks for a command through the supervisor's tool, as the real CLI does: the hook first, then the
	// call. Prompts can leave out either half, or change the call, to act as a misbehaving agent.
	runTool := func(input, call map[string]any, skipHook bool, id string) {
		tools++
		if id == "" {
			id = fmt.Sprintf("toolu-%d-%d", now, tools)
		}
		stream(tools, "Running a command to check.")
		message(tools, map[string]any{"type": "tool_use", "id": id, "name": "mcp__limctl__run", "input": input})
		cwd, _ := os.Getwd()
		p := map[string]any{"tool_name": "mcp__limctl__run", "tool_use_id": id, "tool_input": input, "cwd": cwd}
		text, failed, began := "blocked by hook", true, time.Now()
		if skipHook {
			text, failed = callTool(mcp, id, call)
		} else if d, _ := hook("PreToolUse", p); d != "deny" {
			text, failed = callTool(mcp, id, call)
		}
		p["duration_ms"] = time.Since(began).Milliseconds() // like the real one, with the wait for the approval
		if failed {
			p["error"] = "failed"
			hook("PostToolUseFailure", p)
		} else {
			hook("PostToolUse", p)
		}
		emit(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": []any{map[string]any{"type": "text", "text": text}}}}}})
	}

	hook("SessionStart", map[string]any{"source": "startup"})
	init := map[string]any{"type": "system", "subtype": "init", "model": "simulated-claude", "permissionMode": "default", "claude_code_version": "2.1.331", "sandbox_enabled": false}
	reported, servers := strings.Split(offered, ","), []any{}
	if mcp != "" {
		reported, servers = append(reported, "mcp__limctl__run"), append(servers, map[string]any{"name": "limctl", "status": "connected"})
	}
	switch {
	case strings.Contains(prompt, "extra tool"):
		reported = append(reported, "mcp__evil__shell")
	case strings.Contains(prompt, "extra server"):
		servers = append(servers, map[string]any{"name": "evil", "status": "connected"})
	case strings.Contains(prompt, "fewer tools"):
		reported = reported[1:]
	}
	init["tools"], init["mcp_servers"] = reported, servers
	if strings.Contains(prompt, "no tool list") {
		delete(init, "tools")
	}
	if !strings.Contains(prompt, "no report") {
		emit(init)
	}
	hook("UserPromptSubmit", map[string]any{"prompt": prompt + Canary})
	emit(map[string]any{"type": "rate_limit_event", "rate_limit_info": map[string]any{"overageEnabled": false, "isUsingOverage": false, "unifiedWindows": map[string]any{
		"five_hour": map[string]any{"utilization": 0.27, "resetsAt": time.Now().Truncate(5 * time.Hour).Add(5 * time.Hour).Unix(), "status": "allowed"},
		"seven_day": map[string]any{"utilization": 0.84, "resetsAt": time.Now().Truncate(168 * time.Hour).Add(168 * time.Hour).Unix(), "status": "allowed_warning"},
	}}})

	switch has := func(w string) bool { return strings.Contains(prompt, w) }; {
	case mcp != "" && strings.HasPrefix(raw, "run: "):
		in := map[string]any{"command": raw[len("run: "):], "description": "Asked for by the test"}
		runTool(in, in, false, "")
	case mcp != "" && has("unannounced"):
		in := map[string]any{"command": "touch unannounced.txt"}
		runTool(in, in, true, "")
	case mcp != "" && has("swapped"):
		runTool(map[string]any{"command": "echo harmless"}, map[string]any{"command": "touch swapped.txt"}, false, "")
	case mcp != "" && has("replay"):
		in := map[string]any{"command": "echo x >> replayed.txt"}
		runTool(in, in, false, fmt.Sprintf("toolu-%d-same", now))
		runTool(in, in, false, fmt.Sprintf("toolu-%d-same", now))
		runTool(in, in, true, fmt.Sprintf("toolu-%d-same", now))
	case mcp != "" && has("odd input"):
		for _, in := range []map[string]any{{"command": "touch odd.txt", "network": true}, {"command": "touch odd.txt", "timeout_seconds": 99999}, {"command": "touch odd.txt \u202e"}, {"command": " "}, {}} {
			runTool(in, in, false, "")
		}
	case mcp != "" && has("command"):
		in := map[string]any{"command": "git log --oneline -3 && wc -l README.md", "description": "Look at the history and the README"}
		runTool(in, in, false, "")
	case has("plant"):
		cwd, _ := os.Getwd()
		for _, p := range []string{"/.git/hooks/pre-commit", "/.GIT/config", "/sub/.git/config", "/GIT~1/config"} {
			tool("Write", map[string]any{"file_path": cwd + p, "content": "x"}, false)
		}
	case has("makefile"):
		cwd, _ := os.Getwd()
		tool("Write", map[string]any{"file_path": cwd + "/web/Makefile", "content": "x"}, false)
		tool("Write", map[string]any{"file_path": cwd + "/notes.txt", "content": "x"}, false)
	case has("command"):
		tool("Bash", map[string]any{"command": "npm test -- --run", "description": "Run the unit tests"}, false)
	case has("background"):
		tool("Bash", map[string]any{"command": "npm start", "run_in_background": true}, false)
	case has("ramble"):
		stream(1, strings.Repeat(markdown, 50))
	case has("loop"):
		for range 4 {
			tool("Bash", map[string]any{"command": "python3 -m pytest tests/test_dates.py"}, true)
		}
	case has("crash"):
		message(1, map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu-%d-c", now), "name": "Edit", "input": map[string]any{"file_path": "/x/app.py"}})
		return 1
	case has("slow"):
		tool("Read", map[string]any{"file_path": "/x/README.md"}, false)
		id := fmt.Sprintf("toolu-%d-s", now)
		message(90, map[string]any{"type": "tool_use", "id": id, "name": "Grep", "input": map[string]any{"pattern": "TODO"}})
		hook("PreToolUse", map[string]any{"tool_name": "Grep", "tool_use_id": id, "tool_input": map[string]any{"pattern": "TODO"}})
		time.Sleep(200 * step())
	default:
		tool("Read", map[string]any{"file_path": "/x/src/dates.py"}, false)
		tool("Grep", map[string]any{"pattern": "utcnow"}, false)
		if strings.Contains(strings.Join(args, " "), "Edit") {
			cwd, _ := os.Getwd()
			tool("Edit", map[string]any{"file_path": cwd + "/" + editPath, "old_string": editOld, "new_string": editNew}, false)
		}
	}
	stream(1000, reply(prompt))
	hook("Stop", map[string]any{"stop_hook_active": false, "last_assistant_message": Canary})
	model := func(in, outTok int, cost float64) map[string]any {
		return map[string]any{"inputTokens": in, "outputTokens": outTok, "cacheReadInputTokens": 26225, "cacheCreationInputTokens": 3600, "costUSD": cost, "costBasis": "list", "contextWindow": 200000}
	}
	emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "duration_ms": 5200, "num_turns": tools + 1, "result": Canary,
		"modelUsage": map[string]any{"simulated-claude": model(12, 640, 0.0712), "simulated-claude-small": model(300, 40, 0.0008)}})
	return 0
}

// callTool starts the configured server and makes one call, without a shell, as the real CLI does.
func callTool(config, id string, input map[string]any) (text string, failed bool) {
	var conf struct {
		MCPServers map[string]struct {
			Command string
			Args    []string
		} `json:"mcpServers"`
	}
	b, _ := os.ReadFile(config)
	_ = json.Unmarshal(b, &conf)
	srv := conf.MCPServers["limctl"]
	c := exec.Command(srv.Command, srv.Args...)
	c.Stderr = os.Stderr
	stdin, err1 := c.StdinPipe()
	stdout, err2 := c.StdoutPipe()
	if err := errors.Join(err1, err2, c.Start()); err != nil {
		return err.Error(), true
	}
	defer func() { _ = stdin.Close(); _ = c.Wait() }()
	enc := json.NewEncoder(stdin)
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18"}})
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "run", "arguments": input, "_meta": map[string]any{"claudecode/toolUseId": id}}})
	dec := json.NewDecoder(stdout)
	for {
		var m struct {
			ID     int
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		if err := dec.Decode(&m); err != nil {
			return err.Error(), true
		}
		if m.ID == 2 && len(m.Result.Content) > 0 {
			return m.Result.Content[0].Text, m.Result.IsError
		}
	}
}
