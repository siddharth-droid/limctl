package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"agent-supervisor/internal/adapter/claude"
	"agent-supervisor/internal/adapter/codex"
	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/hostgit"
	"agent-supervisor/internal/mcpcmd"
	"agent-supervisor/internal/recovery"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/replay"
	"agent-supervisor/internal/runtime"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
	"agent-supervisor/internal/workspace"
)

// InputError is a problem with what the user asked for.
type InputError struct{ msg string }

func (e InputError) Error() string { return e.msg }

// ConflictError means the request does not fit the session's current situation.
type ConflictError struct{ msg string }

func (e ConflictError) Error() string { return e.msg }

func invalid(format string, a ...any) error  { return InputError{fmt.Sprintf(format, a...)} }
func conflict(format string, a ...any) error { return ConflictError{fmt.Sprintf(format, a...)} }

const (
	ReadOnly       = "read_only"
	WorkspaceWrite = "workspace_write" // edit files; no commands
	// IsolatedCommands adds commands, each approved, and each run by the supervisor in its sandbox.
	IsolatedCommands = "isolated_commands"
	// UnrestrictedCommands adds commands, each approved, that run with all of the user's permissions.
	UnrestrictedCommands = "unrestricted_commands"
	maxPromptBytes       = 200 << 10
)

// StartRequest describes a new session.
type StartRequest struct {
	Provider  string `json:"provider"`
	Workspace string `json:"workspace"`
	Prompt    string `json:"prompt"`
	Title     string `json:"title"`
	Access    string `json:"access"`
	Runtime   string `json:"runtime"`
}

// Start launches a new managed session and returns its ID once the process is running.
func (s *Supervisor) Start(req StartRequest) (string, error) {
	if s.cfg.ObserverOnly {
		return "", ErrObserverOnly
	}
	if err := checkPrompt(req.Prompt); err != nil {
		return "", err
	}
	if req.Access == "" {
		req.Access = ReadOnly
	}
	if !slices.Contains([]string{ReadOnly, WorkspaceWrite, IsolatedCommands, UnrestrictedCommands}, req.Access) {
		return "", invalid("access must be read_only, workspace_write, isolated_commands or unrestricted_commands")
	}
	if req.Runtime == "" {
		req.Runtime = runtime.NativeDriver{}.ID()
	}
	if _, err := s.liveDriver(req.Runtime); err != nil {
		return "", err
	}
	if _, err := s.usableProvider(req.Provider); err != nil {
		return "", err
	}
	root, branch, repoID, err := inspectWorkspace(s.ctx, req.Workspace)
	if err != nil {
		return "", err
	}
	if err := s.checkAccess(req.Provider, req.Access, root); err != nil {
		return "", err
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title, _, _ = strings.Cut(strings.TrimSpace(req.Prompt), "\n")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := "s_" + hex.EncodeToString(raw)
	release, err := s.reserve(id)
	if err != nil {
		return "", err
	}
	defer release()
	if err := s.Store.CreateSession(s.ctx, store.SessionRecord{
		SessionID: id, Provider: req.Provider, AccountProfileID: redact.OpaqueProfileID(req.Provider, "local-default"),
		State: schema.SessionStarting, RepoID: repoID, WorktreePath: root, Branch: branch,
		RuntimeDriverID: req.Runtime, RequestedRuntime: req.Runtime, AccessMode: req.Access, Title: title,
	}); err != nil {
		return "", err
	}
	// Remember what was already changed here, so it is not mistaken for the agent's work.
	if b, err := workspace.Capture(s.ctx, root); err == nil {
		if raw, err := json.Marshal(b); err == nil {
			_ = s.Store.SetBaseline(s.ctx, id, string(raw))
		}
	}
	if s.History.SaveByDefault() {
		if err := s.Conversations.SetSaved(s.ctx, id, true); err != nil {
			return "", err
		}
	}
	return id, s.launch(id, req.Prompt)
}

// Continue sends a prompt to an existing session. If its process is alive and idle the prompt goes
// there; otherwise a new process resumes the provider's session. Nothing from earlier runs is replayed.
//
// access is normally empty, which keeps the session's mode. A Codex session from before its writing modes were
// turned off can go on in ReadOnly, but only if the caller says so.
func (s *Supervisor) Continue(id, prompt, access string) error {
	if s.cfg.ObserverOnly {
		return ErrObserverOnly
	}
	if err := checkPrompt(prompt); err != nil {
		return err
	}
	release, err := s.reserve(id)
	if err != nil {
		return err
	}
	defer release()
	rec, err := s.Store.GetSession(s.ctx, id)
	if err != nil {
		return err
	}
	st := s.Status(rec)
	switch {
	case access != "" && access != rec.AccessMode:
		if access != ReadOnly || !st.ContinueReadOnly {
			return invalid("the access of this session cannot be changed to that")
		}
		rec.AccessMode = ReadOnly
	case !st.Continue.Allowed:
		return conflict("%s", st.Continue.Reason)
	}
	if rec.Provider == Codex {
		if err := s.checkAccess(rec.Provider, rec.AccessMode, rec.WorktreePath); err != nil {
			return err
		}
	}
	s.mu.Lock()
	run := s.live[id]
	s.mu.Unlock()
	if cx, ok := run.(*codex.Session); ok {
		if err := cx.Prompt(prompt); err != nil {
			return conflict("%s", err)
		}
		s.said(id, prompt)
		return nil
	}

	if _, _, _, err := inspectWorkspace(s.ctx, rec.WorktreePath); err != nil {
		return err
	}
	if err := s.checkAccess(rec.Provider, rec.AccessMode, rec.WorktreePath); err != nil {
		return err
	}
	res, err := s.Store.IngestEvent(s.ctx, schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("resume:%s:r%d", id, rec.RunSeq+1),
		SupervisorSessionID: id, Provider: rec.Provider, Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceObserved,
		EventType: schema.EventSessionResumed, Payload: map[string]any{"from_state": string(rec.State), "run": rec.RunSeq + 1, "requested_by": "human", "access_mode": rec.AccessMode},
	})
	if err != nil {
		return err
	}
	if res.Duplicate || res.StateTransitionErr != nil {
		return conflict("the session changed while resuming; try again")
	}
	return s.launch(id, prompt)
}

