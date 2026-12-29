package discovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/recovery"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// ProcessInfo holds strictly non-sensitive OS process metadata.
// Raw command-line arguments, environment variables, auth files, and transcripts are NEVER collected.
type ProcessInfo struct {
	PID        int
	Comm       string // executable basename only (e.g., "claude", "codex")
	StartTicks int64
	CWD        string // optional; empty if unreadable
	Agent      *observe.Agent
}

// ProcessLister abstracts read-only OS process enumeration for safe, portable testing.
type ProcessLister interface {
	CurrentBootID() (string, error)
	ListAgentCandidates() ([]ProcessInfo, error)
}

// DiscoveredSession is a best-effort, read-only classification of an observed local agent process.
type DiscoveredSession struct {
	PID             int
	Provider        string
	WorktreePath    string
	ManagementState schema.ManagementState // managed | partially_managed | unmanaged | unknown
	Provenance      schema.Provenance      // always "inferred" for external discovery
	MatchedSession  string                 // supervisor session_id if managed/partially_managed
	Note            string
	Agent           *observe.Agent // how it was recognised; nil from listers that do not say
}

// LinuxProcLister performs strictly read-only inspection of /proc/<pid>/{stat,exe,cwd}.
// It NEVER reads /proc/<pid>/cmdline, /proc/<pid>/environ, ~/.claude, or ~/.codex.
type LinuxProcLister struct{}

func (LinuxProcLister) CurrentBootID() (string, error) {
	return recovery.LinuxProcInspector{}.CurrentBootID()
}

// ListAgentCandidates finds agents by name and program path, with their own helper processes folded in.
// Processes that this program started are left out.
func (LinuxProcLister) ListAgentCandidates() ([]ProcessInfo, error) {
	booted, err := bootTime()
	if err != nil {
		return nil, err
	}
	bootID, _ := recovery.LinuxProcInspector{}.CurrentBootID()
	var all []observe.Raw
	ticks := map[int]int64{}
	for pid, p := range recovery.Processes() {
		r := observe.Raw{PID: pid, PPID: p.PPID, Name: p.Name, Start: fmt.Sprintf("%.8s-%d", bootID, p.StartTicks), StartedAt: booted.Add(time.Duration(p.StartTicks) * time.Second / ticksPerSecond)}
		if observe.Candidate(p.Name) {
			r.Path, _ = os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
			r.Workspace, _ = os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
			ticks[pid] = p.StartTicks
		}
		all = append(all, r)
	}
	var out []ProcessInfo
	for _, a := range observe.Agents(observe.HostWSL, all, time.Now(), os.Getpid()) {
		out = append(out, ProcessInfo{PID: a.PID, StartTicks: ticks[a.PID], CWD: a.Workspace, Agent: &a})
	}
	return out, nil
}

const ticksPerSecond = 100 // USER_HZ, fixed on every Linux platform Go supports

func bootTime() (time.Time, error) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return time.Unix(n, 0), err
		}
	}
	return time.Time{}, errors.New("no boot time in /proc/stat")
}

func providerFromComm(comm string) string {
	switch strings.ToLower(strings.TrimSpace(comm)) {
	case "claude":
		return "claude-code"
	case "codex":
		return "codex"
	default:
		return "unknown"
	}
}

// DiscoverExternal is an optional, best-effort, strictly read-only scan comparing observed local
// claude/codex processes against managed sessions in SQLite. It never attaches to or signals any process.
func DiscoverExternal(ctx context.Context, st *store.SQLiteStore, lister ProcessLister, allowedRootPrefix string) ([]DiscoveredSession, error) {
	bootID, _ := lister.CurrentBootID()
	candidates, err := lister.ListAgentCandidates()
	if err != nil {
		return nil, err
	}
	managedSessions, err := st.ListNonTerminalSessions(ctx)
	if err != nil {
		return nil, err
	}

	var results []DiscoveredSession
	for _, p := range candidates {
		// Optional scope guard so tests/users can restrict discovery strictly to disposable fixture roots.
		if allowedRootPrefix != "" && p.CWD != "" && !strings.HasPrefix(filepath.Clean(p.CWD), filepath.Clean(allowedRootPrefix)) {
			continue
		}
		prov := providerFromComm(p.Comm)
		if p.Agent != nil {
			prov = p.Agent.Provider
		}
		if prov == "unknown" {
			results = append(results, DiscoveredSession{
				Agent:           p.Agent,
				PID:             p.PID,
				Provider:        "unknown",
				WorktreePath:    p.CWD,
				ManagementState: schema.ManagementUnknown,
				Provenance:      schema.ProvenanceInferred,
				Note:            "ambiguous_executable_name",
			})
			continue
		}

		// 1. Exact identity match (PID + StartTicks + BootID) -> managed
		matchedManaged := false
		for _, s := range managedSessions {
			if s.PID != nil && *s.PID == p.PID &&
				s.ProcessStartTicks != nil && *s.ProcessStartTicks == p.StartTicks &&
				s.ProcessBootID != nil && *s.ProcessBootID == bootID {
				results = append(results, DiscoveredSession{
					Agent:           p.Agent,
					PID:             p.PID,
					Provider:        prov,
					WorktreePath:    p.CWD,
					ManagementState: schema.ManagementManaged,
					Provenance:      schema.ProvenanceObserved,
					MatchedSession:  s.SessionID,
					Note:            "exact_process_identity_match",
				})
				matchedManaged = true
				break
			}
		}
		if matchedManaged {
			continue
		}

		// 2. Unreadable CWD -> cannot verify workspace ownership -> unknown
		if p.CWD == "" {
			results = append(results, DiscoveredSession{
				Agent:           p.Agent,
				PID:             p.PID,
				Provider:        prov,
				ManagementState: schema.ManagementUnknown,
				Provenance:      schema.ProvenanceInferred,
				Note:            "cwd_unreadable",
			})
			continue
		}

		// 3. Same provider + worktree as a tracked session without matching PID -> partially_managed
		matchedPartial := false
		for _, s := range managedSessions {
			if s.Provider == prov && filepath.Clean(s.WorktreePath) == filepath.Clean(p.CWD) {
				results = append(results, DiscoveredSession{
					Agent:           p.Agent,
					PID:             p.PID,
					Provider:        prov,
					WorktreePath:    p.CWD,
					ManagementState: schema.ManagementPartiallyManaged,
					Provenance:      schema.ProvenanceInferred,
					MatchedSession:  s.SessionID,
					Note:            "worktree_matches_tracked_session_but_pid_unowned",
				})
				matchedPartial = true
				break
			}
		}
		if matchedPartial {
			continue
		}

		// 4. External process outside supervisor tracking -> unmanaged
		results = append(results, DiscoveredSession{
			Agent:           p.Agent,
			PID:             p.PID,
			Provider:        prov,
			WorktreePath:    p.CWD,
			ManagementState: schema.ManagementUnmanaged,
			Provenance:      schema.ProvenanceInferred,
			Note:            "external_process_outside_supervisor",
		})
	}
	return results, nil
}
