// Package fakeagent simulates the Claude Code and Codex CLIs for demo mode and tests. It speaks the
// same protocols as the real ones, makes no network connection, and edits only the repository it is
// started in.
//
// Words in the prompt choose the scenario: "approve", "patch", "hidden", "unknown request", "loop",
// "slow", "ramble", "crash", "hostile". Anything else runs a short successful task.
package fakeagent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Canary appears in simulated agent prose, command output and file contents. It must never be stored
// or served.
const Canary = "sk-canary-synthetic-TRANSCRIPT-0123456789"

func step() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("FAKE_AGENT_STEP")); err == nil {
		return d
	}
	return 900 * time.Millisecond
}

type fakeThread struct {
	Turns  int
	Tokens int64
}

type codexServer struct {
	out     io.Writer
	home    string
	mu      sync.Mutex
	threads map[string]*fakeThread
	thread  string
	turn    string
	halt    chan struct{} // closed on interrupt
	replies map[string]chan map[string]any
	used    float64
	itemSeq int
}

func (s *codexServer) send(v any) {
	b, _ := json.Marshal(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write(append(b, '\n'))
}

func (s *codexServer) notify(method string, params map[string]any) {
	params["threadId"] = s.thread
	s.send(map[string]any{"method": method, "params": params})
}

func (s *codexServer) limits() map[string]any {
	reset := time.Now().Truncate(5 * time.Hour).Add(5 * time.Hour).Unix()
	week := time.Now().Truncate(168 * time.Hour).Add(168 * time.Hour).Unix()
	return map[string]any{"limitId": "codex", "planType": "plus",
		"primary":   map[string]any{"usedPercent": s.used, "windowDurationMins": 300, "resetsAt": reset},
		"secondary": map[string]any{"usedPercent": 38 + s.used/10, "windowDurationMins": 10080, "resetsAt": week}}
}

func (s *codexServer) save() {
	b, _ := json.Marshal(s.threads)
	_ = os.WriteFile(filepath.Join(s.home, "fake-threads.json"), b, 0o600)
}

// Codex runs the simulated `codex` command.
func Codex(args []string, in io.Reader, out io.Writer) int {
	if len(args) > 0 && args[0] == "--version" {
		fmt.Fprintln(out, "codex-cli 0.177.3")
		return 0
	}
	s := &codexServer{out: out, home: os.Getenv("CODEX_HOME"), threads: map[string]*fakeThread{}, replies: map[string]chan map[string]any{}, used: 41}
	if b, err := os.ReadFile(filepath.Join(s.home, "fake-threads.json")); err == nil {
		_ = json.Unmarshal(b, &s.threads)
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var m struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
			Result map[string]any `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		reply := func(v map[string]any) { s.send(map[string]any{"id": m.ID, "result": v}) }
		switch m.Method {
		case "": // our approval request was answered
			s.mu.Lock()
			ch := s.replies[fmt.Sprint(m.ID)]
			s.mu.Unlock()
			if ch != nil {
				if m.Error != nil {
					m.Result = map[string]any{"decision": "error"}
				}
				ch <- m.Result
			}
		case "initialize":
			reply(map[string]any{"userAgent": "fake"})
		case "account/read":
			reply(map[string]any{"account": map[string]any{"type": "chatgpt", "email": "demo@example.invalid", "planType": "plus"},
				"workspaceRouting": map[string]any{"chatgptAccountId": "demo-account"}})
		case "account/rateLimits/read":
			reply(map[string]any{"accountId": "demo-account", "rateLimits": s.limits()})
		case "config/read":
			reply(map[string]any{"config": map[string]any{"model": "simulated-codex"}})
		case "thread/start", "thread/resume":
			id, _ := m.Params["threadId"].(string)
			if m.Method == "thread/start" {
				id = fmt.Sprintf("demo-thread-%d", time.Now().UnixNano())
				s.threads[id] = &fakeThread{}
				s.save()
			} else if s.threads[id] == nil {
				s.send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32600, "message": "no such thread"}})
				continue
			}
			s.thread = id
			sandbox := map[string]any{"type": "readOnly", "networkAccess": false}
			_, err := os.Stat(filepath.Join(s.home, "ignore-sandbox")) // a test wants a server that does not do as it is told
			if m.Params["sandbox"] == "workspace-write" || err == nil {
				sandbox = map[string]any{"type": "workspaceWrite", "networkAccess": false}
			}
			reply(map[string]any{"model": "simulated-codex", "sandbox": sandbox, "approvalPolicy": m.Params["approvalPolicy"], "approvalsReviewer": m.Params["approvalsReviewer"], "thread": map[string]any{"id": id, "cliVersion": "0.177.3"}})
		case "turn/start":
			input, _ := json.Marshal(m.Params["input"])
			t := s.threads[s.thread]
			t.Turns++
			s.turn = fmt.Sprintf("%s-turn-%d", s.thread, t.Turns)
			s.halt = make(chan struct{})
			reply(map[string]any{"turn": map[string]any{"id": s.turn, "status": "inProgress"}})
			s.notify("turn/started", map[string]any{"turn": map[string]any{"id": s.turn}})
			go s.play(strings.ToLower(string(input)), t, s.halt, s.turn)
		case "turn/interrupt":
			reply(map[string]any{})
			if m.Params["turnId"] == s.turn {
				close(s.halt)
			}
		}
	}
	return 0
}

func (s *codexServer) play(prompt string, t *fakeThread, halt chan struct{}, turn string) {
	status := "completed"
	pause := func(n int) bool {
		select {
		case <-time.After(time.Duration(n) * step()):
			return true
		case <-halt:
			status = "interrupted"
			return false
		}
	}
	item := func(phase, id, st string, extra map[string]any) {
		it := map[string]any{"id": id, "type": "commandExecution", "status": st}
		for k, v := range extra {
			it[k] = v
		}
		s.notify("item/"+phase, map[string]any{"turnId": turn, "item": it})
	}
	newID := func() string {
		s.itemSeq++
		return fmt.Sprintf("%s-item-%d", turn, s.itemSeq)
	}
	run := func(cmd string, exit int) bool {
		id := newID()
		item("started", id, "inProgress", map[string]any{"command": cmd})
		s.notify("item/commandExecution/outputDelta", map[string]any{"turnId": turn, "itemId": id, "delta": Canary})
		if !pause(1) {
			return false // like the real server, no item/completed after an interrupt
		}
		st := "completed"
		if exit != 0 {
			st = "failed"
		}
		item("completed", id, st, map[string]any{"command": cmd, "exitCode": exit, "durationMs": step().Milliseconds(), "aggregatedOutput": Canary})
		return true
	}
	say := func(text string) bool {
		id := newID()
		s.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"id": "r-" + id, "type": "reasoning", "content": []string{Reasoning}}})
		s.notify("item/reasoning/textDelta", map[string]any{"turnId": turn, "itemId": "r-" + id, "delta": Reasoning})
		s.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"id": id, "type": "agentMessage", "text": ""}})
		for _, c := range chunks(text) {
			s.notify("item/agentMessage/delta", map[string]any{"turnId": turn, "itemId": id, "delta": c})
			select {
			case <-time.After(step() / 30):
			case <-halt:
				status = "interrupted"
				return false
			}
		}
		s.notify("item/completed", map[string]any{"turnId": turn, "item": map[string]any{"id": id, "type": "agentMessage", "text": text}})
		return true
	}
	ask := func(method string, params map[string]any) string {
		s.mu.Lock()
		n := len(s.replies) // the real server numbers its requests from 0
		s.mu.Unlock()
		id := fmt.Sprint(n)
		ch := make(chan map[string]any, 1)
		s.mu.Lock()
		s.replies[id] = ch
		s.mu.Unlock()
		params["threadId"], params["turnId"], params["startedAtMs"] = s.thread, turn, time.Now().UnixMilli()
		s.send(map[string]any{"id": n, "method": method, "params": params})
		select {
		case r := <-ch:
			d, _ := r["decision"].(string)
			return d
		case <-halt:
			status = "interrupted"
			return ""
		}
	}
	command := func(cmd string) {
		id := newID()
		cwd, _ := os.Getwd()
		item("started", id, "inProgress", map[string]any{"command": cmd})
		switch ask("item/commandExecution/requestApproval", map[string]any{"itemId": id, "command": cmd, "cwd": cwd, "reason": "The tests need this dependency.", "kind": "command", "environmentId": "local",
			"proposedExecpolicyAmendment": []string{"npm", "install"}, "availableDecisions": []any{"accept", map[string]any{"acceptWithExecpolicyAmendment": map[string]any{}}, "cancel"}}) {
		case "accept":
			if pause(1) {
				item("completed", id, "completed", map[string]any{"command": cmd, "exitCode": 0, "durationMs": 900})
			}
		case "decline":
			item("completed", id, "declined", map[string]any{"command": cmd})
		}
	}

	switch has := func(w string) bool { return strings.Contains(prompt, w) }; {
	case has("approve"):
		if run("/bin/bash -lc 'npm test'", 1) {
			command("npm install --save-dev vitest@3")
		}
	case has("unknown request"):
		ask("item/somethingNew/requestApproval", map[string]any{"itemId": "x"})
	case has("patch"), has("hidden"), has("plant"):
		id := newID()
		cwd, _ := os.Getwd()
		diff := "@@ -1 +1,2 @@\n-" + editOld + "+// The API stores UTC.\n+export const day = d => d.getUTCDay()\n"
		if has("hidden") {
			diff += "+// safe \u202e not safe\n"
		}
		ch := []any{map[string]any{"path": filepath.Join(cwd, editPath), "kind": map[string]any{"type": "update", "move_path": nil}, "diff": diff}}
		if has("plant") {
			ch = append(ch, map[string]any{"path": filepath.Join(cwd, "sub/.git/config"), "kind": map[string]any{"type": "add"}, "diff": "[core]\n"})
		}
		s.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"id": id, "type": "fileChange", "status": "inProgress", "changes": ch}})
		st := "declined"
		if ask("item/fileChange/requestApproval", map[string]any{"itemId": id, "reason": nil, "grantRoot": nil}) == "accept" {
			st = "completed"
			applyEdit()
		}
		if status != "interrupted" {
			s.notify("item/completed", map[string]any{"turnId": turn, "item": map[string]any{"id": id, "type": "fileChange", "status": st, "changes": ch}})
		}
	case has("ramble"):
		say(strings.Repeat(markdown, 50))
	case has("loop"):
		for range 5 {
			if !run("/bin/bash -lc 'npm test -- date.test.js'", 1) {
				break
			}
		}
	case has("crash"):
		item("started", newID(), "inProgress", map[string]any{"command": "make build"})
		time.Sleep(step())
		os.Exit(3)
	case has("slow"):
		if run("/bin/bash -lc 'git status --short'", 0) {
			item("started", newID(), "inProgress", map[string]any{"command": "/bin/bash -lc 'npm run test:e2e'"})
			// Like the real server, commands get a session of their own and survive an interrupt.
			c := exec.Command("sleep", "300")
			c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if c.Start() == nil {
				go func() { _ = c.Wait() }()
			}
			pause(200)
		}
	default:
		if run("/bin/bash -lc 'git log --oneline -5'", 0) {
			run("/bin/bash -lc 'npm test'", 0)
		}
	}

	last := int64(12000 + 40*t.Turns)
	t.Tokens += last
	s.used += 1.5
	s.save()
	count := func(n int64) map[string]any {
		return map[string]any{"totalTokens": n, "inputTokens": n - n/50, "cachedInputTokens": n / 2, "outputTokens": n / 50, "reasoningOutputTokens": n / 200}
	}
	s.notify("thread/tokenUsage/updated", map[string]any{"turnId": turn, "tokenUsage": map[string]any{"total": count(t.Tokens), "last": count(last), "modelContextWindow": 258400}})
	if status == "completed" {
		say(reply(prompt))
	}
	s.send(map[string]any{"method": "account/rateLimits/updated", "params": map[string]any{"rateLimits": s.limits()}})
	s.notify("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "status": status, "durationMs": 4200}})
}
