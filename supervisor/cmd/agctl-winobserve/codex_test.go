//go:build windows

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"agent-supervisor/internal/build"
	"agent-supervisor/internal/codexlimits"
	"agent-supervisor/internal/realplaces"
)

// The test binary stands in for the helper and, under its name, for Codex.
func TestMain(m *testing.M) {
	switch {
	case strings.EqualFold(filepath.Base(os.Args[0]), "codex.exe"):
		simulatedCodex()
	case os.Getenv("TEST_ROLE") == "helper":
		if d, err := time.ParseDuration(os.Getenv("TEST_LIMIT")); err == nil {
			codexLimit, codexGrace = d, 300*time.Millisecond
		}
		if err := codexQuota(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case os.Getenv("TEST_ROLE") == "version":
		fmt.Println("agctl", os.Getenv("TEST_VERSION"), "windows/amd64")
	case os.Getenv("TEST_ROLE") == "check":
		if realplaces.Isolated() != nil {
			os.Exit(1)
		}
	default:
		os.Exit(realplaces.Tests(m.Run))
	}
}

// A mistake made once: only Codex's folder was moved, and the helper replaced the installed copy of itself.
func TestHalfIsolatedIsNotIsolated(t *testing.T) {
	self, _ := os.Executable()
	real, err := windows.GetCurrentProcessToken().Environ(false) // what Windows gives a new process of this user
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	moved := map[string]string{"USERPROFILE": tmp + `\u`, "LOCALAPPDATA": tmp + `\l`, "APPDATA": tmp + `\r`, "CODEX_HOME": tmp + `\c`, "CLAUDE_CONFIG_DIR": tmp + `\d`}
	isolated := func(names ...string) bool {
		c := exec.Command(self)
		c.Env = append(slices.Clone(real), "TEST_ROLE=check")
		for _, n := range names {
			c.Env = append(c.Env, n+"="+moved[n])
		}
		return c.Run() == nil
	}
	for _, names := range [][]string{{}, {"CODEX_HOME"}, {"USERPROFILE"}, {"LOCALAPPDATA", "APPDATA"}, {"USERPROFILE", "APPDATA", "CODEX_HOME", "CLAUDE_CONFIG_DIR"}, {"USERPROFILE", "LOCALAPPDATA"}} {
		if isolated(names...) {
			t.Errorf("only %v moved, and it counts as isolated", names)
		}
	}
	if !isolated("USERPROFILE", "LOCALAPPDATA", "APPDATA") {
		t.Error("everything moved, and it does not count as isolated")
	}
}

// Which program may replace the copy that Claude Code runs.
func TestInstalledCopyIsReplacedOnlyByAnUpgrade(t *testing.T) {
	self, _ := os.Executable()
	b, _ := os.ReadFile(self)
	was := build.Version
	t.Cleanup(func() { build.Version = was })
	for installed, ours := range map[string]string{"0.4.1-alpha.2": "0.4.1-alpha.1", "0.4.1-alpha.1": "0.4.1-dev"} {
		copied := filepath.Join(t.TempDir(), "agctl-winobserve.exe")
		if err := os.WriteFile(copied, append(slices.Clone(b), ' '), 0o755); err != nil { // the same, but not the same bytes
			t.Fatal(err)
		}
		t.Setenv("TEST_ROLE", "version")
		t.Setenv("TEST_VERSION", installed)
		build.Version = ours
		err := refreshCopy(copied)
		if after, _ := os.ReadFile(copied); err != nil || len(after) != len(b)+1 {
			t.Errorf("%s was replaced by %s: %v", installed, ours, err)
		}
		t.Setenv("TEST_VERSION", ours)
		build.Version = installed
		err = refreshCopy(copied)
		if after, _ := os.ReadFile(copied); err != nil || len(after) != len(b) {
			t.Errorf("%s was not replaced by %s: %v", ours, installed, err)
		}
	}

	// A personal build accepts the matching release and later releases as upgrades, and never replaces the matching release.
	for _, newer := range []string{"0.4.1-alpha.2", "0.4.1-alpha.3", "0.4.1-alpha.10", "0.4.1"} {
		p := filepath.Join(t.TempDir(), "agctl-winobserve.exe")
		if err := os.WriteFile(p, append(slices.Clone(b), ' '), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TEST_ROLE", "version")
		t.Setenv("TEST_VERSION", "0.4.1-alpha.2-personal")
		build.Version = newer
		if err := refreshCopy(p); err != nil {
			t.Fatalf("%s over personal: %v", newer, err)
		}
		if after, _ := os.ReadFile(p); len(after) != len(b) {
			t.Errorf("0.4.1-alpha.2-personal was not replaced by %s", newer)
		}
	}
	rel := filepath.Join(t.TempDir(), "agctl-winobserve.exe")
	if err := os.WriteFile(rel, append(slices.Clone(b), ' '), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_ROLE", "version")
	t.Setenv("TEST_VERSION", "0.4.1-alpha.2")
	build.Version = "0.4.1-alpha.2-personal"
	if err := refreshCopy(rel); err != nil {
		t.Fatalf("personal over release: %v", err)
	}
	if after, _ := os.ReadFile(rel); len(after) != len(b)+1 {
		t.Errorf("0.4.1-alpha.2 was replaced by 0.4.1-alpha.2-personal")
	}

	// Same release number, different contents (e.g. a local build stamped with a release version): must not replace.
	t.Setenv("TEST_ROLE", "version")
	t.Setenv("TEST_VERSION", "0.4.1-alpha.1")
	build.Version = "0.4.1-alpha.1"
	sameDiff := filepath.Join(t.TempDir(), "agctl-winobserve.exe")
	if err := os.WriteFile(sameDiff, append(slices.Clone(b), ' '), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := refreshCopy(sameDiff); err != nil {
		t.Fatalf("same release, different bytes: %v", err)
	}
	if after, _ := os.ReadFile(sameDiff); len(after) != len(b)+1 {
		t.Errorf("same release with different contents replaced the installed helper")
	}

	// Normal reinstall of the same release (identical bytes) succeeds and keeps the copy intact.
	sameExact := filepath.Join(t.TempDir(), "agctl-winobserve.exe")
	if err := os.WriteFile(sameExact, b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := refreshCopy(sameExact); err != nil {
		t.Fatalf("same release, identical bytes: %v", err)
	}
	if after, _ := os.ReadFile(sameExact); !bytes.Equal(after, b) {
		t.Errorf("same release reinstall altered the copy")
	}

	// Repairing a damaged or missing copy of the same release still works.
	damaged := filepath.Join(t.TempDir(), "agctl-winobserve.exe")
	if err := os.WriteFile(damaged, []byte("damaged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := refreshCopy(damaged); err != nil {
		t.Fatalf("repair damaged: %v", err)
	}
	if after, _ := os.ReadFile(damaged); !bytes.Equal(after, b) {
		t.Errorf("damaged copy was not repaired")
	}
	missing := filepath.Join(t.TempDir(), "agctl-winobserve.exe")
	if err := refreshCopy(missing); err != nil {
		t.Fatalf("repair missing: %v", err)
	}
	if after, _ := os.ReadFile(missing); !bytes.Equal(after, b) {
		t.Errorf("missing copy was not created")
	}
}

func note(s string) {
	f, _ := os.OpenFile(os.Getenv("TEST_NOTES"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(s + "\n")
	_ = f.Close()
}

func simulatedCodex() {
	if len(os.Args) > 1 && os.Args[1] == "child" {
		time.Sleep(time.Minute)
		return
	}
	dir, _ := os.Getwd()
	note(fmt.Sprintf("pid %d\nargs %s\nkey %q%q\ndir %s", os.Getpid(), strings.Join(os.Args[1:], " "), os.Getenv("OPENAI_API_KEY"), os.Getenv("CODEX_API_KEY"), dir))
	mode := os.Getenv("TEST_MODE")
	if mode == "old" || mode == "first is old" && strings.Contains(os.Args[0], `\first\`) {
		os.Exit(2) // as the real one does that does not know a flag
	}
	if strings.HasPrefix(mode, "leaves") {
		self, _ := os.Executable()
		c := exec.Command(self, "child")
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
		if mode == "leaves the job" {
			c.SysProcAttr.CreationFlags |= windows.CREATE_BREAKAWAY_FROM_JOB
		}
		if err := c.Start(); err == nil {
			note(fmt.Sprintf("pid %d", c.Process.Pid))
		} else {
			note("no child")
		}
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var m struct {
			ID     int
			Method string
		}
		_ = json.Unmarshal(in.Bytes(), &m)
		note("asked " + m.Method)
		switch {
		case mode == "silent":
		case m.ID == 1:
			fmt.Println(`{"id":1,"result":{}}`)
		case m.ID == 2 && mode == "signed out":
			fmt.Println(`{"id":2,"result":{"account":null,"requiresOpenaiAuth":true}}`)
		case m.ID == 2 && mode == "business":
			fmt.Println(`{"id":2,"result":{"account":{"type":"chatgpt","planType":"business"}}}`)
		case m.ID == 2:
			fmt.Println(`{"id":2,"result":{"account":{"type":"chatgpt","planType":"plus"},"workspaceRouting":{"chatgptAccountId":"a1"}}}`)
		case m.ID == 3:
			fmt.Println(`{"id":3,"result":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":41,"windowDurationMins":300,"resetsAt":4102444800}}}}`)
		}
	}
	if mode == "does not end" || mode == "silent" {
		time.Sleep(time.Minute)
	}
}

type running struct {
	cmd   *exec.Cmd
	stdin io.Closer
	out   strings.Builder
	err   strings.Builder
	notes string
}

// helper starts the helper for a Windows user who has Codex at the given places.
func helper(t *testing.T, mode, limit string, places ...string) *running {
	t.Helper()
	root := filepath.Join(t.TempDir(), "a user & co")
	self, _ := os.Executable()
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	var path []string
	for _, p := range places {
		p = filepath.Join(root, filepath.FromSlash(p))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if filepath.Ext(p) != ".exe" {
			b := []byte("@echo a shell ran>>\"%TEST_NOTES%\"\r\n")
			_ = os.WriteFile(p, b, 0o644)
		} else if err := os.WriteFile(p, b, 0o755); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p, "node_modules") {
			path = append(path, filepath.Dir(p))
		}
	}
	_ = os.MkdirAll(root, 0o755)
	r := &running{cmd: exec.Command(self), notes: filepath.Join(root, "notes.txt")}
	r.cmd.Env = append(slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(strings.ToUpper(e), "PATH=") }),
		"CLAUDE_CONFIG_DIR="+root+`\claude`, "CODEX_HOME="+root+`\codex`, "TEST_ROLE=helper", "TEST_MODE="+mode, "TEST_LIMIT="+limit, "TEST_NOTES="+r.notes, "PATH="+strings.Join(path, ";"),
		"USERPROFILE="+root, "LOCALAPPDATA="+root+`\local`, "APPDATA="+root+`\roaming`, "OPENAI_API_KEY=x", "CODEX_API_KEY=x")
	r.cmd.Stdout, r.cmd.Stderr = &r.out, &r.err
	r.stdin, _ = r.cmd.StdinPipe()
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *running) told() string { b, _ := os.ReadFile(r.notes); return string(b) }

// alive returns the noted processes that still run.
func (r *running) alive() (out []int) {
	for _, l := range strings.Split(r.told(), "\n") {
		if p, ok := strings.CutPrefix(l, "pid "); ok {
			pid, _ := strconv.Atoi(p)
			if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)); err == nil {
				if s, _ := windows.WaitForSingleObject(h, 0); s == uint32(windows.WAIT_TIMEOUT) {
					out = append(out, pid)
				}
				_ = windows.CloseHandle(h)
			}
		}
	}
	return
}

const npmProgram = "npm/node_modules/@openai/codex/node_modules/@openai/codex-win32-x64/vendor/x86_64-pc-windows-msvc/bin/codex.exe"

func TestCodexQuota(t *testing.T) {
	for name, c := range map[string]struct {
		mode, limit string
		places      []string
		says        string // part of the problem; empty: there are limits
	}{
		"program":              {"", "", []string{"bin/codex.exe"}, ""},
		"npm":                  {"", "", []string{"npm/codex.cmd", npmProgram}, ""},
		"npm, broken":          {"", "", []string{"npm/codex.cmd"}, "program is missing"},
		"none":                 {"", "", nil, "not found on Windows"},
		"signed out":           {"signed out", "", []string{"bin/codex.exe"}, "not signed in on Windows"},
		"business":             {"business", "", []string{"bin/codex.exe"}, "workplace"},
		"too old":              {"old", "", []string{"bin/codex.exe"}, "too old"},
		"first is too old":     {"first is old", "", []string{"first/codex.exe", "bin/codex.exe"}, ""},
		"does not answer":      {"silent", "1s", []string{"bin/codex.exe"}, "did not answer in time"},
		"does not end":         {"does not end", "5s", []string{"bin/codex.exe"}, ""},
		"leaves a child":       {"leaves a child", "5s", []string{"bin/codex.exe"}, ""},
		"child leaves the job": {"leaves the job", "5s", []string{"bin/codex.exe"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := helper(t, c.mode, c.limit, c.places...)
			err := r.cmd.Wait()
			left := r.alive()
			var a codexlimits.Answer
			if err != nil || json.Unmarshal([]byte(r.out.String()), &a) != nil {
				t.Fatalf("%v: %s%s", err, r.out.String(), r.err.String())
			}
			if (a.Problem == "") != (c.says == "") || !strings.Contains(a.Problem, c.says) || (a.Quota != nil) != (c.says == "") {
				t.Errorf("%+v", a)
			}
			if len(left) != 0 {
				t.Errorf("still running: %v", left)
			}
			told := r.told()
			for _, bad := range []string{"a shell ran", "thread", "turn/", `"x"`} {
				if strings.Contains(told, bad) {
					t.Errorf("%q in %s", bad, told)
				}
			}
			if strings.Contains(told, "args") && !strings.Contains(told, "args "+strings.Join(codexlimits.Args, " ")+"\n") {
				t.Errorf("started with %s", told)
			}
		})
	}
	bad := filepath.Join(t.TempDir(), "codex.exe")
	_ = os.WriteFile(bad, []byte("not a program"), 0o755)
	if _, err := (&container{}).ask(bad); err == nil || !strings.Contains(err.Error(), "does not start") {
		t.Errorf("a damaged program: %v", err)
	}
}

// If the supervisor goes away, or the helper is killed, Codex must not stay behind.
func TestCodexEndsWithTheHelper(t *testing.T) {
	for name, stop := range map[string]func(*running){
		"supervisor gone": func(r *running) { _ = r.stdin.Close() },
		"helper killed":   func(r *running) { _ = r.cmd.Process.Kill() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := helper(t, "silent", "40s", "bin/codex.exe")
			for end := time.Now().Add(20 * time.Second); !strings.Contains(r.told(), "asked initialize") && time.Now().Before(end); {
				time.Sleep(50 * time.Millisecond)
			}
			if len(r.alive()) != 1 {
				t.Fatalf("Codex is not running: %s", r.told())
			}
			stop(r)
			_ = r.cmd.Wait()
			for i := 0; len(r.alive()) > 0 && i < 40; i++ {
				time.Sleep(50 * time.Millisecond)
			}
			if left := r.alive(); len(left) > 0 {
				t.Errorf("still running: %v", left)
			}
		})
	}
}
