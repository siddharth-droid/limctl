package approval

import (
	"strings"
	"testing"
)

func TestOnlyFullyUnderstoodRequestsCanBeShown(t *testing.T) {
	cmd := func(extra map[string]any) Request {
		p := map[string]any{"command": "npm test", "cwd": "/w", "itemId": "i", "networkApprovalContext": nil, "proposedExecpolicyAmendment": []any{"npm"}}
		for k, v := range extra {
			p[k] = v
		}
		return Request{ActionType: ActionCommand, Params: p}
	}
	patch := func(changes ...any) Request {
		return Request{ActionType: ActionFileChange, Params: map[string]any{"itemId": "i"}, Context: map[string]any{"changes": changes}}
	}
	update := map[string]any{"path": "a", "diff": "+x", "kind": map[string]any{"type": "update"}}
	for name, r := range map[string]Request{"command": cmd(nil), "multi-line": cmd(map[string]any{"command": "a \\\n\tb"}), "as sent by codex 0.177.3": cmd(map[string]any{"environmentId": "local", "kind": "command", "commandActions": []any{},
		"availableDecisions": []any{"accept", map[string]any{"acceptWithExecpolicyAmendment": map[string]any{}}, "cancel"}}), "unicode": cmd(map[string]any{"command": "echo héllo e\u0301 日本 हिन्दी"}), "many lines": cmd(map[string]any{"command": strings.Repeat("\n", 500) + "rm x"}), "patch": patch(update)} {
		if _, err := Describe(r); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for name, r := range map[string]Request{
		"no command": cmd(map[string]any{"command": ""}), "no directory": cmd(map[string]any{"cwd": nil}), "relative directory": cmd(map[string]any{"cwd": "w"}),
		"network": cmd(map[string]any{"networkApprovalContext": map[string]any{"host": "x"}}), "stdin": cmd(map[string]any{"kind": "writeStdin"}),
		"new field": cmd(map[string]any{"elevate": true}), "other environment": cmd(map[string]any{"environmentId": "remote"}), "no single approval": cmd(map[string]any{"availableDecisions": []any{"acceptForSession", "cancel"}}),
		"rtl override": cmd(map[string]any{"command": "a\u202eb"}), "terminal title": cmd(map[string]any{"command": "ls\x1b]0;x\x07"}), "8-bit escape": cmd(map[string]any{"command": "a\u009b2Jb"}), "isolate": cmd(map[string]any{"command": "a\u2067b\u2069"}), "backspace": cmd(map[string]any{"command": "rm\b\bls"}),
		"form feed": cmd(map[string]any{"command": "ls\f\frm"}), "line separator": cmd(map[string]any{"command": "ls\u2028rm"}), "no-break space": cmd(map[string]any{"command": "ls\u00a0rm"}), "tag letters": cmd(map[string]any{"command": "ls\U000e0041"}),
		"variation selector": cmd(map[string]any{"command": "ls\ufe0f"}), "grapheme joiner": cmd(map[string]any{"command": "l\u034fs"}), "pile of marks": cmd(map[string]any{"command": "a\u0336\u0336\u0336b"}), "enclosing mark": cmd(map[string]any{"command": "a\u20ddb"}),
		"blank letters": cmd(map[string]any{"command": "ls\u3164rm"}), "invalid text": cmd(map[string]any{"command": "ls\xff"}), "zero width": cmd(map[string]any{"command": "a\u200bb"}), "escape": cmd(map[string]any{"command": "a\x1b[2Kb"}),
		"carriage return": cmd(map[string]any{"command": "rm x\rls  "}), "hidden in reason": cmd(map[string]any{"reason": "ok\u2066"}), "newline in directory": cmd(map[string]any{"cwd": "/w\n/x"}),
		"huge":          cmd(map[string]any{"command": strings.Repeat("a", maxViewBytes+1)}),
		"patch unknown": patch(), "patch without diff": patch(update, map[string]any{"path": "b", "kind": map[string]any{"type": "add"}}),
		"grants a directory": {ActionType: ActionFileChange, Params: map[string]any{"grantRoot": "/"}, Context: map[string]any{"changes": []any{update}}},
		"permissions":        {ActionType: ActionPermissions},
	} {
		if v, err := Describe(r); err == nil {
			t.Errorf("%s accepted: %+v", name, v)
		}
	}
}

// Whatever is accepted is passed on whole: nothing is cut, trimmed or tidied on the way to the card.
func TestAcceptedCommandsAreShownWhole(t *testing.T) {
	for _, c := range []string{"  leading", "trailing   \n\n", strings.Repeat("a ", 10000) + "; rm -rf x", strings.Repeat("\n", 3000) + "rm -rf x", "a\tb", "# comment\nrm x"} {
		v, err := Describe(Request{ActionType: ActionCommand, Params: map[string]any{"command": c, "cwd": "/w"}})
		if err != nil || v.Command != c {
			t.Errorf("%.20q: %v, shown whole: %v", c, err, v.Command == c)
		}
	}
}

func TestOutputIsMadePrintable(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttext\n": "plain\ttext\n", "\x1b[31mred\x1b[0m": "red", "\x1b]0;title\x07x": "x", "\x1b]8;;http://x\x1b\\link": "link", "10%\r20%\r\n": "10%\n20%\n", "a\u202eb": "a\uFFFDb", "a\x00b\u200b": "a\uFFFDb\uFFFD", "bad\xff": "bad\uFFFD", "日本 é": "日本 é", "\x1b": "\uFFFD",
	} {
		if got := Printable(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