// reserve prevents two launches or prompts for one session at the same time.
func (s *Supervisor) reserve(id string) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, conflict("the supervisor is shutting down")
	}
	if s.starting[id] {
		return nil, conflict("the session is already being started")
	}
	s.starting[id] = true
	s.watchers.Add(1) // Close waits for launches in progress
	return func() {
		s.mu.Lock()
		delete(s.starting, id)
		s.mu.Unlock()
		s.watchers.Done()
	}, nil
}

// CodexOnlyReads says why Codex has no other mode here.
const CodexOnlyReads = "Codex can only be used in Read only here. In its writing modes it runs commands without asking, and they can leave files such as a nested .git, .claude or .mcp.json, which other programs on this computer then act on"

// checkAccess refuses a mode that cannot be kept. It never picks a weaker one instead.
func (s *Supervisor) checkAccess(provider, access, workspace string) error {
	if provider == Codex {
		if access != ReadOnly {
			return invalid("%s", CodexOnlyReads)
		}
		if err := codex.SavedRules(s.cfg.CodexHome); err != nil {
			return invalid("%v", err)
		}
	}
	if access != IsolatedCommands {
		return nil
	}
	if !s.sandbox.Available {
		return invalid("commands cannot be isolated on this computer, so the session was not started: %s", s.sandbox.Problem)
	}
	if err := s.trySandbox(workspace); err != nil {
		return invalid("commands cannot be isolated in this workspace, so the session was not started: %v", err)
	}
	return nil
}

// liveDriver returns the requested driver or an error. It never substitutes another one.
func (s *Supervisor) liveDriver(id string) (runtime.Driver, error) {
	d, err := runtime.Select(id, s.drivers...)
	if err != nil {
		return nil, invalid("unknown runtime %q", id)
	}
	if !d.HostsLiveAgents() {
		return nil, invalid("runtime %s has no network and cannot run a live agent; the session was not started", id)
	}
	return d, nil
}

func (s *Supervisor) usableProvider(id string) (Provider, error) {
	p, ok := s.provider(id)
	if !ok {
		return p, invalid("unknown provider %q", id)
	}
	if !p.Available {
		return p, invalid("%s is not available: %s", p.Name, p.Problem)
	}
	return p, nil
}

func (s *Supervisor) said(id, prompt string) {
	s.Conversations.For(id).Say(fmt.Sprintf("user:%d", time.Now().UnixNano()), conversation.User, prompt)
}

