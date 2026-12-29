// Package supervisor is the long-running core: it owns agent processes, state and background checks.
// It knows nothing about HTTP; internal/api exposes it.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-supervisor/internal/approval"
	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/discovery"
	"agent-supervisor/internal/guard"
	"agent-supervisor/internal/ipc"
	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/recovery"
	"agent-supervisor/internal/replay"
	"agent-supervisor/internal/runtime"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// Config selects state and provider binaries.
type Config struct {
	StateDir        string
	AgctlBin        string // this executable, run by Claude Code hooks
	ClaudeBin       string // empty: search PATH
	CodexBin        string
	CodexHome       string
	ExtraPath       []string // put before PATH for agents
	Demo            bool     // providers are simulated
	ObserverOnly    bool     // watch, and refuse everything else
	Discover        bool     // look for agents started outside the supervisor
	WindowsHelper   string   // agctl-winobserve.exe; empty: Windows is not watched
	ApprovalTimeout time.Duration
	ReviewTime      time.Duration // how long a review must be open before it can approve
	Bwrap           string        // bubblewrap, which isolates approved commands; empty: search PATH
	Toolchains      []string      // directories shown read-only to isolated commands
	Log             *slog.Logger
}

// ErrAlreadyRunning means another supervisor holds the state directory.
var ErrAlreadyRunning = errors.New("another supervisor is already using this state directory")

// DefaultStateDir follows the XDG base directory convention.
func DefaultStateDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "agent-supervisor"), nil
}

// Supervisor owns every agent process it starts.
type Supervisor struct {
	cfg           Config
	Store         *store.SQLiteStore
	Conversations *conversation.Store
	History       *conversation.History
	ipc           *ipc.Server
	broker        *broker
	observer      *observer
	commands      runtime.CommandDriver
	sandbox       Sandbox
	loops         *loopWatcher
	inspector     recovery.ProcessInspector
	drivers       []runtime.Driver
	lock          *os.File
	Recovered     recovery.ReconcileSummary

	ctx        context.Context // ends when Close is called
	cancel     context.CancelFunc
	background sync.WaitGroup

	mu        sync.Mutex
	closing   bool
	live      map[string]liveRun // by session ID
	starting  map[string]bool    // sessions whose process is being launched
	watchers  sync.WaitGroup
	hookCtx   map[string]replay.ReplayContext
	runCtx    map[string]*runScope
	providers []Provider
	quotaRead map[string]time.Time // last request, by provider
	codexRead codexRead

	onWSL    bool
	limitsMu sync.Mutex
	limits   map[string]*limitsState // by host

	subs map[chan struct{}]bool
}

// runScope lives as long as one agent process. Its context ends open approval requests with it.
type runScope struct {
	ctx    context.Context
	cancel context.CancelFunc
	launch int64
	asking int

	checked chan struct{} // closed when Claude Code has reported its tools
	refused string        // why they were not accepted; set before checked is closed

	mu        sync.Mutex
	announced map[string]announcement // calls of the command tool, by tool ID
}

// liveRun is a process this supervisor started and has not yet reaped.
type liveRun interface {
	Done() <-chan struct{}
	PID() int
	PGID() int
	Stop(reason string)
}

