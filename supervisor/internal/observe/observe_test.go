package observe

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func proc(pid, ppid int, name, path string, age time.Duration) Raw {
	at := now.Add(-age)
	return Raw{PID: pid, PPID: ppid, Name: name, Path: path, Start: fmt.Sprint(at.UnixNano()), StartedAt: at}
}

func byPID(as []Agent) map[int]Agent {
	m := map[int]Agent{}
	for _, a := range as {
		m[a.PID] = a
	}
	return m
}

const claudeWin = `C:\Users\x\.local\bin\claude.exe`

func TestAgentsAreRecognisedByNameAndPath(t *testing.T) {
	for _, c := range []struct {
		name, path, provider, kind string
		confidence                 Confidence
	}{
		{"claude.exe", claudeWin, Claude, "cli", High},
		{"CLAUDE.EXE", strings.ToUpper(claudeWin), Claude, "cli", High},
		{"claude.exe", `c:\Users\x\.vscode\extensions\anthropic.claude-code-2.1.355-win32-x64\resources\native-binary\claude.exe`, Claude, "ide", High},
		{"claude", "/home/x/.local/share/claude/versions/2.1.331", Claude, "cli", High},
		{"claude", "/opt/odd/claude", Claude, "cli", Low},
		{"claude.exe", "", Claude, "cli", Low}, // another user's process
		{"codex.exe", `C:\Users\x\.codex\packages\app-server-daemon\releases\0.180.0-x86_64-pc-windows-msvc\bin\codex.exe`, Codex, "background", High},
		{"codex.exe", `c:\Users\x\.vscode\extensions\openai.chatgpt-26.1215.61830-win32-x64\bin\windows-x86_64\codex.exe`, Codex, "ide", High},
		{"codex", "/home/x/n/node_modules/@openai/codex-linux-x64/vendor/bin/codex", Codex, "cli", High},
		{"agy.exe", `C:\Users\x\AppData\Local\agy\bin\agy.exe`, Antigravity, "cli", High},
		// Not agents.
		{"claude.exe", `C:\Users\x\AppData\Local\AnthropicClaude\app-1.0.0\claude.exe`, "", "", ""},
		{"Claude.exe", `C:\Program Files\WindowsApps\Claude_1.0.0.0_x64__abc\app\Claude.exe`, "", "", ""},
		{"codex-windows-sandbox-service.exe", `C:\Program Files\codex-windows-sandbox-service.exe`, "", "", ""},
		{"node.exe", `C:\Program Files\nodejs\node.exe`, "", "", ""},
		{"claude-helper", "/usr/bin/claude-helper", "", "", ""},
		{"gemini", "/usr/bin/gemini", "", "", ""}, // an agent this version does not know
		{"", "", "", "", ""},
	} {
		got := Agents(HostWindows, []Raw{proc(10, 1, c.name, c.path, time.Hour)}, now)
		if c.provider == "" {
			if len(got) != 0 {
				t.Errorf("%s %s: taken for an agent: %+v", c.name, c.path, got)
			}
			continue
		}
		if len(got) != 1 || got[0].Provider != c.provider || got[0].Kind != c.kind || got[0].Confidence != c.confidence {
			t.Errorf("%s %s: %+v", c.name, c.path, got)
		}
	}
	if a := Agents(HostWSL, []Raw{proc(1, 0, "claude", "/home/x/.local/share/claude/versions/2.1.331", time.Hour)}, now)[0]; a.Version != "2.1.331" {
		t.Errorf("version %q", a.Version)
	}
}

func TestFamiliesAndConcurrentAgents(t *testing.T) {
	codexBin := "/n/node_modules/@openai/codex/bin/codex"
	got := byPID(Agents(HostWSL, []Raw{
		proc(2, 1, "bash", "", 9*time.Hour),
		proc(10, 2, "claude", "", time.Hour), proc(11, 10, "claude", "", time.Hour), proc(12, 11, "bash", "", time.Minute), proc(13, 12, "claude", "", time.Minute),
		proc(20, 2, "claude", "", time.Hour), // a second session in the same shell
		proc(30, 2, "node", "", time.Hour), proc(31, 30, "codex", codexBin, time.Hour),
		proc(40, 13, "codex", codexBin, time.Minute), // started by Claude, but an agent of its own
		proc(50, 2, "claude", "", time.Second),       // only just started
		proc(60, 60, "codex", codexBin, time.Hour),   // its own parent
	}, now))
	if len(got) != 5 || got[10].Helpers != 2 || got[20].Helpers != 0 || got[31].Provider != Codex || got[40].Provider != Codex || got[60].PID != 60 {
		t.Fatalf("%+v", got)
	}
	if got[31].LaunchedFrom != "bash" || got[10].LaunchedFrom != "bash" {
		t.Errorf("launched from %q and %q", got[31].LaunchedFrom, got[10].LaunchedFrom)
	}
}

