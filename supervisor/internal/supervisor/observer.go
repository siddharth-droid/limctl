package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// Antigravity can be observed, but this supervisor does not run it.
const Antigravity = observe.Antigravity

const (
	prefClaudeStatus = "observe_claude_status"
	scanEvery        = 10 * time.Second
	// An older status says nothing about now. The longest wait between two is a pause and a slow answer.
	statusFresh   = 90 * time.Second
	helperSilence = 20 * time.Second
	quotaReadGap  = 30 * time.Second
)

// ObservedAgent is an agent this supervisor did not start. It is a description only: nothing here, or
// anywhere else, accepts one as the target of a control.
type ObservedAgent struct {
	observe.Agent
	Management schema.ManagementState `json:"management"`
	SessionID  string                 `json:"session_id,omitempty"`
	FirstSeen  time.Time              `json:"first_seen"`
	LastSeen   time.Time              `json:"last_seen"`
	Activity   *Activity              `json:"activity"` // nil: unknown. A running process proves nothing about work.
}

// Activity is what the agent said about itself.
type Activity struct {
	Status     string    `json:"status"` // busy | idle | waiting | unknown
	WaitingFor string    `json:"waiting_for,omitempty"`
	At         time.Time `json:"at"`
	Source     string    `json:"source"`
}

// HostWatch says how well one side of the machine can be seen.
type HostWatch struct {
	State  string     `json:"state"` // live | starting | off | lost
	Reason string     `json:"reason,omitempty"`
	SeenAt *time.Time `json:"seen_at,omitempty"`
}

// Observation is everything known about agents started elsewhere.
type Observation struct {
	Enabled      bool            `json:"enabled"`
	Agents       []ObservedAgent `json:"agents"`
	WSL          HostWatch       `json:"wsl"`
	Windows      HostWatch       `json:"windows"`
	ClaudeStatus bool            `json:"claude_status"` // the user turned status reading on
	ClaudeError  string          `json:"claude_error,omitempty"`
	ClaudeAsked  bool            `json:"claude_asked"` // it has answered at least once since it was turned on
}

// observer merges what the two sides report.
type observer struct {
	mu      sync.Mutex
	changed func()
	now     func() time.Time
	enabled bool
	want    bool // read Claude's own status
	hosts   map[string]*hostView
	first   map[string]time.Time // by agent key
	request chan struct{}        // the wanted status changed

	// Claude Code in WSL. Asking it runs beside the scans, because it can take seconds.
	wslStatus *observe.ClaudeStatus
	asking    bool
	next      time.Time
}

type hostView struct {
	watch  HostWatch
	agents []ObservedAgent
	claude *observe.ClaudeStatus
	codex  string // on Windows: whether it is installed
}

func newObserver(enabled, want bool, changed func()) *observer {
	state := HostWatch{State: "starting"}
	if !enabled {
		state = HostWatch{State: "off", Reason: "Detection is turned off."}
	}
	return &observer{changed: changed, now: time.Now, enabled: enabled, want: want, first: map[string]time.Time{}, request: make(chan struct{}, 1),
		hosts: map[string]*hostView{observe.HostWSL: {watch: state}, observe.HostWindows: {watch: state}}}
}

