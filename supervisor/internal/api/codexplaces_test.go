//go:build linux

package api

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"agent-supervisor/internal/codexlimits"
	"agent-supervisor/internal/schema"
)

// Codex here, on Windows, on both sides or on neither. Shell scripts stand in for Codex and for the Windows helper.
func TestCodexInWSLAndOnWindows(t *testing.T) {
	t.Parallel()
	const one, two = `{"account":{"type":"chatgpt","planType":"plus"},"userId":"u1","workspaceRouting":{"chatgptAccountId":"a1"}}`, `{"account":{"type":"chatgpt","planType":"plus"},"userId":"u2","workspaceRouting":{"chatgptAccountId":"a2"}}`
	here := func(account string) string {
		return `#!/bin/sh
[ "$1" = --version ] && { echo "codex-cli 0.177.3"; exit; }
while read -r l; do case "$l" in
*'"id":1,'*) echo '{"id":1,"result":{}}' ;;
*'"id":2,'*) echo '{"id":2,"result":` + account + `}' ;;
*'"id":3,'*) echo '{"id":3,"result":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":41,"windowDurationMins":300,"resetsAt":4102444800}}}}' ;;
esac; done
`
	}
	// The digest of the first account, as the helper would send it: taken from a reading, not written down.
	first := digestOf(t, one)
	there := func(account string, used int) string {
		return fmt.Sprintf(`echo '{"account":%q,"quota":{"account_profile_id":"","source":"codex_rpc_read","windows":[{"bucket":"codex","window_id":"primary","duration_seconds":18000,"utilization_pct":%d,"resets_at_utc":"2100-01-01T00:00:00Z"}]}}'`, account, used)
	}
	for name, c := range map[string]struct {
		here, state, helper string
		code                int
		want                string // place and use of every reading
		same                bool
		problems            string // places with one
		says                string
	}{
		"WSL only":                     {here(one), "missing", "echo ran-although-missing >&2; exit 1", 200, "wsl 41", false, "", ""},
		"Windows only":                 {"", "found", there(first, 55), 200, "windows 55", false, "", ""},
		"both, same account":           {here(one), "found", there(first, 41), 200, "wsl 41", true, "", ""},
		"both, different accounts":     {here(two), "found", there(first, 55), 200, "windows 55, wsl 41", false, "", ""},
		"both, Windows names none":     {here(one), "found", there("", 41), 200, "windows 41, wsl 41", false, "", ""},
		"both, neither names one":      {here(`{"account":{"type":"chatgpt","planType":"plus"}}`), "found", there("", 41), 200, "windows 41, wsl 41", false, "", ""},
		"neither":                      {"", "missing", "exit 1", 409, "", false, "", "not available"},
		"Windows broken":               {"", "broken", "exit 1", 409, "", false, "", "not available"},
		"both, Windows not signed in":  {here(one), "found", `echo '{"problem":"Codex is not signed in on Windows"}'`, 200, "wsl 41", false, "windows", ""},
		"both, WSL not signed in":      {here(`{"account":null,"requiresOpenaiAuth":true}`), "found", there(first, 55), 200, "windows 55", false, "wsl", ""},
		"Windows only, not signed in":  {"", "found", `echo '{"problem":"Codex is not signed in on Windows"}'`, 409, "", false, "windows", "not signed in on Windows"},
		"Windows only, something left": {"", "found", `echo "Codex could not be ended afterwards" >&2; exit 1`, 409, "", false, "windows", "could not be ended"},
		"Windows only, garbage":        {"", "found", "echo hello", 409, "", false, "windows", "unreadable"},
		"Windows only, no limits":      {"", "found", "echo '{}'", 409, "", false, "windows", "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := newRoot(t, "20ms")
			cfg := testConfig(root)
			cfg.ObserverOnly, cfg.Discover, cfg.CodexBin, cfg.WindowsHelper = true, true, root+"/bin/own-codex", root+"/bin/helper"
			if c.here != "" {
				_ = os.WriteFile(cfg.CodexBin, []byte(c.here), 0o700)
			}
			_ = os.WriteFile(cfg.WindowsHelper, []byte(fmt.Sprintf(`#!/bin/sh
echo "$*" >> %s/asked
if [ "$1" = codex-quota ]; then %s; exit; fi
while :; do echo '{"protocol":2,"agents":[],"codex":"%s"}'; sleep 0.2; done
`, root, c.helper, c.state)), 0o700)
			e := open(t, cfg, root)
			e.wait("the helper", func() bool { return e.sup.Setup().Codex.Windows == c.state })
			if b, _ := os.ReadFile(root + "/asked"); string(b) != "watch\n" {
				t.Errorf("before anyone asked, the helper ran %q", b)
			}
			code, b := e.request("POST", "/quotas/codex/read", nil, nil)
			var got []string
			for _, q := range e.overview().Quotas {
				place := "wsl"
				if q.Source == "codex_rpc_read_windows" {
					place = "windows"
				}
				got = append(got, fmt.Sprintf("%s %v", place, *q.UsedPercent))
			}
			slices.Sort(got)
			set := e.sup.Setup().Codex
			var problems []string
			for h := range set.Problems {
				problems = append(problems, h)
			}
			if code != c.code || !strings.Contains(b, c.says) || strings.Join(got, ", ") != c.want || set.SameAccount != c.same || set.BothRead != (len(got) == 2 || c.same) || strings.Join(problems, ",") != c.problems {
				t.Errorf("%d %s, readings %v, same %v, problems %v", code, b, got, set.SameAccount, set.Problems)
			}
			asked, _ := os.ReadFile(root + "/asked")
			if want := c.state == "found"; strings.Contains(string(asked), "codex-quota\n") != want {
				t.Errorf("the helper was asked %q", asked)
			}
		})
	}
}

