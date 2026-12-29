// Package codex drives `codex app-server` over stdio JSON-RPC.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-supervisor/internal/approval"
	"agent-supervisor/internal/codexlimits"
	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/guard"
	"agent-supervisor/internal/hostgit"
	"agent-supervisor/internal/recovery"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/replay"
	"agent-supervisor/internal/runtime"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

type RunConfig struct {
	CodexBin            string
	CodexHome           string
	SupervisorSessionID string
	AccountProfileID    string
	RepoID              string
	WorktreePath        string
	Branch              string
	Prompt              string
	Timeout             time.Duration // RunAppServerTurn only
	// Authorizer is asked about approvable requests. When nil, every request is declined.
	Authorizer      approval.Authorizer
	ApprovalTimeout time.Duration
	RefuseCommands  bool           // never ask a person to let a command out of Codex's sandbox
	Driver          runtime.Driver // default: NativeDriver
	Sandbox         string         // Codex sandbox mode; default "read-only"
	ExtraPath       []string
	ResumeThreadID  string // resume this thread instead of starting one
	RunKey          string
	Conversation    *conversation.Recorder // nil: content is discarded
}

type RunResult struct {
	StartedAtUTC    time.Time
	EndedAtUTC      time.Time
	PID             int
	PGID            int
	ExitCode        int
	OrphansDetected bool
	EventsIngested  int
	EventsDeduped   int
	TurnCompleted   bool
	AuditErr        error // an approval was declined because it could not be recorded
	Err             error
}

var (
	ErrTurnActive   = errors.New("a turn is already running")
	ErrNoActiveTurn = errors.New("no turn is running")
	ErrNotReady     = errors.New("the Codex thread is not ready")
)

// Session is one live app-server process with one thread. It stays up between turns.
type Session struct {
	cfg        RunConfig
	st         *store.SQLiteStore
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stderr     bytes.Buffer
	mapper     *replay.CodexRPCMapper
	processKey string
	done       chan struct{}

	writeMu sync.Mutex

	mu         sync.Mutex
	nextID     int
	calls      map[int]string // our outstanding requests: id -> method
	threadID   string
	turnID     string
	turnActive bool // from sending turn/start until turn/completed
	turns      int  // completed turns
	interrupt  bool // an interrupt was requested for the current turn
	stopReason string
	res        RunResult
	changes    map[string]any             // item id -> latest proposed file changes; never persisted
	pending    map[string]pendingApproval // approval waits, by JSON-RPC id
	waits      sync.WaitGroup             // approval goroutines
	tree       *recovery.Tracker
	quotaRead  chan struct{} // signalled after each post-turn quota refresh
}

type pendingApproval struct {
	itemID string
	cancel context.CancelFunc
}

// Start launches app-server, opens or resumes the thread, and submits cfg.Prompt.
func Start(ctx context.Context, st *store.SQLiteStore, cfg RunConfig) (*Session, error) {
	if cfg.Driver == nil {
		cfg.Driver = runtime.NativeDriver{}
	}
	if cfg.Sandbox == "" {
		cfg.Sandbox = "read-only"
	}
	if cfg.ApprovalTimeout <= 0 {
		cfg.ApprovalTimeout = 5 * time.Minute
	}
	cmd, err := cfg.Driver.Prepare(ctx, runtime.Spec{Worktree: cfg.WorktreePath, Command: []string{cfg.CodexBin, "app-server", "--listen", "stdio://"}})
	if err != nil {
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = environment(os.Environ(), cfg.CodexHome, cfg.ExtraPath)
	s := &Session{
		cfg: cfg, st: st, cmd: cmd, done: make(chan struct{}), calls: map[int]string{},
		changes: map[string]any{}, pending: map[string]pendingApproval{}, quotaRead: make(chan struct{}, 8),
		mapper: replay.NewCodexRPCMapper(replay.ReplayContext{
			SupervisorSessionID: cfg.SupervisorSessionID, AccountProfileID: cfg.AccountProfileID,
			RepoID: cfg.RepoID, WorktreePath: cfg.WorktreePath, Branch: cfg.Branch, RunKey: cfg.RunKey,
		}),
	}
	cmd.Stderr = &s.stderr
	if s.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	s.res.StartedAtUTC = time.Now().UTC()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start codex app-server: %w", err)
	}
	s.res.PID = cmd.Process.Pid
	s.res.PGID, _ = syscall.Getpgid(s.res.PID)
	s.processKey = fmt.Sprintf("%d-%d", s.res.PID, s.res.StartedAtUTC.UnixNano())
	if err := recovery.RecordProcessIdentity(ctx, st, recovery.LinuxProcInspector{}, cfg.SupervisorSessionID, s.res.PID, s.res.PGID); err != nil {
		s.fail(fmt.Errorf("record process identity: %w", err))
	}
	s.tree = recovery.Track(s.res.PID)
	s.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "agctl", "version": "0.1.0"}})
	go s.run(stdout)
	return s, nil
}