// report records one successful scan of a host.
func (o *observer) report(host string, agents []ObservedAgent, claude *observe.ClaudeStatus) {
	o.mu.Lock()
	h, now := o.hosts[host], o.now().UTC()
	before := h.signature()
	keep := map[string]bool{}
	for i := range agents {
		a := &agents[i]
		if o.first[a.Key].IsZero() {
			o.first[a.Key] = now
		}
		a.FirstSeen, a.LastSeen, a.Activity = o.first[a.Key], now, nil
		keep[a.Key] = true
	}
	for _, a := range h.agents {
		if !keep[a.Key] {
			delete(o.first, a.Key)
		}
	}
	if !o.want {
		claude = nil
	}
	if claude != nil && claude.Error == "" && now.Sub(claude.At) <= statusFresh {
		for i := range agents {
			a := &agents[i]
			for _, c := range claude.Sessions {
				// The list was made after the process started, or it describes an earlier owner of the PID.
				if a.Provider != observe.Claude || c.PID != a.PID || a.StartedAt != nil && a.StartedAt.After(claude.At) {
					continue
				}
				a.Activity = &Activity{Status: c.Status, WaitingFor: c.WaitingFor, At: claude.At, Source: "claude agents"}
				if a.Workspace == "" {
					a.Workspace = c.Workspace
				}
			}
		}
	}
	h.agents, h.claude = agents, claude
	h.watch = HostWatch{State: "live", SeenAt: &now}
	after := h.signature()
	o.mu.Unlock()
	if before != after {
		o.changed()
	}
}

// lose forgets a host's agents: without a watcher, nothing is known about them any more.
func (o *observer) lose(host, state, reason string) {
	o.mu.Lock()
	h := o.hosts[host]
	before := h.signature()
	for _, a := range h.agents {
		delete(o.first, a.Key)
	}
	h.agents, h.claude, h.codex = nil, nil, ""
	h.watch.State, h.watch.Reason = state, reason // SeenAt stays, to show when it was last known
	after := h.signature()
	o.mu.Unlock()
	if before != after {
		o.changed()
	}
}

func (h *hostView) signature() string {
	var b strings.Builder
	fmt.Fprint(&b, h.watch.State, h.watch.Reason, h.codex)
	for _, a := range h.agents {
		fmt.Fprint(&b, "|", a.Key, a.Management, a.SessionID, a.Workspace, a.Helpers)
		if a.Activity != nil {
			fmt.Fprint(&b, a.Activity.Status, a.Activity.WaitingFor)
		}
	}
	if h.claude != nil {
		b.WriteString("|asked" + h.claude.Error)
	}
	return b.String()
}

func (o *observer) view() Observation {
	o.mu.Lock()
	defer o.mu.Unlock()
	w, x := o.hosts[observe.HostWSL], o.hosts[observe.HostWindows]
	v := Observation{Enabled: o.enabled, Agents: []ObservedAgent{}, WSL: w.watch, Windows: x.watch, ClaudeStatus: o.want}
	for _, h := range []*hostView{x, w} {
		for _, a := range h.agents {
			if a.Activity != nil && o.now().Sub(a.Activity.At) > statusFresh {
				a.Activity = nil
			}
			v.Agents = append(v.Agents, a)
		}
		v.ClaudeAsked = v.ClaudeAsked || h.claude != nil
		if h.claude != nil && h.claude.Error != "" {
			v.ClaudeError = h.claude.Error
		}
	}
	return v
}

func (o *observer) wanted() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.want
}

// Observed returns agents not started by this supervisor.
func (s *Supervisor) Observed() Observation { return s.observer.view() }

// SetClaudeStatus turns reading of Claude Code's own session list on or off, and remembers the choice.
func (s *Supervisor) SetClaudeStatus(on bool) error {
	if err := s.History.SetFlag(prefClaudeStatus, on); err != nil {
		return err
	}
	o := s.observer
	o.mu.Lock()
	o.want, o.next, o.wslStatus = on, time.Time{}, nil
	if !on {
		for _, h := range o.hosts {
			h.claude = nil
			for i := range h.agents {
				h.agents[i].Activity = nil
				if h.agents[i].Host == observe.HostWindows {
					h.agents[i].Workspace = "" // it came from the same list
				}
			}
		}
	}
	o.mu.Unlock()
	select {
	case o.request <- struct{}{}:
	default:
	}
	s.notify()
	return nil
}

// ---- Windows