// Open locks the state directory, reconciles what an earlier supervisor left behind, and only then
// returns a supervisor that accepts sessions.
func Open(cfg Config) (*Supervisor, error) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	lock, err := lockDir(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	s := &Supervisor{
		cfg: cfg, lock: lock, inspector: recovery.LinuxProcInspector{},
		drivers: []runtime.Driver{runtime.NativeDriver{}, runtime.CommandDriver{}},
		live:    map[string]liveRun{}, starting: map[string]bool{}, hookCtx: map[string]replay.ReplayContext{}, runCtx: map[string]*runScope{}, quotaRead: map[string]time.Time{}, subs: map[chan struct{}]bool{},
		onWSL: OnWSL(), limits: map[string]*limitsState{},
	}
	if cfg.ObserverOnly {
		s.drivers = nil // nothing to start an agent with
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	fail := func(err error) (*Supervisor, error) {
		s.cancel()
		if s.Store != nil {
			_ = s.Store.Close()
		}
		if s.History != nil {
			_ = s.History.Close()
		}
		_ = lock.Close()
		return nil, err
	}

	if s.Store, err = store.Open(s.ctx, filepath.Join(cfg.StateDir, "supervisor.db")); err != nil {
		return fail(err)
	}
	if err := os.Chmod(filepath.Join(cfg.StateDir, "supervisor.db"), 0o600); err != nil {
		return fail(err)
	}
	if s.Recovered, err = recovery.ReconcileOnStartup(s.ctx, s.Store, s.inspector); err != nil {
		return fail(fmt.Errorf("reconcile earlier sessions: %w", err))
	}
	closed, err := approval.CloseUndecided(s.ctx, s.Store)
	if err != nil {
		return fail(fmt.Errorf("close undecided approvals: %w", err))
	}
	cfg.Log.Info("reconciled earlier sessions", "checked", s.Recovered.Checked, "detached", s.Recovered.Detached,
		"unknown", s.Recovered.Unknown, "approvals_declined", closed)

	if s.History, err = conversation.OpenHistory(filepath.Join(cfg.StateDir, "conversations.db")); err != nil {
		return fail(fmt.Errorf("open saved conversations: %w", err))
	}
	s.Conversations = conversation.New(s.History, func(err error) { cfg.Log.Error("save conversation", "err", err) })
	s.broker = newBroker(s.notify, cfg.ReviewTime)
	s.observer = newObserver(cfg.Discover, s.History.Flag(prefClaudeStatus), s.notify)
	s.loops = newLoopWatcher(s.Store)
	s.Store.SetObserver(func(ev schema.NormalizedEvent) {
		s.loops.observe(ev)
		s.notify()
	})
	if cfg.ObserverOnly {
		s.sandbox = Sandbox{Problem: ErrObserverOnly.Error(), Toolchains: []string{}}
		s.providers = s.detectProviders()
		s.watch()
		return s, nil
	}
	runDir := filepath.Join(cfg.StateDir, "run")
	_ = os.RemoveAll(runDir) // sockets and hook tokens of an earlier supervisor; we hold the lock
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return fail(err)
	}
	if s.ipc, err = ipc.NewServer(runDir, s.handleHook); err != nil {
		return fail(err)
	}
	s.ipc.SetGate(s.gate)
	s.ipc.SetRun(s.runCommand)
	s.commands = newCommandDriver(cfg)
	s.reportInterruptedCopies()
	if err := runtime.RemoveLayers(s.commands.Layers); err != nil { // of commands an earlier supervisor never finished
		cfg.Log.Error("remove old command layers", "err", err)
	}
	s.sandbox = s.probeSandbox()
	s.providers = s.detectProviders()

	s.goBackground(func() { s.loops.run(s.ctx) })
	s.watch()
	return s, nil
}

// watch starts everything that only looks.
func (s *Supervisor) watch() {
	s.goBackground(s.periodic)
	if s.cfg.Discover {
		s.goBackground(s.watchWindows)
	}
}

const lockPatience = 2 * time.Second

func lockDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "supervisor.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// The kernel releases the lock when this process ends, however it ends. Go opens files
	// close-on-exec, so agents do not inherit it.
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	// A child that a crashed supervisor was just starting can hold a copy of its lock for a moment.
	for end := time.Now().Add(lockPatience); errors.Is(err, syscall.EWOULDBLOCK) && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s", ErrAlreadyRunning, dir)
		}
		return nil, err
	}
	return f, nil
}

func (s *Supervisor) goBackground(f func()) {
	s.background.Add(1)
	go func() { defer s.background.Done(); f() }()
}

// Close declines pending approvals, stops owned processes, and releases the state directory.
// Detached and unmanaged processes are left alone.
func (s *Supervisor) Close() error {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return nil
	}
	s.closing = true
	runs := make([]liveRun, 0, len(s.live))
	for _, r := range s.live {
		runs = append(runs, r)
	}
	s.mu.Unlock()
	for _, r := range runs {
		r.Stop("supervisor_shutdown")
	}
	s.watchers.Wait()
	if s.ipc != nil {
		_ = s.ipc.Close()
	}
	s.cancel()
	s.background.Wait()
	s.notify()
	err := errors.Join(s.Store.Close(), s.History.Close())
	// Unlock explicitly: a child being forked right now may briefly hold a copy of the descriptor,
	// which would keep the lock alive after Close.
	return errors.Join(err, syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN), s.lock.Close())
}

// Subscribe returns a channel that receives a value after something changed. Signals are coalesced;
// subscribers read what changed from the store.
func (s *Supervisor) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.subs[ch] = true
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}

func (s *Supervisor) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Supervisor) handleHook(ctx context.Context, env ipc.HookEnvelope) error {
	s.mu.Lock()
	rctx, ok := s.hookCtx[env.SupervisorSessionID]
	s.mu.Unlock()
	if !ok {
		return errors.New("unknown session")
	}
	ts := time.Now().UTC()
	if parsed, err := time.Parse(time.RFC3339Nano, env.OccurredAtUTC); err == nil {
		ts = parsed
	}
	for _, ev := range replay.MapClaudeHookEnvelope(rctx, env.EventName, env.Payload, ts) {
		if _, err := s.Store.IngestEvent(ctx, ev); err != nil {
			return err
		}
	}
	if env.EventName == "PostToolUse" {
		s.warnAboutEdit(rctx, env.Payload)
	}
	return nil
}