// untrusted tells Codex not to trust the project, whatever the user's settings say. Without it, Codex marks
// a project as trusted for good when a session may write there, and then starts the servers and hooks that
// the project's own .codex directory names. For a linked worktree Codex looks at the main checkout.
func untrusted(workspace string) map[string]any {
	no := map[string]any{"trust_level": "untrusted"}
	out := map[string]any{workspace: no}
	if d, err := hostgit.Find(workspace); err == nil {
		out[filepath.Dir(d.Common)] = no
	}
	return out
}

// environment removes API keys, so the user's subscription login is used, and Windows PATH entries,
// which make Codex take seconds to start under WSL.
func environment(in []string, codexHome string, extraPath []string) []string {
	var env []string
	for _, e := range in {
		k, v, _ := strings.Cut(e, "=")
		switch k {
		case "OPENAI_API_KEY":
			continue
		case "CODEX_HOME":
			if codexHome != "" {
				continue
			}
		case "PATH":
			keep := append([]string{}, extraPath...)
			for _, p := range strings.Split(v, ":") {
				if !strings.HasPrefix(p, "/mnt/") {
					keep = append(keep, p)
				}
			}
			e = "PATH=" + strings.Join(keep, ":")
		}
		env = append(env, e)
	}
	if codexHome != "" {
		env = append(env, "CODEX_HOME="+codexHome)
	}
	return env
}

func (s *Session) Done() <-chan struct{} { return s.done }
func (s *Session) PID() int              { return s.res.PID }
func (s *Session) PGID() int             { return s.res.PGID }

// Result is complete once Done is closed.
func (s *Session) Result() RunResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.res
}

// TurnActive reports whether a turn is running.
func (s *Session) TurnActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnActive
}

// Prompt starts another turn on the idle thread.
func (s *Session) Prompt(text string) error {
	s.mu.Lock()
	switch {
	case s.stopReason != "" || s.exited() || s.threadID == "":
		s.mu.Unlock()
		return ErrNotReady
	case s.turnActive:
		s.mu.Unlock()
		return ErrTurnActive
	}
	s.turnActive = true
	key := fmt.Sprintf("prompt:%d", s.nextID)
	s.mu.Unlock()
	// Recorded before sending: if the supervisor dies in between, the session must not look idle.
	s.stateChange(key, schema.SessionRunning, schema.TaskOutcomePending)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startTurnLocked(text)
	return nil
}

// runLater lists the files of a finished change that run code, or steer agents, when someone uses them.
func (s *Session) runLater(item map[string]any) (out []string) {
	if item["type"] != "fileChange" || item["status"] != "completed" {
		return nil
	}
	paths, _, _ := affected(item["changes"])
	for _, p := range paths {
		if rel, err := filepath.Rel(s.cfg.WorktreePath, p); err == nil && guard.Runs(rel) {
			out = append(out, rel)
		}
	}
	return out
}

func (s *Session) exited() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *Session) startTurnLocked(text string) {
	s.turnActive, s.turnID, s.interrupt = true, "", false
	s.callLocked("turn/start", map[string]any{"threadId": s.threadID, "input": []map[string]any{{"type": "text", "text": text}}})
}