func digestOf(t *testing.T, account string) string {
	t.Helper()
	a, err := codexlimits.Ask(strings.NewReader(`{"id":1,"result":{}}
{"id":2,"result":`+account+`}
{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":1,"windowDurationMins":300,"resetsAt":4102444800}}}}`), io.Discard, "")
	if err != nil || a.Account == "" {
		t.Fatalf("%+v %v", a, err)
	}
	return a.Account
}

// After another sign-in, what only the old account had must not stand beside the new numbers.
func TestCodexReadingIsReplacedAsAWhole(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.ObserverOnly = true
	e := open(t, cfg, root)
	at := time.Now().Add(-time.Minute)
	pct, reset := 70.0, "2100-01-01T00:00:00Z"
	put := func(account, source string, after time.Duration, windows ...string) {
		q := schema.QuotaPayload{AccountProfileID: account, Source: source}
		for _, w := range windows {
			q.Windows = append(q.Windows, schema.QuotaWindow{Bucket: "codex", WindowID: w, UtilizationPct: &pct, ResetsAtUTC: &reset})
		}
		if err := e.sup.Store.RecordQuota(t.Context(), "codex", q, at.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	put("old", "codex_rpc_read", 0, "primary", "secondary")
	put("win", "codex_rpc_read_windows", 0, "primary", "secondary")
	put("new", "codex_rpc_read", time.Second, "primary")
	put("win", "codex_rpc_read_windows", time.Second, "primary")
	var got []string
	for _, q := range e.overview().Quotas {
		got = append(got, q.Account+" "+q.Window)
	}
	slices.Sort(got)
	if strings.Join(got, ", ") != "new primary, win primary" {
		t.Errorf("shown: %v", got)
	}
}

// The real Windows helper, through WSL. AGSUP_WINDOWS_HELPER is a script that starts it for a Windows user of its own,
// and AGSUP_WINDOWS_WANT what must come out: a use in percent, or part of a problem.
func TestRealWindowsHelperReadsCodex(t *testing.T) {
	helper, want := os.Getenv("AGSUP_WINDOWS_HELPER"), os.Getenv("AGSUP_WINDOWS_WANT")
	if helper == "" {
		t.Skip("AGSUP_WINDOWS_HELPER is not set: the real Windows helper is NOT verified by this run")
	}
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.ObserverOnly, cfg.Discover, cfg.CodexBin, cfg.WindowsHelper = true, true, root+"/no", helper
	e := open(t, cfg, root)
	for end := time.Now().Add(40 * time.Second); e.sup.Setup().Codex.Windows != "found"; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%+v", e.sup.Observed().Windows)
		}
	}
	code, b := e.request("POST", "/quotas/codex/read", nil, nil)
	got := b
	for _, q := range e.overview().Quotas {
		got += fmt.Sprintf(" %s %v", q.Source, *q.UsedPercent)
	}
	if !strings.Contains(got, want) {
		t.Errorf("%d %s", code, got)
	}
	t.Log(code, got)
}