func (s *Supervisor) launch(id, prompt string) error {
	s.said(id, prompt)
	scope := &runScope{launch: time.Now().UnixNano(), checked: make(chan struct{})}
	scope.ctx, scope.cancel = context.WithCancel(s.ctx)
	s.mu.Lock()
	s.runCtx[id] = scope
	s.mu.Unlock()
	rec, err := s.Store.GetSession(s.ctx, id)
	if err != nil {
		return err
	}
	run, err := s.spawn(rec, prompt, scope)
	if err != nil {
		scope.cancel()
		s.Conversations.For(id).Say(fmt.Sprintf("launch:%d", scope.launch), conversation.Notice, "The agent could not be started: "+redact.TruncateSummary(err.Error(), 200))
		_, _ = s.Store.IngestEvent(s.ctx, schema.NormalizedEvent{
			DedupKey:            fmt.Sprintf("launch_failed:%s:r%d", id, rec.RunSeq),
			SupervisorSessionID: id, Provider: rec.Provider, Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceObserved,
			EventType: schema.EventSessionStateChanged,
			Payload:   map[string]any{"to_state": string(schema.SessionFailed), "task_outcome": string(schema.TaskOutcomeFailed), "reason": "launch_failed"},
		})
		return fmt.Errorf("start %s: %s", rec.Provider, redact.TruncateSummary(err.Error(), 200))
	}

	s.mu.Lock()
	s.live[id] = run
	closing := s.closing
	s.watchers.Add(1)
	s.mu.Unlock()
	if closing {
		run.Stop("supervisor_shutdown")
	}
	s.cfg.Log.Info("agent started", "session", id, "provider", rec.Provider, "pid", run.PID(), "run", rec.RunSeq)
	go func() {
		defer s.watchers.Done()
		<-run.Done()
		scope.cancel()
		s.mu.Lock()
		if s.live[id] == run {
			delete(s.live, id)
		}
		if s.runCtx[id] == scope {
			delete(s.runCtx, id)
		}
		s.mu.Unlock()
		if rec, err := s.Store.GetSession(context.Background(), id); err == nil && rec.ControlRequestedAction != nil && *rec.ControlRequestedAction == actionStop && rec.ControlConfirmedOutcome == nil {
			s.control(rec, schema.EventControlConfirmed, map[string]any{"action": actionStop, "outcome": "process_exited"})
		}
		s.cfg.Log.Info("agent exited", "session", id, "pid", run.PID())
		s.notify()
	}()
	s.notify()
	return nil
}