// Interrupt asks Codex to stop the current turn. Success here means the request was sent. The turn is
// interrupted only when Codex later reports it, which is recorded as control.confirmed.
func (s *Session) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	thread, turn, ok := s.threadID, s.turnID, s.turnActive && s.stopReason == ""
	s.mu.Unlock()
	if !ok || turn == "" {
		return ErrNoActiveTurn
	}
	if err := s.control(ctx, schema.EventControlRequested, schema.ProvenanceObserved, turn, map[string]any{"action": "interrupt_turn"}); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interrupt = true
	s.callLocked("turn/interrupt", map[string]any{"threadId": thread, "turnId": turn})
	return nil
}

func (s *Session) control(ctx context.Context, t schema.EventType, p schema.Provenance, turn string, payload map[string]any) error {
	_, err := s.st.IngestEvent(ctx, schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("codex:%s:%s:%s:%d", s.cfg.SupervisorSessionID, turn, t, time.Now().UnixNano()),
		SupervisorSessionID: s.cfg.SupervisorSessionID, Provider: "codex", ProviderTurnID: turn,
		Channel: schema.ChannelSupervisor, Provenance: p, EventType: t, Payload: payload,
	})
	return err
}

// Stop ends the process: stdin is closed, then the process group is signalled if it lingers. reason is
// recorded when a turn was still running.
func (s *Session) Stop(reason string) {
	s.mu.Lock()
	if s.stopReason != "" {
		s.mu.Unlock()
		return
	}
	s.stopReason = reason
	s.tree.Sample()
	for _, p := range s.pending {
		p.cancel()
	}
	s.mu.Unlock()
	_ = s.stdin.Close()
	go terminateGroup(s.res.PGID, s.done)
}

// terminateGroup escalates until done closes. The group belongs to a child we have not yet reaped, so
// its ID cannot have been reused.
func terminateGroup(pgid int, done <-chan struct{}) {
	for _, step := range []struct {
		wait time.Duration
		sig  syscall.Signal
	}{{3 * time.Second, syscall.SIGTERM}, {3 * time.Second, syscall.SIGKILL}} {
		select {
		case <-done:
			return
		case <-time.After(step.wait):
			if pgid > 0 {
				_ = syscall.Kill(-pgid, step.sig)
			}
		}
	}
}

func (s *Session) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.res.Err == nil {
		s.res.Err = err
	}
}

func (s *Session) call(method string, params map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callLocked(method, params)
}

func (s *Session) callLocked(method string, params map[string]any) {
	s.nextID++
	s.calls[s.nextID] = method
	s.send(map[string]any{"jsonrpc": "2.0", "id": s.nextID, "method": method, "params": params})
}

func (s *Session) send(obj any) {
	b, _ := json.Marshal(obj)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.stdin.Write(append(b, '\n')) // a broken pipe surfaces as process exit
}

func (s *Session) ingest(ev schema.NormalizedEvent) {
	ir, err := s.st.IngestEvent(context.Background(), ev)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err != nil:
		s.res.Err = fmt.Errorf("ingest codex event: %w", err)
	case ir.Duplicate:
		s.res.EventsDeduped++
	default:
		s.res.EventsIngested++
	}
}

func (s *Session) run(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	ok := true
	for ok && scanner.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue
		}
		ok = s.handle(msg)
	}
	if err := scanner.Err(); err != nil {
		s.fail(fmt.Errorf("read codex output: %w", err))
	}
	s.finish()
}

// handle processes one server message and reports whether to continue.
func (s *Session) handle(msg map[string]any) bool {
	method, _ := msg["method"].(string)
	id, hasID := msg["id"]
	params, _ := msg["params"].(map[string]any)

	if hasID && method != "" {
		s.serverRequest(id, method, params)
		return true
	}
	if method == "turn/completed" {
		// Settle approval waits first, so the turn's end is the last state change.
		s.cancelPending(func(pendingApproval) bool { return true })
		s.waits.Wait()
	}
	for _, ev := range s.mapper.MapServerMessage(msg, time.Now().UTC()) {
		s.ingest(ev)
	}
	if hasID {
		return s.response(id, msg)
	}
	s.record(method, params)
	s.notification(method, params)
	return true
}

