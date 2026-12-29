package supervisor

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/config"
	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
)

// ErrObserverOnly is the answer to every request that would start, continue, steer or stop an agent, or decide
// about one, when the supervisor runs as an observer.
var ErrObserverOnly = errors.New("agctl is running as an observer: it cannot start, resume or control agents, or approve anything")

// ObserverOnly reports whether this supervisor only watches. It is decided once, when it opens. Then it has no
// runtime to start an agent with, no channel on which an agent could ask it for anything, and no approvals.
func (s *Supervisor) ObserverOnly() bool { return s.cfg.ObserverOnly }

// LimitsSource says how one place reports Claude Code's limits.
type LimitsSource struct {
	On       bool       `json:"on"`
	Reading  bool       `json:"reading"`             // there has been one since they were cleared
	JumpedAt *time.Time `json:"jumped_at,omitempty"` // a report did not fit the one before
	// Problem says why nothing new can be read: "newer", stored by a later version of agctl, "damaged" or "unreadable".
	Problem string `json:"problem,omitempty"`
	// DamagedAt is when agctl set a damaged file aside and started anew.
	DamagedAt *time.Time `json:"damaged_at,omitempty"`
}

// Setup says what the observer has to work with here.
type Setup struct {
	WSL           bool                    `json:"wsl"` // this is WSL, not a Linux computer
	WindowsHelper bool                    `json:"windows_helper"`
	ClaudeLimits  map[string]LimitsSource `json:"claude_limits"` // by host
	Codex         CodexSetup              `json:"codex"`
}

// LimitsInstall says where Claude Code's limits are read from on this side.
func LimitsInstall(stateDir, agctl string) (claudelimits.Install, error) {
	claude := os.Getenv("CLAUDE_CONFIG_DIR")
	if claude == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return claudelimits.Install{}, err
		}
		claude = filepath.Join(home, ".claude")
	}
	conf, err := config.DefaultPath()
	if err != nil {
		return claudelimits.Install{}, err
	}
	return claudelimits.Install{Settings: filepath.Join(claude, "settings.json"), Program: agctl, Limits: filepath.Join(stateDir, "claude-limits.json"),
		Record: filepath.Join(filepath.Dir(conf), "claude-status-line.json"), Shell: true}, nil
}

// OnWSL reports whether this Linux runs inside Windows.
func OnWSL() bool {
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.Contains(strings.ToLower(string(b)), "microsoft")
}

// Setup returns what is known at this moment.
func (s *Supervisor) Setup() Setup {
	_, err := os.Stat(s.cfg.WindowsHelper)
	codex := s.codexSetup()
	s.limitsMu.Lock()
	defer s.limitsMu.Unlock()
	out := Setup{WSL: s.onWSL, Codex: codex, WindowsHelper: s.cfg.WindowsHelper != "" && err == nil, ClaudeLimits: map[string]LimitsSource{}}
	for _, h := range []string{observe.HostWSL, observe.HostWindows} {
		var l LimitsSource
		if k := s.limits[h]; k != nil {
			l.On = k.on
			for _, at := range k.received {
				l.Reading = l.Reading || at > k.cleared
			}
			if k.jumped > 0 {
				at := time.UnixMilli(k.jumped).UTC()
				l.JumpedAt = &at
			}
			l.Problem = k.problem
			if k.damaged > 0 {
				at := time.UnixMilli(k.damaged).UTC()
				l.DamagedAt = &at
			}
		}
		out.ClaudeLimits[h] = l
	}
	return out
}

// readOwnLimits looks at the reading of Claude Code on this side.
func (s *Supervisor) readOwnLimits() {
	in, err := LimitsInstall(s.cfg.StateDir, s.cfg.AgctlBin)
	if err != nil || s.cfg.Demo {
		return
	}
	r, err := claudelimits.Load(in.Limits)
	if err != nil {
		r = claudelimits.Reading{}
	}
	s.takeLimits(observe.HostWSL, r, in.IsOn(), claudelimits.Problem(err))
}

func limitsAccount(host string) string { return redact.OpaqueProfileID(Claude, "status-line:"+host) }

