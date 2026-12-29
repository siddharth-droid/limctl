package codexlimits

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const limits = `{"id":3,"result":{"accountId":ACCOUNT,"rateLimits":{"limitId":"codex","planType":"plus","primary":{"usedPercent":41,"windowDurationMins":300,"resetsAt":4102444800}}}}`

func ask(account, id string) (Answer, string, error) {
	var sent bytes.Buffer
	a, err := Ask(strings.NewReader(`{"id":1,"result":{}}
{"method":"remoteControl/status/changed","params":{"status":"disabled"}}
{"id":2,"result":`+account+"}\n"+strings.Replace(limits, "ACCOUNT", id, 1)+"\n"), &sent, "")
	return a, sent.String(), err
}

func TestOnlyPersonalPlansAreUsed(t *testing.T) {
	for plan, ok := range map[string]bool{"free": true, "go": true, "plus": true, "pro": true, "prolite": true, "promax": true,
		"team": false, "business": false, "self_serve_business_prolite": false, "self_serve_business_usage_based": false, "ent26": false, "hc_consumption": false,
		"enterprise": false, "enterprise_cbp_automation": false, "enterprise_cbp_usage_based": false, "law": false, "finserv": false, "edu": false, "edu_plus": false, "edu_pro": false, "sci": false, "sci_plus": false, "unknown": false, "a new one": false, "": false} {
		_, sent, err := ask(`{"account":{"type":"chatgpt","planType":"`+plan+`"}}`, "null")
		if (err == nil) != ok || strings.Contains(sent, "rateLimits/read") != ok {
			t.Errorf("%q: %v, sent %s", plan, err, sent)
		}
	}
}

func TestAskStartsNoTurn(t *testing.T) {
	_, sent, err := ask(`{"account":{"type":"chatgpt","planType":"plus"}}`, "null")
	if err != nil || strings.Count(sent, "\n") != 4 || strings.Contains(sent, "thread") || strings.Contains(sent, "turn") {
		t.Errorf("%v, sent %s", err, sent)
	}
}

func TestAccountsAreEqualOnlyWhenCodexSaysSo(t *testing.T) {
	who := func(user, routing, limits string) string {
		a, _, err := ask(`{"account":{"type":"chatgpt","planType":"plus","email":"same@example.invalid"},"userId":`+user+`,"workspaceRouting":`+routing+`}`, limits)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(a.Account, "acct") {
			t.Errorf("the identifier is in the answer: %s", a.Account)
		}
		return a.Account
	}
	const r1, r2 = `{"chatgptAccountId":"acct1"}`, `{"chatgptAccountId":"acct2"}`
	base := who(`"u1"`, r1, "null")
	if base == "" || who(`"u1"`, r1, `"acct1"`) != base || who(`"u1"`, "null", `"acct1"`) != base {
		t.Error("one account counts as several")
	}
	for name, d := range map[string]string{"other account": who(`"u1"`, r2, "null"), "other user": who(`"u2"`, r1, "null"), "unknown user": who("null", r1, "null")} {
		if d == base || d == "" {
			t.Errorf("%s: %q", name, d)
		}
	}
	for name, d := range map[string]string{"named by nobody": who(`"u1"`, "null", "null"), "answers disagree": who(`"u1"`, r1, `"acct2"`)} {
		if d != "" {
			t.Errorf("%s: %q", name, d)
		}
	}
}

func TestWhatCanGoWrong(t *testing.T) {
	for name, c := range map[string][2]string{
		"silent":         {"", "ended without answering"},
		"not JSON":       {"error: unexpected argument\n", "ended without answering"},
		"old":            {`{"id":1,"error":{"code":-32601,"message":"x"}}`, "update Codex"},
		"account hidden": {"{\"id\":1,\"result\":{}}\n{\"id\":2,\"error\":{\"code\":-32603,\"message\":\"SECRET\"}}", "refused"},
		"signed out":     {"{\"id\":1,\"result\":{}}\n{\"id\":2,\"result\":{\"account\":null,\"requiresOpenaiAuth\":true}}", "not signed in"},
		"ends halfway":   {`{"id":1,"result":{}}`, "without reporting"},
		"API key":        {"{\"id\":1,\"result\":{}}\n{\"id\":2,\"result\":{\"account\":{\"type\":\"apiKey\"}}}\n{\"id\":3,\"result\":{\"rateLimits\":{}}}", "no limits"},
	} {
		a, err := Ask(strings.NewReader(c[0]), &bytes.Buffer{}, "")
		if err == nil || !strings.Contains(err.Error(), c[1]) || strings.Contains(err.Error(), "SECRET") || a.Quota != nil {
			t.Errorf("%s: %+v %v", name, a, err)
		}
	}
}