func (s *Session) response(id any, msg map[string]any) bool {
	n, _ := id.(float64)
	s.mu.Lock()
	method := s.calls[int(n)]
	delete(s.calls, int(n))
	turn, resume := s.turnID, s.cfg.ResumeThreadID
	s.mu.Unlock()
	result, _ := msg["result"].(map[string]any)

	if e := msg["error"]; e != nil {
		text := redact.TruncateSummary(fmt.Sprintf("codex %s failed: %v", method, e), 240)
		_ = s.control(context.Background(), schema.EventErrorRaised, schema.ProvenanceObserved, turn, map[string]any{"code": "rpc_error", "message": text})
		switch method {
		case "account/rateLimits/read":
			// Quotas are informative; the session does not depend on them.
			result = nil
		case "turn/interrupt":
			return true
		case "turn/start":
			s.mu.Lock()
			s.turnActive = false
			s.mu.Unlock()
			s.stateChange("turn_start_failed:"+fmt.Sprint(int(n)), schema.SessionAwaitingInput, schema.TaskOutcomeFailed)
			s.fail(errors.New(text))
			return true
		default:
			s.fail(errors.New(text))
			return false
		}
	}

	switch method {
	case "initialize":
		s.send(map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})
		s.call("account/read", map[string]any{})
	case "account/read":
		if err := codexlimits.AccountProblem(result); err != nil {
			s.fail(err)
			return false
		}
		s.call("account/rateLimits/read", map[string]any{})
	case "account/rateLimits/read":
		s.mu.Lock()
		first := s.threadID == "" && s.turns == 0
		s.mu.Unlock()
		if !first {
			select {
			case s.quotaRead <- struct{}{}:
			default:
			}
			return true
		}
		// Without a directory, Codex answers from the user's settings only. The project's own servers never start,
		// because the project is not trusted, and naming one that does not exist would be an error.
		s.call("config/read", map[string]any{})
	case "config/read":
		config, ok := result["config"].(map[string]any)
		if !ok {
			s.fail(errors.New("Codex did not say which servers its settings start"))
			return false
		}
		p := map[string]any{"cwd": s.cfg.WorktreePath, "sandbox": s.cfg.Sandbox, "approvalPolicy": "on-request", "approvalsReviewer": "user", "config": overrides(s.cfg.WorktreePath, config)}
		if resume != "" {
			p["threadId"] = resume
			s.call("thread/resume", p)
		} else {
			s.call("thread/start", p)
		}
	case "thread/start", "thread/resume":
		th, _ := result["thread"].(map[string]any)
		tid, _ := th["id"].(string)
		if tid == "" || (resume != "" && tid != resume) {
			s.fail(errors.New("codex did not open the requested thread"))
			return false
		}
		if err := openedAs(result, s.cfg.Sandbox); err != nil {
			s.fail(err)
			return false
		}
		s.mu.Lock()
		s.threadID = tid
		if s.stopReason == "" {
			s.startTurnLocked(s.cfg.Prompt)
		}
		s.cfg.Prompt = "" // no longer needed
		s.mu.Unlock()
	case "turn/interrupt":
		_ = s.control(context.Background(), schema.EventControlAcknowledged, schema.ProvenanceObserved, turn, map[string]any{"action": "interrupt_turn"})
	}
	return true
}

