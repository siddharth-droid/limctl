package approval

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"agent-supervisor/internal/guard"
)

// View is everything a person needs to judge one request. All text comes from the agent or provider
// and is untrusted: display it literally.
type View struct {
	ActionType string       `json:"action_type"`
	Command    string       `json:"command,omitempty"`
	CWD        string       `json:"cwd,omitempty"`
	Reason     string       `json:"reason,omitempty"`
	Changes    []FileChange `json:"changes,omitempty"`
	// Isolation is what limits the operation if approved: "sandbox" for the supervisor's own, "none", or
	// "unknown" when the provider does not say.
	Isolation string `json:"isolation"`
	// The rest is set only for "sandbox".
	Runtime    string   `json:"runtime,omitempty"`
	Network    string   `json:"network,omitempty"`
	Toolchains []string `json:"toolchains,omitempty"`
	Seconds    int      `json:"seconds,omitempty"`
	MemoryMB   int      `json:"memory_mb,omitempty"` // 0: not limited
	Processes  int      `json:"processes,omitempty"`
}

// FileChange is one proposed edit.
type FileChange struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	MovePath string `json:"move_path,omitempty"`
	Diff     string `json:"diff"`
	// RunsLater marks a file that runs code, or steers an agent, when someone uses it.
	RunsLater bool `json:"runs_later,omitempty"`
}

const maxViewBytes = 48 << 10

// Fields that never widen what "approve once" allows. Proposed policy amendments are listed because
// approving once does not accept them.
var harmlessFields = map[string]bool{
	"approvalId": true, "commandActions": true, "itemId": true, "startedAtMs": true, "threadId": true, "turnId": true,
	"proposedExecpolicyAmendment": true, "proposedNetworkPolicyAmendments": true,
}

// Describe returns the exact scope of a request, or an error if it cannot be shown completely and
// faithfully. Any field it does not understand is an error, because it might change the scope.
func Describe(r Request) (View, error) {
	if r.Provider == "claude-code" {
		return describeClaude(r)
	}
	v := View{ActionType: r.ActionType, Isolation: "unknown"}
	understood := map[string]bool{"reason": true}
	switch r.ActionType {
	case ActionCommand:
		understood["command"], understood["cwd"] = true, true
		if k, ok := r.Params["kind"]; ok && k != nil && k != "command" {
			return v, errors.New("this kind of command approval is not supported")
		}
		understood["kind"] = true
		v.Command, _ = r.Params["command"].(string)
		v.CWD, _ = r.Params["cwd"].(string)
		if strings.TrimSpace(v.Command) == "" || v.CWD == "" {
			return v, errors.New("the request does not state its command and directory")
		}
	case ActionFileChange:
		list, _ := r.Context["changes"].([]any)
		root, _ := r.Context["root"].(string)
		later := func(p string) bool {
			rel, err := filepath.Rel(root, p)
			return p != "" && err == nil && guard.Runs(rel)
		}
		for _, c := range list {
			m, _ := c.(map[string]any)
			kind, _ := m["kind"].(map[string]any)
			var fc FileChange
			fc.Path, _ = m["path"].(string)
			fc.Diff, _ = m["diff"].(string)
			fc.Kind, _ = kind["type"].(string)
			fc.MovePath, _ = kind["move_path"].(string)
			if fc.Path == "" || fc.Kind == "" || (fc.Diff == "" && fc.Kind != "delete" && fc.MovePath == "") {
				return v, errors.New("a proposed change is incomplete")
			}
			if fc.Kind != "add" && fc.Kind != "update" && fc.Kind != "delete" {
				return v, fmt.Errorf("this kind of change is not known: %.40q", fc.Kind)
			}
			fc.RunsLater = later(fc.Path) || later(fc.MovePath)
			v.Changes = append(v.Changes, fc)
		}
		if len(v.Changes) == 0 {
			return v, errors.New("the proposed changes are not known")
		}
	default:
		return v, errors.New("this request type cannot be displayed")
	}
	// Codex 0.177.3 sends both of these on ordinary requests; the second is missing from its schema.
	if env, ok := r.Params["environmentId"]; ok && env != nil && env != "local" {
		return v, errors.New("the request targets another environment")
	}
	if offered, ok := r.Params["availableDecisions"].([]any); ok && !slices.Contains(offered, any("accept")) {
		return v, errors.New("the request cannot be approved just once")
	}
	understood["environmentId"], understood["availableDecisions"] = true, true
	v.Reason, _ = r.Params["reason"].(string)
	for k, val := range r.Params {
		if val != nil && !understood[k] && !harmlessFields[k] {
			return v, fmt.Errorf("the request has a field this version does not understand: %.40q", k)
		}
	}

	return v, faithful(v)
}