// warnAboutEdit tells the person when Claude's own file tools changed a file that runs code, or steers agents,
// when someone uses it.
func (s *Supervisor) warnAboutEdit(rctx replay.ReplayContext, payload map[string]any) {
	tool, _ := payload["tool_name"].(string)
	id, _ := payload["tool_use_id"].(string)
	input, _ := payload["tool_input"].(map[string]any)
	path, _ := input["file_path"].(string)
	if tool != "Edit" && tool != "Write" || id == "" || path == "" {
		return
	}
	if filepath.IsAbs(path) {
		rel, err := filepath.Rel(rctx.WorktreePath, path)
		if err != nil {
			return
		}
		path = rel
	}
	if guard.Runs(path) {
		s.noteChanges(rctx.SupervisorSessionID, id, "edit:"+id, runtime.Changes{}, []string{filepath.Clean(path)})
	}
}

// periodic notices detached processes that end and refreshes the list of external agents.
func (s *Supervisor) periodic() {
	tick := time.NewTicker(scanEvery)
	defer tick.Stop()
	for {
		s.Rescan()
		select {
		case <-tick.C:
		case <-s.ctx.Done():
			return
		}
	}
}

// Rescan re-checks detached sessions and external agents now.
func (s *Supervisor) Rescan() {
	s.readOwnLimits()
	if sum, err := recovery.ReconcileDetached(s.ctx, s.Store, s.inspector); err != nil {
		if s.ctx.Err() == nil {
			s.cfg.Log.Error("check detached sessions", "err", err)
		}
	} else if sum.Unknown > 0 {
		s.notify()
	}
	if !s.cfg.Discover {
		return
	}
	found, err := discovery.DiscoverExternal(s.ctx, s.Store, discovery.LinuxProcLister{}, "")
	if err != nil {
		if s.ctx.Err() == nil {
			s.observer.lose(observe.HostWSL, "lost", "The process list could not be read.")
		}
		return
	}
	s.mu.Lock()
	owned := map[int]bool{}
	for _, r := range s.live {
		owned[r.PGID()] = true
	}
	s.mu.Unlock()
	agents, claude := []ObservedAgent{}, false
	for _, d := range found {
		// Skip our own processes and their children.
		if pgid, err := syscall.Getpgid(d.PID); err == nil && owned[pgid] || d.Agent == nil {
			continue
		}
		agents = append(agents, ObservedAgent{Agent: *d.Agent, Management: d.ManagementState, SessionID: d.MatchedSession})
		claude = claude || d.Provider == Claude
	}
	var status *observe.ClaudeStatus
	if claude {
		status = s.wslClaudeStatus()
	}
	s.observer.report(observe.HostWSL, agents, status)
}

// Demo reports whether providers are simulated.
func (s *Supervisor) Demo() bool { return s.cfg.Demo }

// Approvals lists requests waiting for a person.
func (s *Supervisor) Approvals() []PendingApproval { return s.broker.List() }

// ReviewApproval opens a review of the exact request identified by digest and returns the confirmation
// that approving it needs.
func (s *Supervisor) ReviewApproval(id, digest string) (string, error) {
	if s.cfg.ObserverOnly {
		return "", ErrObserverOnly
	}
	return s.broker.Review(id, digest)
}

// DecideApproval approves once or declines the exact request identified by digest. Only approving needs
// the confirmation.
func (s *Supervisor) DecideApproval(id, digest, confirm string, approve bool) error {
	if s.cfg.ObserverOnly {
		return ErrObserverOnly
	}
	return s.broker.Decide(id, digest, confirm, approve)
}

// Provider describes an agent CLI on this machine and what this supervisor can do with it.
type Provider struct {
	ID            string                    `json:"id"`
	Name          string                    `json:"name"`
	Available     bool                      `json:"available"`
	Problem       string                    `json:"problem,omitempty"`
	OnWindows     bool                      `json:"on_windows,omitempty"` // not here, but in a Windows folder of the PATH
	Broken        bool                      `json:"broken,omitempty"`     // here, but it does not start
	Version       string                    `json:"version,omitempty"`
	TestedVersion string                    `json:"tested_version"`
	Features      []Feature                 `json:"features"`
	Reported      schema.CapabilityManifest `json:"provider_supports"`
	bin           string
}

