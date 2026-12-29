// Package claude drives the Claude Code CLI in headless stream-json mode.
package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/recovery"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/replay"
	"agent-supervisor/internal/runtime"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// BuildArgs constructs the Claude Code headless arguments, always placing "--" before the prompt so
// variadic flags like --allowedTools cannot swallow it.
func BuildArgs(cfg RunConfig) []string {
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		// Ignores user, project and local settings, so no stored rule can approve a command, and
		// confines the file tools to the workspace. Verified with 2.1.331.
		"--restricted",
		"--strict-mcp-config",
	}
	if cfg.MaxTurns > 0 {
		args = append(args, "--max-turns", fmt.Sprint(cfg.MaxTurns))
	}
	if cfg.settingsPath != "" {
		args = append(args, "--settings", cfg.settingsPath)
	}
	if cfg.ResumeSessionID != "" {
		args = append(args, "--resume", cfg.ResumeSessionID)
	}
	if cfg.mcpPath != "" {
		args = append(args, "--mcp-config", cfg.mcpPath)
	}
	if cfg.Tools != "" {
		args = append(args, "--tools", cfg.Tools)
	}
	if cfg.AllowedTools != "" {
		args = append(args, "--allowedTools", cfg.AllowedTools)
	}
	return append(args, "--", cfg.Prompt)
}

type RunConfig struct {
	ClaudeBin           string
	AgctlBin            string
	SocketPath          string
	SocketToken         string
	RunDir              string // private directory for this session's hook files; required
	PostFailSamplePath  string
	SupervisorSessionID string
	AccountProfileID    string
	RepoID              string
	WorktreePath        string
	Branch              string
	Prompt              string
	Tools               string // the only built-in tools that exist for this run
	AllowedTools        string // tools that run without asking
	MaxTurns            int
	Driver              runtime.Driver
	ResumeSessionID     string
	RunKey              string
	ExtraPath           []string
	Conversation        *conversation.Recorder // nil: content is discarded
	GateTimeout         time.Duration          // how long a command may wait for a decision

	// CommandTool offers the supervisor's own tool for running commands. Bash must then not be in Tools.
	CommandTool bool
	// CallTimeout is how long one call of that tool may take, including the wait for a person.
	CallTimeout time.Duration

	// ToolsChecked is called once, when Claude Code has reported its tools. problem is empty if they are
	// exactly those that Tools and CommandTool ask for. Otherwise the process is ended.
	ToolsChecked func(problem string)

	settingsPath, mcpPath string
}

type RunResult struct {
	StartedAtUTC    time.Time
	EndedAtUTC      time.Time
	PID             int
	PGID            int
	ExitCode        int
	OrphansDetected bool
	EventsIngested  int
	EventsDeduped   int
	Err             error
}

// HookConfig tells `agctl hook` where to deliver events. It lives in a private file so that the token
// appears neither in the workspace nor on a command line.
type HookConfig struct {
	Socket      string `json:"socket"`
	Token       string `json:"token"`
	Session     string `json:"session"`
	SampleOut   string `json:"sample_out,omitempty"`
	GateSeconds int    `json:"gate_seconds"`
}

// writeHookSettings creates a settings file passed with --settings. The workspace's own .claude
// directory is never touched.
func writeHookSettings(cfg RunConfig) (string, error) {
	if cfg.RunDir == "" {
		return "", errors.New("claude run directory is required")
	}
	if err := os.MkdirAll(cfg.RunDir, 0o700); err != nil {
		return "", err
	}
	write := func(name string, v any) (string, error) {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return "", err
		}
		path := filepath.Join(cfg.RunDir, name)
		_ = os.Remove(path)
		return path, os.WriteFile(path, b, 0o600)
	}
	hookFile, err := write("hook.json", HookConfig{Socket: cfg.SocketPath, Token: cfg.SocketToken, Session: cfg.SupervisorSessionID, SampleOut: cfg.PostFailSamplePath, GateSeconds: int(cfg.GateTimeout.Seconds())})
	if err != nil {
		return "", err
	}
	hooks := map[string]any{}
	for _, ev := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop"} {
		// If Claude itself gives up on a hook, it falls back to its own rules, which deny commands. The
		// margin makes our answer arrive first.
		entry := map[string]any{"hooks": []map[string]any{{
			"timeout": int(cfg.GateTimeout.Seconds()) + 60,
			"type":    "command",
			"command": fmt.Sprintf("%s hook --config %s --event %s", shellQuote(cfg.AgctlBin), shellQuote(hookFile), ev),
		}}}
		if strings.Contains(ev, "ToolUse") {
			entry["matcher"] = "*"
		}
		hooks[ev] = []any{entry}
	}
	return write("settings.json", map[string]any{"hooks": hooks})
}