// watchWindows keeps the helper running for as long as the supervisor lives.
func (s *Supervisor) watchWindows() {
	if _, err := os.Stat(s.cfg.WindowsHelper); s.cfg.WindowsHelper == "" || err != nil {
		s.observer.lose(observe.HostWindows, "off", "The Windows helper, agctl-winobserve.exe, is not next to agctl.")
		return
	}
	// Pdeathsig, below, fires when the starting thread ends, so that thread must last as long as the helper.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for wait := 5 * time.Second; s.ctx.Err() == nil; wait = min(wait*2, time.Minute) {
		began := time.Now()
		err := s.runHelper()
		if s.ctx.Err() != nil {
			return
		}
		if time.Since(began) > time.Minute {
			wait = 5 * time.Second
		}
		s.observer.lose(observe.HostWindows, "lost", err.Error()+" Trying again.")
		select {
		case <-time.After(wait):
		case <-s.ctx.Done():
		}
	}
}

// runHelper runs the helper once and returns why it ended. The helper ends by itself when its stdin
// closes, which also happens if this supervisor is killed or WSL shuts down.
func (s *Supervisor) runHelper() error {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	cmd := helperCommand(ctx, s.cfg.WindowsHelper, "watch")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	// If this supervisor is killed, WSL would keep its side of the helper around for ever.
	cmd.SysProcAttr.Pdeathsig = syscall.SIGTERM
	cmd.Cancel = stdin.Close // the helper then ends by itself; WaitDelay kills it if it does not
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return errors.New("Windows programs cannot be started from WSL here.")
	}
	silence := time.AfterFunc(helperSilence, cancel)
	defer func() { silence.Stop(); _ = stdin.Close(); cancel(); _ = cmd.Wait() }()

	ask := json.NewEncoder(stdin)
	_ = ask.Encode(observe.Request{ClaudeStatus: s.observer.wanted()})
	go func() {
		for {
			select {
			case <-s.observer.request:
				_ = ask.Encode(observe.Request{ClaudeStatus: s.observer.wanted()})
			case <-ctx.Done():
				return
			}
		}
	}()

	in := bufio.NewScanner(stdout)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		var r observe.Report
		if err := json.Unmarshal(in.Bytes(), &r); err != nil {
			return errors.New("The Windows helper sent something unreadable.")
		}
		if r.Protocol != observe.Protocol {
			return errors.New("The Windows helper is from another version of agctl. Install agctl again, so that both programs come from the same archive, and restart it.")
		}
		silence.Reset(helperSilence)
		if r.Error != "" {
			s.observer.lose(observe.HostWindows, "lost", "Windows did not list its processes.")
			continue
		}
		agents := make([]ObservedAgent, 0, len(r.Agents))
		for _, a := range r.Agents {
			if a.Host != observe.HostWindows || !strings.HasPrefix(a.Key, observe.HostWindows+":") {
				continue
			}
			// This supervisor starts agents in WSL only, so a Windows process is never one of its own.
			agents = append(agents, ObservedAgent{Agent: a, Management: schema.ManagementUnmanaged})
		}
		s.observer.report(observe.HostWindows, agents, r.Claude)
		s.setWindowsCodex(r.Codex)
		if r.Limits == nil {
			r.Limits = &claudelimits.Reading{}
		}
		s.takeLimits(observe.HostWindows, *r.Limits, r.LimitsOn, r.LimitsProblem)
	}
	if ctx.Err() != nil {
		return errors.New("The Windows helper stopped answering.")
	}
	return errors.New("The Windows helper ended.")
}

func helperCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = "/" // the supervisor's own directory may not exist on Windows
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// ---- Claude Code in WSL

// wslClaudeStatus returns the latest answer and asks for a new one when it is time.
func (s *Supervisor) wslClaudeStatus() *observe.ClaudeStatus {
	o := s.observer
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.want && !o.asking && !o.now().Before(o.next) {
		o.asking = true
		s.goBackground(func() {
			began := time.Now()
			st := s.claudeStatus()
			o.mu.Lock()
			o.asking, o.next = false, o.now().Add(observe.StatusPause(time.Since(began)))
			if o.want {
				o.wslStatus = st
			}
			o.mu.Unlock()
		})
	}
	return o.wslStatus
}

