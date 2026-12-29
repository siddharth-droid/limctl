// Package observe recognises coding agents among running processes. It holds no operating-system code,
// so the Linux supervisor and the Windows helper share one set of rules and one set of tests.
//
// Only a process's name, program path, start time and parent are used. Command lines, environment
// variables, process memory, credentials and transcripts are never read: any of them can hold secrets.
package observe

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Provider identifiers.
const (
	Claude      = "claude-code"
	Codex       = "codex"
	Antigravity = "antigravity"
)

// Hosts. A PID means something only together with its host.
const (
	HostWSL     = "wsl"
	HostWindows = "windows"
)

// Raw is one process as an operating system reports it. Path stays on the side that read it.
type Raw struct {
	PID, PPID int
	Name      string
	Path      string    // program file; empty when unreadable
	Start     string    // exact start in the system's own units; empty when unreadable
	StartedAt time.Time // the same, as a time
	Version   string
	Workspace string
}

// Confidence says how a process was recognised.
type Confidence string

const (
	High Confidence = "high" // name and a known installation path
	Low  Confidence = "low"  // name only
)

// Agent is one running agent, with its own helper processes folded into it.
type Agent struct {
	Key          string     `json:"key"` // host, PID and start time: a reused PID is a different agent
	Host         string     `json:"host"`
	PID          int        `json:"pid"`
	Provider     string     `json:"provider"`
	Kind         string     `json:"kind"` // cli | background | ide
	Confidence   Confidence `json:"confidence"`
	Version      string     `json:"version,omitempty"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	LaunchedFrom string     `json:"launched_from,omitempty"`
	Workspace    string     `json:"workspace,omitempty"`
	Helpers      int        `json:"helpers,omitempty"`
}

// rule says where a provider's program lives. Paths are compared in lower case with forward slashes.
type rule struct {
	name, path, provider, kind string
}

var rules = []rule{
	{"claude", "/.local/share/claude/versions/", Claude, "cli"},
	{"claude", "/.local/bin/claude.exe", Claude, "cli"},
	{"claude", "/node_modules/@anthropic-ai/claude-code", Claude, "cli"},
	{"claude", "/extensions/anthropic.claude-code", Claude, "ide"},
	{"codex", "/extensions/openai.chatgpt", Codex, "ide"},
	{"codex", "/packages/app-server-daemon/", Codex, "background"},
	{"codex", "/programs/openai/codex/", Codex, "cli"},
	{"codex", "/node_modules/@openai/codex", Codex, "cli"},
	{"agy", "/agy/bin/agy", Antigravity, "cli"},
	{"agy", "/.local/bin/agy", Antigravity, "cli"},
}

var byName = map[string]string{"claude": Claude, "codex": Codex, "agy": Antigravity}

// other lists programs that share an agent's name without being the agent, such as the Claude desktop app.
var other = []string{"/anthropicclaude/", "/windowsapps/claude", "/programs/claude/", "/applications/claude.app/"}

// Candidate reports whether a process name could be an agent, before anything else about it is read.
func Candidate(name string) bool { return byName[base(name)] != "" }

func base(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".exe")
}

// recognise decides which agent a process is. ok is false for anything that is not one.
func recognise(name, path string) (provider, kind string, c Confidence, ok bool) {
	n := base(name)
	if byName[n] == "" {
		return "", "", "", false
	}
	p := strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	for _, o := range other {
		if strings.Contains(p, o) {
			return "", "", "", false
		}
	}
	for _, r := range rules {
		if r.name == n && strings.Contains(p, r.path) {
			return r.provider, r.kind, High, true
		}
	}
	return byName[n], "cli", Low, true
}

var pathVersion = regexp.MustCompile(`[/\\](?:versions|releases)[/\\](\d+\.\d+\.\d+)`)

var launchers = map[string]string{
	"code": "VS Code", "cursor": "Cursor", "windsurf": "Windsurf", "antigravity": "Antigravity",
	"cmd": "Command Prompt", "powershell": "PowerShell", "pwsh": "PowerShell", "bash": "bash", "zsh": "zsh", "fish": "fish", "sh": "sh",
	"node": "Node", "explorer": "Explorer", "tmux: server": "tmux",
}

// minAge hides processes that have only just started. A version check or a status query looks like an
// agent for a moment.
const minAge = 3 * time.Second

// Agents picks the agents out of all processes on one host. Everything a process started, to any depth,
// is folded into it when it is the same provider. skip names processes whose children are not agents to
// show, such as the observer itself.
func Agents(host string, all []Raw, now time.Time, skip ...int) []Agent {
	byPID := make(map[int]Raw, len(all))
	for _, p := range all {
		byPID[p.PID] = p
	}
	// parent returns the process that really started p. A parent that is younger only reuses the PID.
	parent := func(p Raw) (Raw, bool) {
		q, ok := byPID[p.PPID]
		if !ok || q.PID == p.PID || !p.StartedAt.IsZero() && !q.StartedAt.IsZero() && q.StartedAt.After(p.StartedAt) {
			return Raw{}, false
		}
		return q, true
	}
	skipped := map[int]bool{}
	for _, pid := range skip {
		skipped[pid] = true
	}

	found := map[int]*Agent{}
	helpers := map[int]int{}
	for _, p := range all {
		provider, kind, c, ok := recognise(p.Name, p.Path)
		if !ok {
			continue
		}
		root, hidden := p.PID, skipped[p.PID]
		for q, depth := p, 0; depth < 64; depth++ {
			up, ok := parent(q)
			if !ok {
				break
			}
			if skipped[up.PID] {
				hidden = true
				break
			}
			if other, _, _, ok := recognise(up.Name, up.Path); ok && other == provider {
				root = up.PID
			}
			q = up
		}
		if hidden || !p.StartedAt.IsZero() && now.Sub(p.StartedAt) < minAge {
			continue
		}
		if root != p.PID {
			helpers[root]++
			continue
		}
		a := &Agent{Key: fmt.Sprintf("%s:%d:%s", host, p.PID, p.Start), Host: host, PID: p.PID, Provider: provider, Kind: kind, Confidence: c, Version: p.Version, Workspace: p.Workspace}
		if a.Version == "" {
			if m := pathVersion.FindStringSubmatch(p.Path); m != nil {
				a.Version = m[1]
			}
		}
		if !p.StartedAt.IsZero() {
			t := p.StartedAt.UTC()
			a.StartedAt = &t
		}
		for q, depth := p, 0; depth < 4; depth++ { // look through wrappers such as node
			up, ok := parent(q)
			if !ok {
				break
			}
			if n := launchers[base(up.Name)]; n != "" && (n != "Node" || a.LaunchedFrom == "") {
				a.LaunchedFrom = n
				if n != "Node" {
					break
				}
			}
			q = up
		}
		found[p.PID] = a
	}
	out := make([]Agent, 0, len(found))
	for pid, a := range found {
		a.Helpers = helpers[pid]
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}