func (s *Session) notification(method string, params map[string]any) {
	switch method {
	case "turn/started":
		turn, _ := params["turn"].(map[string]any)
		s.mu.Lock()
		s.turnID, _ = turn["id"].(string)
		s.mu.Unlock()
	case "item/started", "item/fileChange/patchUpdated":
		item, _ := params["item"].(map[string]any)
		id, _ := item["id"].(string)
		changes, ok := item["changes"]
		if method != "item/started" {
			id, _ = params["itemId"].(string)
			changes, ok = params["changes"]
			// The user was looking at the previous version of this patch.
			s.cancelPending(func(p pendingApproval) bool { return p.itemID == id })
		}
		if ok && id != "" {
			s.mu.Lock()
			s.changes[id] = changes
			s.mu.Unlock()
		}
	case "item/completed":
		item, _ := params["item"].(map[string]any)
		id, _ := item["id"].(string)
		s.mu.Lock()
		delete(s.changes, id)
		s.mu.Unlock()
		if later := s.runLater(item); len(later) > 0 {
			turn, _ := params["turnId"].(string)
			s.ingest(schema.NormalizedEvent{
				DedupKey:            fmt.Sprintf("codex:%s:%s:%s:%s:runs_later", s.cfg.SupervisorSessionID, s.processKey, turn, id),
				SupervisorSessionID: s.cfg.SupervisorSessionID, Provider: "codex", ProviderTurnID: turn, ProviderToolCallID: id,
				Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceObserved, EventType: schema.EventWarningRaised,
				Payload: map[string]any{"severity": "warning", "code": "command_files_runs_later", "files": redact.TruncateSummary(strings.Join(later, ", "), 400), "count": len(later)},
			})
		}
	case "serverRequest/resolved":
		key, _ := json.Marshal(params["requestId"])
		s.mu.Lock()
		p, ok := s.pending[string(key)]
		s.mu.Unlock()
		if ok {
			p.cancel()
		}
	case "turn/completed":
		turn, _ := params["turn"].(map[string]any)
		id, _ := turn["id"].(string)
		status, _ := turn["status"].(string)
		s.mu.Lock()
		asked := s.interrupt
		s.turnActive, s.interrupt = false, false
		s.turns++
		s.res.TurnCompleted = true
		s.changes = map[string]any{}
		s.mu.Unlock()
		if asked {
			outcome := "turn_ended_without_interruption"
			if status == "interrupted" {
				outcome = "turn_interrupted"
			}
			_ = s.control(context.Background(), schema.EventControlConfirmed, schema.ProvenanceObserved, id, map[string]any{"action": "interrupt_turn", "outcome": outcome})
		}
		s.call("account/rateLimits/read", map[string]any{})
	}
}

func (s *Session) cancelPending(match func(pendingApproval) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pending {
		if match(p) {
			p.cancel()
		}
	}
}

// serverRequest answers a request from Codex. Approvals wait for a person on their own goroutine, so
// the connection keeps being read.
func (s *Session) serverRequest(id any, method string, params map[string]any) {
	key, _ := json.Marshal(id)
	itemID, _ := params["itemId"].(string)
	var reqContext map[string]any
	if method == "item/fileChange/requestApproval" {
		s.mu.Lock()
		if c, ok := s.changes[itemID]; ok {
			reqContext = map[string]any{"changes": c, "root": s.cfg.WorktreePath}
		}
		s.mu.Unlock()
	}
	req := approvalRequest(s.cfg.SupervisorSessionID, s.processKey, id, method, params, reqContext)
	if req.ActionType == approval.ActionFileChange && req.Approvable {
		protect(&req, s.cfg.WorktreePath)
		recheck := req.Recheck
		if req.Forbidden != "" {
			s.sayRefused(req.Key, req.Forbidden)
		} else {
			req.Recheck = func() string {
				why := recheck()
				if why != "" {
					s.sayRefused(req.Key, why)
				}
				return why
			}
		}
	}
	s.mu.Lock()
	if s.cfg.RefuseCommands && req.ActionType == approval.ActionCommand {
		req.Approvable = false
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ApprovalTimeout)
	if s.stopReason != "" {
		cancel()
	}
	s.pending[string(key)] = pendingApproval{itemID: itemID, cancel: cancel}
	asks := s.cfg.Authorizer != nil && req.Approvable && req.Unrepresentable == "" && req.Forbidden == ""
	s.waits.Add(1)
	s.mu.Unlock()

	if asks {
		s.stateChange("approval_wait:"+req.Key, schema.SessionAwaitingApproval, "")
		s.cfg.Conversation.SetToolStatus("codex:"+req.ProviderTurnID+":"+itemID, "waiting")
	}
	go func() {
		defer s.waits.Done()
		defer cancel()
		d, err := approval.Resolve(ctx, s.st, s.cfg.Authorizer, req)
		if asks {
			s.cfg.Conversation.SetToolStatus("codex:"+req.ProviderTurnID+":"+itemID, "running")
		}
		s.send(approvalResponse(id, method, d.Allow))
		s.mu.Lock()
		delete(s.pending, string(key))
		if err != nil {
			s.res.AuditErr = fmt.Errorf("record approval decision: %w", err)
		}
		last := len(s.pending) == 0
		s.mu.Unlock()
		if asks && last {
			s.stateChange("approval_done:"+req.Key, schema.SessionRunning, "")
		}
	}()
}