func TestWhatTheObserverStartedIsNotShown(t *testing.T) {
	got := Agents(HostWSL, []Raw{proc(5, 1, "limctl", "", time.Hour), proc(6, 5, "node", "", time.Hour), proc(7, 6, "codex", "", time.Hour), proc(8, 1, "codex", "", time.Hour)}, now, 5)
	if len(got) != 1 || got[0].PID != 8 {
		t.Fatalf("%+v", got)
	}
}

func TestReusedPIDsAndHostsNeverCollide(t *testing.T) {
	a := Agents(HostWindows, []Raw{proc(10, 1, "claude.exe", claudeWin, time.Hour)}, now)[0]
	b := Agents(HostWindows, []Raw{proc(10, 1, "claude.exe", claudeWin, time.Minute)}, now)[0]
	c := Agents(HostWSL, []Raw{proc(10, 1, "claude", "", time.Hour)}, now)[0]
	if a.Key == b.Key || a.Key == c.Key {
		t.Fatalf("keys collide: %s %s %s", a.Key, b.Key, c.Key)
	}
	// The recorded parent ended, and its PID now belongs to a younger, unrelated agent.
	got := byPID(Agents(HostWindows, []Raw{proc(10, 1, "claude.exe", claudeWin, time.Minute), proc(11, 10, "claude.exe", claudeWin, time.Hour)}, now))
	if len(got) != 2 || got[10].Helpers != 0 {
		t.Fatalf("folded into a stranger: %+v", got)
	}
}

func TestClaudeStatusKeepsOnlyKnownValues(t *testing.T) {
	got, err := ParseClaudeAgents([]byte(`[
		{"pid":1,"cwd":"/a","kind":"interactive","startedAt":1,"sessionId":"s","name":"fix the secret thing","status":"busy"},
		{"pid":2,"cwd":"/b","status":"waiting","waitingFor":"permission prompt"},
		{"pid":3,"cwd":"/c","status":"dancing","waitingFor":"rm -rf secret"},
		{"id":"x","cwd":"/d","state":"done"}]`))
	if err != nil || len(got) != 3 || got[0].Status != "busy" || got[1].WaitingFor != "permission prompt" || got[2].Status != "unknown" || got[2].WaitingFor != "" {
		t.Fatalf("%+v %v", got, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", got), "secret") {
		t.Error("a session name or unknown text got through")
	}
	if _, err := ParseClaudeAgents([]byte(`{"sessions":[]}`)); err == nil {
		t.Error("an unknown format was accepted")
	}
}

func TestAskingClaudeSlowsDownWithTheComputer(t *testing.T) {
	for took, want := range map[time.Duration]time.Duration{500 * time.Millisecond: 15 * time.Second, 7 * time.Second: 35 * time.Second, StatusLimit: time.Minute} {
		if got := StatusPause(took); got != want {
			t.Errorf("after %v: wait %v, want %v", took, got, want)
		}
	}
}

func TestAntigravityUsage(t *testing.T) {
	body := func(turns, buckets string) []byte {
		return []byte(`{"status":"SUCCESS","num_turns":` + turns + `,"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[` + buckets + `]}]}}}`)
	}
	got, err := ParseAntigravityUsage(body("0", `{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.8010056,"reset_time":"2026-12-29T07:35:05Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":1},{"id":"credits","window":"monthly","remaining_amount":40}`))
	if err != nil || len(got) != 2 || got[0] != (QuotaWindow{"Gemini Models", "gemini-weekly", 604800, 19.9, "2026-12-29T07:35:05Z"}) || got[1].UsedPercent != 0 || got[1].ResetsAt != "" {
		t.Fatalf("%+v %v", got, err)
	}
	for name, b := range map[string][]byte{
		"not json": []byte("Sign in first"), "failed": []byte(`{"status":"ERROR"}`), "renamed field": body("0", `{"id":"a","window":"5h","left":0.5}`),
		"impossible": body("0", `{"id":"a","window":"5h","remaining_fraction":52}`), "ran a model": body("1", `{"id":"a","window":"5h","remaining_fraction":0.5}`),
	} {
		if _, err := ParseAntigravityUsage(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func BenchmarkAgents5000Processes(b *testing.B) {
	all := []Raw{proc(1, 0, "init", "", 99*time.Hour)}
	for i := 2; i <= 5000; i++ {
		name := "worker"
		if i%100 == 0 {
			name = "claude"
		}
		all = append(all, proc(i, i/2, name, "", time.Hour))
	}
	for b.Loop() {
		Agents(HostWSL, all, now)
	}
}