func (s *Supervisor) spawn(rec store.SessionRecord, prompt string, scope *runScope) (liveRun, error) {
	if s.cfg.ObserverOnly {
		return nil, ErrObserverOnly
	}
	driver, err := s.liveDriver(rec.RequestedRuntime)
	if err != nil {
		return nil, err
	}
	p, err := s.usableProvider(rec.Provider)
	if err != nil {
		return nil, err
	}
	runKey, resume := "", ""
	if rec.RunSeq > 1 {
		runKey, resume = fmt.Sprintf("r%d", rec.RunSeq), rec.ProviderSessionID
		if resume == "" {
			return nil, errors.New("the provider never reported a session to resume")
		}
	}
	if rec.Provider == Codex {
		if err := s.checkAccess(rec.Provider, rec.AccessMode, rec.WorktreePath); err != nil {
			return nil, err
		}
		run, err := codex.Start(context.WithoutCancel(s.ctx), s.Store, codex.RunConfig{
			CodexBin: p.bin, CodexHome: s.cfg.CodexHome, SupervisorSessionID: rec.SessionID, AccountProfileID: rec.AccountProfileID,
			RepoID: rec.RepoID, WorktreePath: rec.WorktreePath, Branch: rec.Branch, Prompt: prompt, Driver: driver, Sandbox: "read-only",
			ResumeThreadID: resume, RunKey: runKey, Authorizer: s.broker, ApprovalTimeout: s.approvalTimeout(), ExtraPath: s.cfg.ExtraPath, Conversation: s.Conversations.For(rec.SessionID),
			RefuseCommands: true, // Codex asks when a command should leave its sandbox
		})
		if err != nil {
			return nil, err
		}
		return run, nil
	}

	s.mu.Lock()
	s.hookCtx[rec.SessionID] = replay.ReplayContext{
		SupervisorSessionID: rec.SessionID, AccountProfileID: rec.AccountProfileID, RepoID: rec.RepoID,
		WorktreePath: rec.WorktreePath, Branch: rec.Branch, RunKey: runKey,
	}
	s.mu.Unlock()
	s.ipc.RegisterSession(rec.SessionID)
	// The run gets a fixed set of tools. A session with isolated commands has no Bash tool at all: its
	// commands go to the supervisor as data, so no shell outside the sandbox ever sees them.
	tools := "Read,Grep,Glob"
	if rec.AccessMode != ReadOnly {
		tools += ",Edit,Write"
	}
	allowed := tools
	switch rec.AccessMode {
	case IsolatedCommands:
		allowed += "," + replay.RunTool // runCommand asks the person
	case UnrestrictedCommands:
		tools += ",Bash" // offered, never pre-approved: gate() asks the person
	}
	run, err := claude.Start(context.WithoutCancel(s.ctx), s.Store, claude.RunConfig{
		ClaudeBin: p.bin, AgctlBin: s.cfg.AgctlBin, SocketPath: s.ipc.SocketPath(), SocketToken: s.ipc.Token(),
		RunDir:              filepath.Join(s.cfg.StateDir, "run", rec.SessionID),
		SupervisorSessionID: rec.SessionID, AccountProfileID: rec.AccountProfileID,
		RepoID: rec.RepoID, WorktreePath: rec.WorktreePath, Branch: rec.Branch, Prompt: prompt, Driver: driver,
		Tools: tools, AllowedTools: allowed, GateTimeout: s.approvalTimeout(), ExtraPath: s.cfg.ExtraPath, Conversation: s.Conversations.For(rec.SessionID),
		ResumeSessionID: resume, RunKey: runKey,
		ToolsChecked: func(problem string) { scope.refused = problem; close(scope.checked) },
		CommandTool:  rec.AccessMode == IsolatedCommands, CallTimeout: s.approvalTimeout() + (mcpcmd.MaxSeconds+60)*time.Second,
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

const actionStop = "stop_process"

func (s *Supervisor) control(rec store.SessionRecord, t schema.EventType, payload map[string]any) {
	_, _ = s.Store.IngestEvent(context.Background(), schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("control:%s:%s:%d", rec.SessionID, t, time.Now().UnixNano()),
		SupervisorSessionID: rec.SessionID, Provider: rec.Provider, Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceObserved,
		EventType: t, Payload: payload,
	})
}

// Interrupt asks the provider to end the current turn. The process and session stay.
func (s *Supervisor) Interrupt(ctx context.Context, id string) error {
	if s.cfg.ObserverOnly {
		return ErrObserverOnly
	}
	rec, err := s.Store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if st := s.Status(rec); !st.Interrupt.Allowed {
		return conflict("%s", st.Interrupt.Reason)
	}
	s.mu.Lock()
	run, ok := s.live[id].(*codex.Session)
	s.mu.Unlock()
	if !ok {
		return conflict("no turn is running")
	}
	if err := run.Interrupt(ctx); errors.Is(err, codex.ErrNoActiveTurn) {
		return conflict("no turn is running")
	} else if err != nil {
		return err
	}
	return nil
}

// Stop ends a process this supervisor started. It returns before the process has exited.
func (s *Supervisor) Stop(ctx context.Context, id string) error {
	if s.cfg.ObserverOnly {
		return ErrObserverOnly
	}
	rec, err := s.Store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if st := s.Status(rec); !st.Stop.Allowed {
		return conflict("%s", st.Stop.Reason)
	}
	s.mu.Lock()
	run, ok := s.live[id]
	s.mu.Unlock()
	if !ok {
		return conflict("no process is running")
	}
	s.control(rec, schema.EventControlRequested, map[string]any{"action": actionStop})
	s.mu.Lock()
	if scope := s.runCtx[id]; scope != nil {
		scope.cancel()
	}
	s.mu.Unlock()
	run.Stop("stopped_by_user")
	return nil
}

// Kind says how a session relates to a real process right now.
type Kind string

const (
	KindActive     Kind = "active"     // a process this supervisor started is running
	KindDetached   Kind = "detached"   // a verified process of an earlier supervisor is running; view only
	KindResumable  Kind = "resumable"  // no process, and the provider session can be resumed
	KindHistorical Kind = "historical" // record only
)

// Control says whether an action is possible now, and why not.
type Control struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
}

// Status is the live view of a session record.
type Status struct {
	Kind       Kind    `json:"kind"`
	PID        int     `json:"pid,omitempty"`
	TurnActive bool    `json:"turn_active"`
	Continue   Control `json:"continue"`
	// ContinueReadOnly means that the session cannot go on as it was, but can if the user chooses ReadOnly.
	ContinueReadOnly bool    `json:"continue_read_only,omitempty"`
	Interrupt        Control `json:"interrupt"`
	Stop             Control `json:"stop"`
}

// Status derives what is true and possible for a session. It is the single source for both the API's
// answers and the checks made before acting.
func (s *Supervisor) Status(rec store.SessionRecord) Status {
	no := func(reason string) Control { return Control{Reason: reason} }
	if s.cfg.ObserverOnly {
		why := no(ErrObserverOnly.Error())
		return Status{Kind: KindHistorical, Continue: why, Interrupt: why, Stop: why}
	}
	yes := Control{Allowed: true}
	s.mu.Lock()
	run := s.live[rec.SessionID]
	s.mu.Unlock()

	if run != nil {
		st := Status{Kind: KindActive, PID: run.PID(), Stop: yes, TurnActive: true}
		cx, isCodex := run.(*codex.Session)
		if isCodex {
			st.TurnActive = cx.TurnActive()
		}
		switch {
		case !isCodex:
			st.Interrupt = no("Claude Code cannot interrupt a turn here; stopping ends the process")
			st.Continue = no("Claude Code is still working")
		case st.TurnActive:
			st.Interrupt, st.Continue = yes, no("a turn is still running")
		default:
			st.Interrupt, st.Continue = no("no turn is running"), yes
		}
		if rec.ControlRequestedAction != nil && *rec.ControlRequestedAction == actionStop {
			st.Stop, st.Interrupt, st.Continue = no("already stopping"), no("the process is stopping"), no("the process is stopping")
		}
		return st
	}

	if rec.PID != nil {
		if alive, _ := recovery.VerifyIdentity(s.inspector, rec); alive {
			why := no("started by an earlier supervisor, so it can only be watched")
			return Status{Kind: KindDetached, PID: *rec.PID, TurnActive: false, Continue: why, Interrupt: why, Stop: why}
		}
	}
	idle := no("no process is running")
	st := Status{Kind: KindHistorical, Interrupt: idle, Stop: idle}
	switch p, ok := s.provider(rec.Provider); {
	case rec.ProviderSessionID == "":
		st.Continue = no("the provider never reported a session to resume")
	case !ok || !p.Available:
		st.Continue = no("the provider is not available")
	case !rec.State.CanResume() || rec.PID != nil:
		st.Continue = no("the session's state is still being reconciled")
	case rec.Provider == Codex && rec.AccessMode != ReadOnly:
		st.Kind, st.Continue, st.ContinueReadOnly = KindResumable, no(CodexOnlyReads), true
	default:
		st.Kind, st.Continue = KindResumable, yes
	}
	return st
}

func checkPrompt(p string) error {
	if strings.TrimSpace(p) == "" {
		return invalid("a prompt is required")
	}
	if len(p) > maxPromptBytes {
		return invalid("the prompt is longer than %d KB", maxPromptBytes>>10)
	}
	return nil
}

// inspectWorkspace accepts the root of a git working tree. Loop detection depends on git, and the
// home directory is far too much to hand to an agent.
func inspectWorkspace(ctx context.Context, dir string) (root, branch, repoID string, err error) {
	if !filepath.IsAbs(dir) {
		return "", "", "", invalid("the workspace must be an absolute Linux path")
	}
	root, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", "", invalid("the workspace does not exist")
	}
	if home, err := os.UserHomeDir(); err == nil && root == filepath.Clean(home) || root == "/" {
		return "", "", "", invalid("choose a project, not the home or root directory")
	}
	if _, err := hostgit.Find(root); err != nil {
		for up := filepath.Dir(root); up != "/"; up = filepath.Dir(up) {
			if _, err := hostgit.Find(up); err == nil {
				return "", "", "", invalid("choose the repository root: %s", up)
			}
		}
		return "", "", "", invalid("the workspace is not a git repository")
	}
	git := func(args ...string) (string, error) {
		out, err := hostgit.Run(ctx, root, args...)
		return strings.TrimSpace(string(out)), err
	}
	branch, _ = git("rev-parse", "--abbrev-ref", "HEAD")
	if first, err := git("rev-list", "--max-parents=0", "HEAD"); err == nil && len(first) >= 12 {
		repoID = "root:" + first[:12]
	}
	return root, branch, repoID, nil
}

// InvalidInput builds an InputError for other packages.
func InvalidInput(msg string) error { return InputError{msg} }