func TestFind(t *testing.T) {
	root := filepath.Join(t.TempDir(), "with [odd] name & spaces")
	at := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	const pkg, bin = "node_modules/@openai/codex/node_modules/@openai/codex-win32-x64/", "vendor/x86_64-pc-windows-msvc/bin/codex.exe"
	for _, p := range []string{"npm/codex.cmd", "npm/" + pkg + bin, "npm/" + pkg + "vendor/x86_64-pc-windows-msvc/bin/other.exe",
		"flat/codex.cmd", "flat/node_modules/@openai/codex-win32-x64/" + bin, "old/codex.cmd", "old/node_modules/@openai/codex/vendor/x86_64-pc-windows-msvc/codex/codex.exe",
		"broken/codex.cmd", "broken/node_modules/@openai/codex/bin/codex.js", "exe/codex.exe", "local/Programs/OpenAI/Codex/bin/codex.exe",
		"home/.vscode/extensions/openai.chatgpt-26.9.1-win32-x64/bin/windows-x86_64/codex.exe", "home/.vscode/extensions/openai.chatgpt-26.12.1-win32-x64/bin/windows-x86_64/codex.exe",
		"roaming/npm/codex.cmd", "roaming/npm/" + pkg + bin} {
		_ = os.MkdirAll(filepath.Dir(at(p)), 0o755)
		if err := os.WriteFile(at(p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(at("home/.vscode/extensions/openai.chatgpt-26.9.1-win32-x64/bin/windows-x86_64/codex.exe"), old, old)
	_ = os.MkdirAll(at("folder/codex.exe"), 0o755)
	path := func(dirs ...string) string {
		for i, d := range dirs {
			if d != "." && d != "" {
				dirs[i] = at(d)
			}
		}
		return strings.Join(dirs, string(filepath.ListSeparator))
	}
	for name, c := range map[string]struct {
		in     Places
		want   []string
		broken bool
	}{
		"none":              {Places{Path: path("folder", ".", "", "gone")}, nil, false},
		"npm":               {Places{Path: path("npm")}, []string{"npm/" + pkg + bin}, false},
		"npm, flat":         {Places{Path: path("flat")}, []string{"flat/node_modules/@openai/codex-win32-x64/" + bin}, false},
		"npm, older":        {Places{Path: path("old")}, []string{"old/node_modules/@openai/codex/vendor/x86_64-pc-windows-msvc/codex/codex.exe"}, false},
		"npm, not in PATH":  {Places{Roaming: at("roaming")}, []string{"roaming/npm/" + pkg + bin}, false},
		"npm, broken":       {Places{Path: path("broken")}, nil, true},
		"broken and usable": {Places{Path: path("broken", "exe", "exe")}, []string{"exe/codex.exe"}, false},
		"order of the PATH": {Places{Path: path("npm", "exe"), Local: at("local")}, []string{"npm/" + pkg + bin, "exe/codex.exe", "local/Programs/OpenAI/Codex/bin/codex.exe"}, false},
		"VS Code, newest":   {Places{Home: at("home")}, []string{"home/.vscode/extensions/openai.chatgpt-26.12.1-win32-x64/bin/windows-x86_64/codex.exe", "home/.vscode/extensions/openai.chatgpt-26.9.1-win32-x64/bin/windows-x86_64/codex.exe"}, false},
	} {
		var want []string
		for _, w := range c.want {
			want = append(want, at(w))
		}
		if got, broken := Find(c.in); !slices.Equal(got, want) || broken != c.broken {
			t.Errorf("%s: %q, broken %v", name, got, broken)
		}
	}
}