// describeClaude handles the input of Claude Code's Bash tool, as given to its PreToolUse hook.
func describeClaude(r Request) (View, error) {
	v := View{ActionType: r.ActionType, Isolation: "none"}
	if r.ActionType != ActionCommand {
		return v, errors.New("this request type cannot be displayed")
	}
	v.Command, _ = r.Params["command"].(string)
	v.Reason, _ = r.Params["description"].(string)
	v.CWD, _ = r.Context["cwd"].(string)
	if strings.TrimSpace(v.Command) == "" || v.CWD == "" {
		return v, errors.New("the request does not state its command and directory")
	}
	policy, isolated := r.Context["policy"].(map[string]any)
	if isolated {
		v.Isolation = "sandbox"
		v.Runtime, _ = policy["runtime"].(string)
		v.Network, _ = policy["network"].(string)
		seconds, _ := policy["seconds"].(float64)
		v.Seconds = int(seconds)
		memory, hasMemory := policy["memory_mb"].(float64)
		processes, hasProcesses := policy["processes"].(float64)
		v.MemoryMB, v.Processes = int(memory), int(processes)
		list, _ := policy["toolchains"].([]any)
		for _, t := range list {
			p, _ := t.(string)
			v.Toolchains = append(v.Toolchains, p)
		}
		if v.Runtime == "" || v.Network != "none" || v.Seconds < 1 || policy["workspace"] != v.CWD || len(policy) != 8 || !hasMemory || !hasProcesses || policy["git"] != "read_only" {
			return v, errors.New("the request does not state its limits")
		}
	}
	for k, val := range r.Params {
		if isolated {
			if k != "command" && k != "description" && k != "timeout_seconds" {
				return v, fmt.Errorf("the request has a field this version does not understand: %.40q", k)
			}
			continue
		}
		switch k {
		case "command", "description", "timeout":
		case "run_in_background", "dangerouslyDisableSandbox":
			if val == true {
				return v, fmt.Errorf("the request uses %s, which is not supported", k)
			}
		default:
			if val != nil {
				return v, fmt.Errorf("the request has a field this version does not understand: %.40q", k)
			}
		}
	}
	return v, faithful(v)
}

// faithful checks that every part of the view can be shown exactly as it is.
func faithful(v View) error {
	size := 0
	check := func(s string, multiline bool) error {
		size += len(s)
		return literal(s, multiline)
	}
	err := errors.Join(check(v.Command, true), check(v.CWD, false), check(v.Reason, true))
	for _, t := range v.Toolchains {
		err = errors.Join(err, check(t, false))
	}
	for _, c := range v.Changes {
		err = errors.Join(err, check(c.Path, false), check(c.MovePath, false), check(c.Diff, true))
	}
	if err != nil {
		return err
	}
	if v.CWD != "" && !filepath.IsAbs(v.CWD) {
		return errors.New("the working directory is not absolute")
	}
	if size > maxViewBytes {
		return errors.New("the request is too large to review")
	}
	return nil
}

// invisible covers characters that Unicode counts as marks or letters but that are never drawn.
func invisible(r rune) bool {
	switch {
	case r == 0x034F, r >= 0x17B4 && r <= 0x17B5, r >= 0x180B && r <= 0x180F, r >= 0xFE00 && r <= 0xFE0F, r >= 0xE0000 && r <= 0xE0FFF, r == 0xFFFC, r == 0xFFFD:
		return true
	}
	return false
}

// Printable makes the output of a command safe to show: terminal sequences are removed, and characters that
// are invisible or change the direction of text are replaced.
func Printable(s string) string {
	s = terminal.ReplaceAllString(strings.ToValidUTF8(s, "\uFFFD"), "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r':
			return '\n' // progress bars: every state on a line of its own
		case unicode.IsControl(r), unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Co), invisible(r):
			return '\uFFFD'
		}
		return r
	}, s)
}

var terminal = regexp.MustCompile("\x1b(\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(\x07|\x1b\\\\)|[@-Z\\\\-_])")

// literal rejects text that could look different from what it is: control characters, and invisible
// or direction-changing Unicode.
func literal(s string, multiline bool) error {
	if !utf8.ValidString(s) {
		return errors.New("the request contains invalid text")
	}
	marks := 0
	for _, r := range s {
		// Marks are drawn on top of the letter before them. A pile of them, or an enclosing one, covers its
		// neighbours; some are never drawn at all.
		if unicode.In(r, unicode.Mn, unicode.Mc) {
			marks++
		} else {
			marks = 0
		}
		if marks > 2 || unicode.Is(unicode.Me, r) || invisible(r) {
			return fmt.Errorf("the request contains a hidden or misleading character (U+%04X)", r)
		}
		if multiline && (r == '\n' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Co) || (unicode.IsSpace(r) && r != ' ') ||
			r == '\u115f' || r == '\u1160' || r == '\u3164' || r == '\uffa0' || r == '\u2800' {
			return fmt.Errorf("the request contains a hidden or misleading character (U+%04X)", r)
		}
	}
	return nil
}