// writeCommandTool describes `agctl mcp` to Claude Code. It is started directly, not through a shell.
func writeCommandTool(cfg RunConfig) (string, error) {
	b, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"agctl": map[string]any{
		"command": cfg.AgctlBin, "args": []string{"mcp", "--config", filepath.Join(cfg.RunDir, "hook.json")},
	}}})
	if err != nil {
		return "", err
	}
	path := filepath.Join(cfg.RunDir, "mcp.json")
	_ = os.Remove(path)
	return path, os.WriteFile(path, b, 0o600)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Run is one live Claude Code process. A follow-up prompt is a new process that resumes the session.
type Run struct {
	cfg    RunConfig
	st     *store.SQLiteStore
	cmd    *exec.Cmd
	stderr bytes.Buffer
	done   chan struct{}
	tree   *recovery.Tracker

	mu         sync.Mutex
	stopReason string
	res        RunResult
}

// Start launches Claude Code with cfg.Prompt.
func Start(ctx context.Context, st *store.SQLiteStore, cfg RunConfig) (*Run, error) {
	if cfg.ClaudeBin == "" {
		cfg.ClaudeBin = "claude"
	}
	if cfg.Driver == nil {
		cfg.Driver = runtime.NativeDriver{}
	}
	var err error
	if cfg.settingsPath, err = writeHookSettings(cfg); err != nil {
		return nil, fmt.Errorf("write hook settings: %w", err)
	}
	if cfg.CommandTool {
		if cfg.mcpPath, err = writeCommandTool(cfg); err != nil {
			return nil, fmt.Errorf("write tool settings: %w", err)
		}
	}
	cmd, err := cfg.Driver.Prepare(ctx, runtime.Spec{Worktree: cfg.WorktreePath, Command: append([]string{cfg.ClaudeBin}, BuildArgs(cfg)...)})
	if err != nil {
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "ANTHROPIC_API_KEY=") { // use the subscription login
			cmd.Env = append(cmd.Env, e)
		}
	}
	// Claude Code runs git itself. A repository must not choose a program for that.
	cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false")
	if cfg.CommandTool {
		cmd.Env = append(cmd.Env, fmt.Sprintf("MCP_TOOL_TIMEOUT=%d", cfg.CallTimeout.Milliseconds()))
	}
	if len(cfg.ExtraPath) > 0 {
		cmd.Env = append(cmd.Env, "PATH="+strings.Join(append(append([]string{}, cfg.ExtraPath...), os.Getenv("PATH")), ":"))
	}
	r := &Run{cfg: cfg, st: st, cmd: cmd, done: make(chan struct{})}
	r.cfg.Prompt = ""
	cmd.Stderr = &r.stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	r.res.StartedAtUTC = time.Now().UTC()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start claude: %w", err)
	}
	r.res.PID = cmd.Process.Pid
	r.res.PGID, _ = syscall.Getpgid(r.res.PID)
	if err := recovery.RecordProcessIdentity(ctx, st, recovery.LinuxProcInspector{}, cfg.SupervisorSessionID, r.res.PID, r.res.PGID); err != nil {
		r.res.Err = fmt.Errorf("record process identity: %w", err)
	}
	r.tree = recovery.Track(r.res.PID)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	go r.run(scanner)
	return r, nil
}

func (r *Run) Done() <-chan struct{} { return r.done }
func (r *Run) PID() int              { return r.res.PID }
func (r *Run) PGID() int             { return r.res.PGID }

// Result is complete once Done is closed.
func (r *Run) Result() RunResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.res
}

// Stop terminates the process group. Headless Claude Code has no request to interrupt only the turn.
func (r *Run) Stop(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopReason != "" {
		return
	}
	r.stopReason = reason
	r.tree.Sample()
	go func() {
		// The group belongs to a child not yet reaped, so its ID cannot have been reused.
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
			select {
			case <-r.done:
				return
			default:
			}
			_ = syscall.Kill(-r.res.PGID, sig)
			select {
			case <-r.done:
				return
			case <-time.After(5 * time.Second):
			}
		}
	}()
}

// checkTools compares the tools Claude Code reports at the start with the ones this session should have. done
// is false for lines that say nothing about it.
func (r *Run) checkTools(line []byte) (done bool, problem string) {
	var f struct {
		Type, Subtype string
		Tools         *[]string
		Servers       []struct{ Name string } `json:"mcp_servers"`
	}
	if json.Unmarshal(line, &f) != nil {
		return false, ""
	}
	if f.Type != "system" || f.Subtype != "init" {
		if f.Type == "assistant" || f.Type == "stream_event" || f.Type == "user" {
			return true, "Claude Code began without saying which tools it has, so the session was refused"
		}
		return false, ""
	}
	if f.Tools == nil {
		return true, "Claude Code did not say which tools it has, so the session was refused"
	}
	want := map[string]bool{}
	for _, t := range strings.Split(r.cfg.Tools, ",") {
		want[t] = true
	}
	if r.cfg.CommandTool {
		want[replay.RunTool] = true
	}
	var extra, missing []string
	for _, t := range *f.Tools {
		if !want[t] {
			extra = append(extra, t)
		}
		delete(want, t)
	}
	for t := range want {
		missing = append(missing, t)
	}
	for _, s := range f.Servers {
		if !r.cfg.CommandTool || s.Name != "agctl" {
			extra = append(extra, "server "+s.Name)
		}
	}
	sort.Strings(missing)
	switch {
	case len(extra) > 0:
		return true, "Claude Code has tools this session must not have, so it was refused: " + strings.Join(extra, ", ")
	case len(missing) > 0:
		return true, "Claude Code lacks tools this session needs, so it was refused: " + strings.Join(missing, ", ")
	}
	return true, ""
}

