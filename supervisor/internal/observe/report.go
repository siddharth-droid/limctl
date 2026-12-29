package observe

import (
	"agent-supervisor/internal/claudelimits"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// Protocol is the version of the lines the Windows helper writes.
const Protocol = 2

// Report is one line from the Windows helper: everything it sees at one moment.
type Report struct {
	Protocol int           `json:"protocol"`
	Agents   []Agent       `json:"agents"`
	Claude   *ClaudeStatus `json:"claude,omitempty"` // only when the user turned it on
	Error    string        `json:"error,omitempty"`
	// Limits is the last reading that Claude Code on Windows gave to its status line, and LimitsOn whether that
	// is set up there.
	Limits   *claudelimits.Reading `json:"limits,omitempty"`
	LimitsOn bool                  `json:"limits_on,omitempty"`
	// LimitsProblem says why there is no reading although there is a file, see claudelimits.Problem.
	LimitsProblem string `json:"limits_problem,omitempty"`
	Codex         string `json:"codex,omitempty"` // whether it is installed on Windows, running or not
}

// What Report.Codex can say.
const (
	CodexFound   = "found"
	CodexBroken  = "broken" // npm has it installed without its program
	CodexMissing = "missing"
)

// Request is one line to the Windows helper.
type Request struct {
	ClaudeStatus bool `json:"claude_status"`
}

// ClaudeStatus is what `claude agents --json` said.
type ClaudeStatus struct {
	At       time.Time       `json:"at"`
	Sessions []ClaudeSession `json:"sessions"`
	Error    string          `json:"error,omitempty"`
}

// StatusLimit is how long Claude Code may take to list its sessions. On a busy computer it needs seconds. It is ended
// after that, but it may be renewing its login just then, and a renewal that is cut off could cost the user the login.
// So the limit is far beyond what it ever needs.
const StatusLimit = 2 * time.Minute

// StatusPause is how long to wait after a listing that took this long, so that asking never uses more
// than a small share of the computer, least of all when it is already busy.
func StatusPause(took time.Duration) time.Duration {
	return min(max(5*took, 15*time.Second), time.Minute)
}

// ClaudeSession is one session Claude Code reports about itself. Its name is left out on purpose, because
// Claude derives names from prompts.
type ClaudeSession struct {
	PID        int    `json:"pid"`
	Workspace  string `json:"workspace"`
	Status     string `json:"status"` // busy | idle | waiting | unknown
	WaitingFor string `json:"waiting_for,omitempty"`
}

var waitReasons = map[string]bool{"permission prompt": true, "input needed": true, "sandbox request": true, "worker request": true, "dialog open": true}

// ParseClaudeAgents reads the output of `claude agents --json`. Values it does not know become "unknown"
// instead of being passed on.
func ParseClaudeAgents(b []byte) ([]ClaudeSession, error) {
	var in []struct {
		PID        int    `json:"pid"`
		CWD        string `json:"cwd"`
		Status     string `json:"status"`
		WaitingFor string `json:"waitingFor"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, errors.New("Claude Code's session list has a format this version does not know")
	}
	out := []ClaudeSession{}
	for _, s := range in {
		if s.PID <= 0 {
			continue // a finished background session
		}
		c := ClaudeSession{PID: s.PID, Workspace: s.CWD, Status: "unknown"}
		switch s.Status {
		case "busy", "idle", "waiting":
			c.Status = s.Status
		}
		if waitReasons[s.WaitingFor] {
			c.WaitingFor = s.WaitingFor
		}
		out = append(out, c)
	}
	return out, nil
}

// QuotaWindow is one limit Antigravity reported.
type QuotaWindow struct {
	Bucket      string  `json:"bucket"`
	Window      string  `json:"window"`
	Seconds     int64   `json:"seconds,omitempty"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    string  `json:"resets_at,omitempty"`
}

// ParseAntigravityUsage reads the output of `agy usage --json`. The format is not documented; this follows
// what version 1.6.3 prints and refuses anything else, so a change shows up as an error, not a wrong number.
func ParseAntigravityUsage(b []byte) ([]QuotaWindow, error) {
	var in struct {
		Status  string `json:"status"`
		Turns   *int   `json:"num_turns"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						ID        string   `json:"id"`
						Window    string   `json:"window"`
						Remaining *float64 `json:"remaining_fraction"`
						Reset     string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, errors.New("Antigravity's usage report has a format this version does not know")
	}
	if in.Status != "SUCCESS" || in.Command.Name != "usage" {
		return nil, errors.New("Antigravity did not return a usage report; check that agy is signed in")
	}
	var out []QuotaWindow
	for _, g := range in.Command.Data.Groups {
		for _, q := range g.Buckets {
			if q.ID == "" || g.Name == "" || q.Remaining == nil || math.IsNaN(*q.Remaining) || *q.Remaining < 0 || *q.Remaining > 1 {
				continue // a limit counted in units has no percentage, and inventing one would mislead
			}
			w := QuotaWindow{Bucket: g.Name, Window: q.ID, Seconds: map[string]int64{"5h": 5 * 3600, "weekly": 7 * 86400}[q.Window], UsedPercent: math.Round((1-*q.Remaining)*1000) / 10}
			if t, err := time.Parse(time.RFC3339, q.Reset); err == nil {
				w.ResetsAt = t.UTC().Format(time.RFC3339)
			}
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("Antigravity's usage report held no percentages")
	}
	if in.Turns == nil || *in.Turns != 0 {
		return out, fmt.Errorf("Antigravity reported a model turn while reading quota")
	}
	return out, nil
}