// Feature is something the user can or cannot do with a provider here, and how well it is proven.
type Feature struct {
	Name      string `json:"name"`
	Supported bool   `json:"supported"`
	Evidence  string `json:"evidence"`
}

const (
	Claude = "claude-code"
	Codex  = "codex"

	evidenceLive = "used with a live provider"
)

// Providers returns the detected providers.
func (s *Supervisor) Providers() []Provider { return s.providers }

func (s *Supervisor) provider(id string) (Provider, bool) {
	for _, p := range s.providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

var versionRE = regexp.MustCompile(`\d+\.\d+\.\d+`)

// findProgram looks a program up in the PATH. WSL adds the Windows folders to it, below drives, and a program
// there cannot be used from Linux. It is only noted, and the search goes on.
func findProgram(path, name, drives string) (bin string, onWindows bool) {
	for _, dir := range filepath.SplitList(path) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); !filepath.IsAbs(dir) || err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}
		if strings.HasPrefix(p, drives) {
			onWindows = true
			continue
		}
		return p, false
	}
	return "", onWindows
}

func (s *Supervisor) detectProviders() []Provider {
	detect := func(p Provider, configured, name string) Provider {
		p.bin = configured
		if p.bin == "" {
			p.bin, p.OnWindows = findProgram(os.Getenv("PATH"), name, "/mnt/")
		}
		if p.bin == "" {
			p.Problem = name + " was not found in this Linux environment"
			return p
		}
		ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, p.bin, "--version")
		cmd.Env = append(os.Environ(), "PATH="+strings.Join(append(append([]string{}, s.cfg.ExtraPath...), os.Getenv("PATH")), ":"))
		if s.cfg.CodexHome != "" && p.ID == Codex {
			cmd.Env = append(cmd.Env, "CODEX_HOME="+s.cfg.CodexHome)
		}
		out, err := cmd.Output()
		if err != nil {
			p.Problem, p.Broken = "running --version failed", true
			return p
		}
		p.Version, p.Available = versionRE.FindString(string(out)), true
		return p
	}
	return []Provider{
		detect(Provider{ID: Claude, Name: "Claude Code", TestedVersion: "2.1.331", Reported: schema.ClaudeCodeObservedManifest("2.1.331"), Features: []Feature{
			{"Start a session", true, evidenceLive},
			{"Send a follow-up or resume", true, evidenceLive},
			{"Interrupt a turn", false, "headless Claude Code has no such request; stopping ends the process"},
			{"Stop the process", true, evidenceLive},
			{"Run approved commands in a sandbox", s.sandbox.Available, "tested with the real program and a scripted model"},
			{"Run approved commands without isolation", true, evidenceLive + "; only in sessions started that way"},
			{"Usage and quota", true, evidenceLive},
		}}, s.cfg.ClaudeBin, "claude"),
		detect(Provider{ID: Codex, Name: "Codex", TestedVersion: "0.177.3", Reported: schema.CodexObservedManifest("0.177.3"), Features: []Feature{
			{"Start a session", true, evidenceLive},
			{"Send a follow-up or resume", true, evidenceLive},
			{"Interrupt a turn", true, evidenceLive + "; a running command is not stopped"},
			{"Stop the process", true, evidenceLive},
			{"Approve file changes from here", true, evidenceLive},
			{"Edit files or run commands with write access", false, "its commands run without asking and can leave files that other programs act on"},
			{"Approve commands outside its sandbox", false, "such requests are refused"},
			{"Usage and quota", true, evidenceLive},
		}}, s.cfg.CodexBin, "codex"),
	}
}

// Runtime describes an isolation driver for display.
type Runtime struct {
	ID              string              `json:"id"`
	HostsLiveAgents bool                `json:"hosts_live_agents"`
	Enforces        []runtime.Guarantee `json:"enforces"`
	Note            string              `json:"note"`
}

// Runtimes lists the registered drivers.
func (s *Supervisor) Runtimes() []Runtime {
	notes := map[string]string{
		"native-agent-sandbox":  "The agent runs directly and relies on its own sandbox. The supervisor adds no isolation.",
		runtime.CommandDriverID: "Runs approved Claude Code commands, one at a time. The agent itself runs outside it.",
	}
	var out []Runtime
	for _, d := range s.drivers {
		g := d.Enforces()
		if g == nil {
			g = []runtime.Guarantee{}
		}
		out = append(out, Runtime{ID: d.ID(), HostsLiveAgents: d.HostsLiveAgents(), Enforces: g, Note: notes[d.ID()]})
	}
	return out
}