func (r *Run) run(scanner *bufio.Scanner) {
	mapper := replay.NewClaudeStreamMapper(replay.ReplayContext{
		SupervisorSessionID: r.cfg.SupervisorSessionID, AccountProfileID: r.cfg.AccountProfileID,
		RepoID: r.cfg.RepoID, WorktreePath: r.cfg.WorktreePath, Branch: r.cfg.Branch, RunKey: r.cfg.RunKey,
	})
	sawTerminal := false
	conv := recorder{rec: r.cfg.Conversation, streamed: map[string]bool{}}
	checked := false
	for scanner.Scan() {
		if !checked {
			if done, problem := r.checkTools(scanner.Bytes()); done {
				checked = true
				if r.cfg.ToolsChecked != nil {
					r.cfg.ToolsChecked(problem)
				}
				if problem != "" {
					r.mu.Lock()
					r.res.Err = errors.New(problem)
					r.mu.Unlock()
					_ = syscall.Kill(-r.res.PGID, syscall.SIGKILL)
					break
				}
			}
		}
		conv.line(scanner.Text())
		for _, ev := range mapper.MapLine(scanner.Text(), time.Now().UTC()) {
			sawTerminal = sawTerminal || ev.EventType == schema.EventSessionEnded
			ir, err := r.st.IngestEvent(context.Background(), ev)
			r.mu.Lock()
			switch {
			case err != nil:
				r.res.Err = fmt.Errorf("ingest claude stream event: %w", err)
			case ir.Duplicate:
				r.res.EventsDeduped++
			default:
				r.res.EventsIngested++
			}
			r.mu.Unlock()
		}
	}
	if scanner.Err() != nil {
		// Nothing reads its output any more, so it must not be left running.
		_ = syscall.Kill(-r.res.PGID, syscall.SIGTERM)
	}

	waitErr := r.cmd.Wait()
	r.mu.Lock()
	r.res.EndedAtUTC = time.Now().UTC()
	if waitErr != nil {
		r.res.ExitCode = -1
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			r.res.ExitCode = ee.ExitCode()
		}
		if r.res.Err == nil && r.stopReason == "" {
			r.res.Err = fmt.Errorf("claude exited (%d): %s", r.res.ExitCode, redact.TruncateSummary(r.stderr.String(), 200))
		}
	}
	exitCode, stopReason, runErr := r.res.ExitCode, r.stopReason, r.res.Err
	r.mu.Unlock()

	r.cfg.Conversation.Settle(true)
	if runErr != nil {
		r.cfg.Conversation.Say(fmt.Sprintf("claude:%d:end", r.res.PID), conversation.Notice, runErr.Error())
		_, _ = r.st.IngestEvent(context.Background(), schema.NormalizedEvent{
			DedupKey:            fmt.Sprintf("claude:%s:error:%d", r.cfg.SupervisorSessionID, r.res.PID),
			SupervisorSessionID: r.cfg.SupervisorSessionID, Provider: "claude-code",
			Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceInferred, EventType: schema.EventErrorRaised,
			Payload: map[string]any{"code": "session_ended_with_error", "message": redact.TruncateSummary(runErr.Error(), 240)},
		})
	}
	_ = recovery.FinalizeOnExit(context.Background(), r.st, r.cfg.SupervisorSessionID, "claude-code", exitCode, sawTerminal, stopReason)

	// Anything the agent left in its process group ends with it.
	if r.res.PGID > 0 && syscall.Kill(-r.res.PGID, 0) == nil {
		r.mu.Lock()
		r.res.OrphansDetected = true
		r.mu.Unlock()
		_ = syscall.Kill(-r.res.PGID, syscall.SIGTERM)
		time.Sleep(300 * time.Millisecond)
		_ = syscall.Kill(-r.res.PGID, syscall.SIGKILL)
	}
	recovery.ReportCleanup(r.st, r.cfg.SupervisorSessionID, "claude-code", fmt.Sprintf("%d-%d", r.res.PID, r.res.StartedAtUTC.UnixNano()), r.tree)
	close(r.done)
}