// claudeStatus asks the Claude Code installed in WSL for its sessions.
func (s *Supervisor) claudeStatus() *observe.ClaudeStatus {
	st := &observe.ClaudeStatus{At: time.Now().UTC()}
	p, ok := s.provider(Claude)
	if !ok || !p.Available {
		st.Error = "Claude Code was not found in WSL"
		return st
	}
	ctx, cancel := context.WithTimeout(s.ctx, observe.StatusLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.bin, "agents", "--json")
	cmd.Dir, cmd.WaitDelay = os.TempDir(), 10*time.Second
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) } // it may be renewing its login: let it finish
	out, err := cmd.Output()
	if err != nil {
		st.Error = "Claude Code did not list its sessions"
		return st
	}
	if st.Sessions, err = observe.ParseClaudeAgents(out); err != nil {
		st.Error = err.Error()
	}
	return st
}

// ---- Quota on request

// ReadQuota refreshes one provider's account limits because the user asked. It never starts a model turn.
func (s *Supervisor) ReadQuota(ctx context.Context, provider string) error {
	switch provider {
	case Codex, Antigravity:
	case Claude:
		return invalid("Claude Code cannot be asked for its limits. It shows them to its status line, see: agctl claude-limits")
	default:
		return invalid("unknown provider")
	}
	s.mu.Lock()
	if last := s.quotaRead[provider]; time.Since(last) < quotaReadGap {
		s.mu.Unlock()
		return conflict("%s limits were just requested; try again in a moment", provider)
	}
	s.quotaRead[provider] = time.Now()
	s.mu.Unlock()

	if provider == Codex {
		return s.readCodex(ctx)
	}
	w, err := s.antigravityQuota(ctx)
	if err != nil {
		return err
	}
	q := schema.QuotaPayload{AccountProfileID: redact.OpaqueProfileID(provider, "local-default"), Source: "agy_usage", Windows: w}
	if err := s.Store.RecordQuota(ctx, provider, q, time.Now()); err != nil {
		return err
	}
	s.notify()
	return nil
}

func (s *Supervisor) antigravityQuota(ctx context.Context) ([]schema.QuotaWindow, error) {
	if _, err := os.Stat(s.cfg.WindowsHelper); s.cfg.WindowsHelper == "" || err != nil {
		return nil, conflict("reading Antigravity's limits needs the Windows helper, which is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var problem strings.Builder
	cmd := helperCommand(ctx, s.cfg.WindowsHelper, "antigravity-quota")
	cmd.Stderr = &problem
	out, err := cmd.Output()
	if err != nil {
		msg, _, _ := strings.Cut(strings.TrimSpace(problem.String()), "\n")
		if msg == "" {
			msg = "Antigravity's limits could not be read"
		}
		return nil, ConflictError{redact.TruncateSummary(msg, 200)}
	}
	var in []observe.QuotaWindow
	if json.Unmarshal(out, &in) != nil || len(in) == 0 {
		return nil, conflict("Antigravity's limits could not be read")
	}
	var w []schema.QuotaWindow
	for _, x := range in {
		q := schema.QuotaWindow{Bucket: x.Bucket, WindowID: x.Window, UtilizationPct: &x.UsedPercent}
		if x.Seconds > 0 {
			q.DurationSeconds = &x.Seconds
		}
		if x.ResetsAt != "" {
			q.ResetsAtUTC = &x.ResetsAt
		}
		w = append(w, q)
	}
	return w, nil
}

// QuotaHistory returns earlier readings, thinned to one per window and quarter of an hour.
func (s *Supervisor) QuotaHistory(ctx context.Context, since time.Duration) ([]store.QuotaPoint, error) {
	return s.Store.QuotaHistory(ctx, time.Now().Add(-since), 15*time.Minute)
}