// takeLimits takes over what is new in a reading. Claude Code does not say which account its limits belong to,
// so each place gets an entry of its own, and nothing is merged.
func (s *Supervisor) takeLimits(host string, r claudelimits.Reading, on bool, problem string) {
	ctx, now, account := context.Background(), time.Now(), limitsAccount(host)
	s.limitsMu.Lock()
	defer s.limitsMu.Unlock()
	k := s.limits[host]
	if k == nil {
		k = &limitsState{received: map[string]int64{}, lower: map[string]float64{}}
		s.limits[host] = k
	}
	if problem != "" { // what was read before stays, with its age
		if k.on != on || k.problem != problem {
			k.on, k.problem = on, problem
			s.notify()
		}
		return
	}
	changed := k.on != on || k.jumped != r.JumpedAt || k.problem != "" || k.damaged != r.DamagedAt
	k.problem, k.damaged = "", r.DamagedAt
	check := func(err error) {
		if err != nil {
			s.cfg.Log.Error("store Claude Code's limits", "err", err)
		}
	}
	if r.ClearedAt > k.cleared {
		k.cleared, changed = r.ClearedAt, true
		check(s.Store.ForgetQuota(ctx, Claude, account, "", time.UnixMilli(r.ClearedAt)))
	}
	if r.JumpedAt > k.jumped { // what the other account did not report must not stand beside its numbers
		for n := range claudelimits.Windows {
			if _, has := r.Limits[n]; !has {
				check(s.Store.ForgetQuota(ctx, Claude, account, n, time.UnixMilli(r.JumpedAt)))
			}
		}
	}
	k.on, k.jumped = on, r.JumpedAt
	lower := map[string]float64{}
	for n, w := range r.Limits {
		if w.Lower != nil && w.ReceivedAt > k.cleared {
			lower[n] = *w.Lower
		}
	}
	if !maps.Equal(lower, k.lower) {
		k.lower, changed = lower, true
	}
	for _, n := range slices.Sorted(maps.Keys(r.Limits)) {
		w := r.Limits[n]
		// Not from before the readings were cleared, and not from a clock that is wrong.
		if w.ReceivedAt <= max(k.received[n], k.cleared) || w.ReceivedAt > now.Add(time.Minute).UnixMilli() || claudelimits.Windows[n] == 0 {
			continue
		}
		k.received[n], changed = w.ReceivedAt, true
		seconds, reset := int64(claudelimits.Windows[n].Seconds()), time.Unix(w.ResetsAt, 0).UTC().Format(time.RFC3339)
		// Recorded with the time it was received, so reading the same file again, even after a restart, adds nothing.
		check(s.Store.RecordQuota(ctx, Claude, schema.QuotaPayload{AccountProfileID: account, Source: "claude_status_line_" + host,
			Windows: []schema.QuotaWindow{{Bucket: "default", WindowID: n, DurationSeconds: &seconds, UtilizationPct: &w.Used, ResetsAtUTC: &reset}}}, time.UnixMilli(w.ReceivedAt)))
	}
	if changed {
		s.notify()
	}
}

// limitsState is what is known about Claude Code's status line on one host.
type limitsState struct {
	on       bool
	received map[string]int64 // newest value taken over, by limit
	jumped   int64
	cleared  int64
	damaged  int64
	problem  string
	lower    map[string]float64 // limits of which the value is uncertain, with the lower one that was reported
}

// ClearClaudeReadings forgets every reading of Claude Code's limits, here and on Windows. It touches agctl's own
// data only, and no setting of Claude Code.
func (s *Supervisor) ClearClaudeReadings(ctx context.Context) error {
	now := time.Now()
	in, err := LimitsInstall(s.cfg.StateDir, s.cfg.AgctlBin)
	if err != nil {
		return err
	}
	if err := claudelimits.Clear(in.Limits, now); err != nil {
		return ConflictError{err.Error()}
	}
	s.readOwnLimits()
	if _, err := os.Stat(s.cfg.WindowsHelper); s.cfg.WindowsHelper != "" && err == nil {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if helperCommand(ctx, s.cfg.WindowsHelper, "claude-limits", "clear").Run() != nil {
			return conflict("the readings of Claude Code on Windows could not be cleared; the others are")
		}
		s.takeLimits(observe.HostWindows, claudelimits.Reading{ClearedAt: now.UnixMilli()}, s.limitsAreOn(observe.HostWindows), "")
	}
	if err := s.Store.ForgetQuota(ctx, Claude, "", "", now); err != nil { // those of sessions started here, too
		return err
	}
	s.notify()
	return nil
}

// uncertain returns the lower value that a session reported for a limit, if it cannot be told which is newer.
func (s *Supervisor) uncertain(source, window string) *float64 {
	host, ok := strings.CutPrefix(source, "claude_status_line_")
	s.limitsMu.Lock()
	defer s.limitsMu.Unlock()
	if k := s.limits[host]; ok && k != nil {
		if v, has := k.lower[window]; has {
			return &v
		}
	}
	return nil
}

func (s *Supervisor) limitsAreOn(host string) bool {
	s.limitsMu.Lock()
	defer s.limitsMu.Unlock()
	return s.limits[host] != nil && s.limits[host].on
}
