package supervisor

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"

	"agent-supervisor/internal/adapter/codex"
	"agent-supervisor/internal/codexlimits"
	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/store"
)

const (
	codexSource        = "codex_rpc_read"
	codexWindowsSource = "codex_rpc_read_windows"
)

// CodexSetup says what is known about Codex on both sides, beyond what Provider says about the one here.
type CodexSetup struct {
	Windows string `json:"windows"` // found | broken | missing; empty: not known
	// Problems says why the last reading of a place failed, by host.
	Problems    map[string]string `json:"problems"`
	BothRead    bool              `json:"both_read"`    // the last reading got an answer from both
	SameAccount bool              `json:"same_account"` // the last reading asked both, and both named the same account
}

// codexRead is the outcome of the last "Read now".
type codexRead struct {
	problems map[string]string
	both     bool
	same     bool
}

func (s *Supervisor) setWindowsCodex(state string) {
	switch state {
	case observe.CodexFound, observe.CodexBroken, observe.CodexMissing:
	default:
		state = ""
	}
	o := s.observer
	o.mu.Lock()
	h := o.hosts[observe.HostWindows]
	changed := h.codex != state
	h.codex = state
	o.mu.Unlock()
	if changed {
		o.changed()
	}
}

func (s *Supervisor) codexSetup() CodexSetup {
	o := s.observer
	o.mu.Lock()
	out := CodexSetup{Windows: o.hosts[observe.HostWindows].codex, Problems: map[string]string{}}
	o.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for h, p := range s.codexRead.problems {
		out.Problems[h] = p
	}
	out.BothRead, out.SameAccount = s.codexRead.both, s.codexRead.same
	return out
}

// readCodex asks every Codex there is for its limits: the one here and the one on Windows, each with its own sign-in.
// They count as one account only if both say so now.
func (s *Supervisor) readCodex(ctx context.Context) error {
	ask := map[string]func() (codexlimits.Answer, error){}
	if p, _ := s.provider(Codex); p.Available {
		ask[observe.HostWSL] = func() (codexlimits.Answer, error) {
			return codex.ReadQuota(ctx, p.bin, s.cfg.CodexHome, s.cfg.ExtraPath, "")
		}
	}
	if s.codexSetup().Windows == observe.CodexFound {
		ask[observe.HostWindows] = func() (codexlimits.Answer, error) { return s.codexOnWindows(ctx) }
	}
	if len(ask) == 0 {
		return conflict("Codex is not available to agctl, neither here nor on Windows")
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	answers, problems := map[string]codexlimits.Answer{}, map[string]string{}
	for host, f := range ask {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := f()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				problems[host] = err.Error()
				return
			}
			answers[host] = a
		}()
	}
	wg.Wait()
	at := time.Now()
	for host, a := range answers {
		// The one here is filed under the account it names, as the sessions of this supervisor are. The one on Windows
		// keeps an entry of its own, whatever it names.
		a.Quota.Source = codexSource
		if host == observe.HostWindows {
			a.Quota.AccountProfileID, a.Quota.Source = redact.OpaqueProfileID(Codex, "windows"), codexWindowsSource
		} else if a.Quota.AccountProfileID == "" {
			a.Quota.AccountProfileID = redact.OpaqueProfileID(Codex, "local-default")
		}
		if err := s.Store.RecordQuota(ctx, Codex, *a.Quota, at); err != nil {
			return err
		}
	}
	here, windows := answers[observe.HostWSL].Account, answers[observe.HostWindows].Account
	s.mu.Lock()
	s.codexRead = codexRead{problems: problems, both: len(answers) == 2, same: here != "" && here == windows}
	s.mu.Unlock()
	s.notify()
	if len(answers) > 0 {
		return nil // the page shows what the other one said
	}
	var all []string
	for _, h := range []string{observe.HostWSL, observe.HostWindows} {
		if problems[h] != "" {
			all = append(all, problems[h])
		}
	}
	return ConflictError{strings.Join(all, ". ")}
}

// codexOnWindows has the Windows helper ask. It gets no input but an open pipe, whose end tells it to stop, and no
// text from here ever becomes part of a Windows command.
func (s *Supervisor) codexOnWindows(ctx context.Context) (codexlimits.Answer, error) {
	var none codexlimits.Answer
	if _, err := os.Stat(s.cfg.WindowsHelper); s.cfg.WindowsHelper == "" || err != nil {
		return none, conflict("The Windows helper, agctl-winobserve.exe, is not next to agctl")
	}
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	cmd := helperCommand(ctx, s.cfg.WindowsHelper, "codex-quota")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return none, err
	}
	defer stdin.Close()
	cmd.Cancel = stdin.Close // the helper then ends, and Codex with it; WaitDelay kills it if it does not
	var problem strings.Builder
	cmd.Stderr = &problem
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return none, conflict("Codex on Windows did not answer in time")
	}
	if err != nil {
		msg, _, _ := strings.Cut(strings.TrimSpace(problem.String()), "\n")
		if msg == "" {
			msg = "Codex on Windows could not be asked"
		}
		return none, ConflictError{redact.TruncateSummary(msg, 200)}
	}
	var a codexlimits.Answer
	if json.Unmarshal(out, &a) != nil || a.Problem == "" && (a.Quota == nil || len(a.Quota.Windows) == 0) {
		return none, conflict("The Windows helper sent something unreadable")
	}
	if a.Problem != "" {
		return none, ConflictError{redact.TruncateSummary(a.Problem, 300)}
	}
	return a, nil
}

// codexReadings leaves out what a newer reading of the same place no longer reports, for example after another sign-in,
// and the second copy of an account that both places just named.
func (s *Supervisor) codexReadings(recs []store.QuotaRecord) []store.QuotaRecord {
	same := s.codexSetup().SameAccount
	newest := map[string]string{}
	at := func(v string) time.Time { t, _ := time.Parse(time.RFC3339Nano, v); return t }
	for _, r := range recs {
		if at(r.ObservedAtUTC).After(at(newest[r.Source])) {
			newest[r.Source] = r.ObservedAtUTC
		}
	}
	out := recs[:0:0]
	for _, r := range recs {
		read := r.Source == codexSource || r.Source == codexWindowsSource
		if read && r.ObservedAtUTC != newest[r.Source] || same && r.Source == codexWindowsSource {
			continue
		}
		out = append(out, r)
	}
	return out
}