// sayRefused tells the person about a change that agctl refused. Codex only learns that it was declined.
func (s *Session) sayRefused(key, why string) {
	s.cfg.Conversation.Say("codex:refused:"+key, conversation.Notice, "agctl refused a file change that Codex proposed, and nothing in it was applied: "+why+".")
}

func (s *Session) stateChange(key string, to schema.SessionState, outcome schema.TaskOutcome) {
	s.ingest(schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("codex:%s:%s:%s", s.cfg.SupervisorSessionID, s.processKey, key),
		SupervisorSessionID: s.cfg.SupervisorSessionID, Provider: "codex",
		Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceInferred, EventType: schema.EventSessionStateChanged,
		Payload: map[string]any{"to_state": string(to), "task_outcome": string(outcome)},
	})
}

// finish reaps the process and settles whatever Codex never reported.
func (s *Session) finish() {
	s.cancelPending(func(pendingApproval) bool { return true })
	s.waits.Wait()
	_ = s.stdin.Close()
	reaped := make(chan struct{})
	go terminateGroup(s.res.PGID, reaped)
	waitErr := s.cmd.Wait()
	close(reaped)

	s.mu.Lock()
	s.res.EndedAtUTC = time.Now().UTC()
	if waitErr != nil {
		s.res.ExitCode = -1
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			s.res.ExitCode = ee.ExitCode()
		}
		if s.res.Err == nil && s.stopReason == "" {
			s.res.Err = fmt.Errorf("codex exited (%d): %s", s.res.ExitCode, redact.TruncateSummary(s.stderr.String(), 200))
		}
	}
	exitCode, idle, stopReason, runErr := s.res.ExitCode, s.turns > 0 && !s.turnActive, s.stopReason, s.res.Err
	s.mu.Unlock()

	s.cfg.Conversation.Settle(true)
	if runErr != nil {
		s.cfg.Conversation.Say("codex:"+s.processKey+":end", conversation.Notice, runErr.Error())
		_ = s.control(context.Background(), schema.EventErrorRaised, schema.ProvenanceInferred, "", map[string]any{
			"code": "session_ended_with_error", "message": redact.TruncateSummary(runErr.Error(), 240)})
	}
	if exitCode == 0 && !idle && runErr != nil && stopReason == "" {
		exitCode = 1 // we ended a session that never got going; do not report a clean exit
	}
	if err := recovery.FinalizeOnExit(context.Background(), s.st, s.cfg.SupervisorSessionID, "codex", exitCode, idle, stopReason); err != nil {
		s.fail(fmt.Errorf("finalize codex session: %w", err))
	}
	// Anything the agent left in its process group ends with it.
	if s.res.PGID > 0 && syscall.Kill(-s.res.PGID, 0) == nil {
		s.mu.Lock()
		s.res.OrphansDetected = true
		s.mu.Unlock()
		_ = syscall.Kill(-s.res.PGID, syscall.SIGTERM)
		time.Sleep(300 * time.Millisecond)
		_ = syscall.Kill(-s.res.PGID, syscall.SIGKILL)
	}
	recovery.ReportCleanup(s.st, s.cfg.SupervisorSessionID, "codex", s.processKey, s.tree)
	close(s.done)
}

// RunAppServerTurn runs a single turn and shuts the app-server down.
func RunAppServerTurn(ctx context.Context, st *store.SQLiteStore, cfg RunConfig) RunResult {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	s, err := Start(ctx, st, cfg)
	if err != nil {
		return RunResult{Err: err}
	}
	select {
	case <-s.quotaRead: // the turn has completed and quotas are fresh
		s.Stop("run_finished")
	case <-ctx.Done():
		s.Stop("run_timed_out")
		s.fail(ctx.Err())
	case <-s.done:
	}
	<-s.done
	return s.Result()
}
