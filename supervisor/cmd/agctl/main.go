// Command agctl runs the local agent supervisor and its helper commands.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"agent-supervisor/internal/api"
	"agent-supervisor/internal/build"
	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/config"
	"agent-supervisor/internal/fakeagent"
	"agent-supervisor/internal/hookcmd"
	"agent-supervisor/internal/mcpcmd"
	"agent-supervisor/internal/supervisor"
)

const usage = `usage: agctl [command] [flags]

  observe        show account limits and running agents; it cannot start or control any
  claude-limits  let Claude Code's status line report your limits: status, on, off, clear
  serve          run the whole workspace, which can start agents (the default)
  setup          find the agents and remember where they are
  demo           the same as serve, with simulated agents and its own state
  login          print a one-time code for signing a browser in (add --demo for the demo)
  uninstall      undo the status line change, remove the programs, and say what data stays
  version        print the version

Run a command with -h to see its flags.
`

func main() {
	command, args := "serve", []string{}
	if len(os.Args) > 1 {
		command, args = os.Args[1], os.Args[2:]
	}
	var err error
	switch command {
	case "setup":
		err = setup(args)
	case "serve":
		err = serve(args, false, false)
	case "observe":
		err = serve(args, false, true)
	case "demo":
		err = serve(args, true, false)
	case "statusline": // run by Claude Code
		claudelimits.Tap(args, os.Stdin, os.Stdout)
	case "claude-limits":
		err = claudeLimits(args)
	case "uninstall":
		err = uninstall(args)
	case "version", "--version":
		fmt.Println(build.String())
	case "login":
		err = login(args)
	case "mcp": // run by Claude Code
		os.Exit(mcpcmd.Run(args, os.Stdin, os.Stdout, os.Stderr))
	case "hook": // run by Claude Code
		os.Exit(hookcmd.Run(args, os.Stdin, os.Stdout, os.Stderr))
	case "fake-codex": // run by demo mode
		os.Exit(fakeagent.Codex(args, os.Stdin, os.Stdout))
	case "fake-claude":
		os.Exit(fakeagent.Claude(args, os.Stdout))
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agctl:", err)
		os.Exit(1)
	}
}

func stateDir(flagValue string, demo bool) (string, error) {
	if flagValue != "" {
		return filepath.Abs(flagValue)
	}
	if c, err := userConfig(demo); err != nil || c.StateDir != "" {
		return c.StateDir, err
	}
	dir, err := supervisor.DefaultStateDir()
	if demo {
		dir += "-demo"
	}
	return dir, err
}

// userConfig loads the settings file. The demo ignores it.
func userConfig(demo bool) (config.Config, error) {
	if demo {
		return config.Config{}, nil
	}
	path, err := config.DefaultPath()
	if err != nil {
		return config.Config{}, err
	}
	return config.Load(path)
}

func serve(args []string, demo, observer bool) error {
	saved, err := userConfig(demo)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := "7717"
	if demo {
		port = "7718"
	}
	if saved.Addr == "" {
		saved.Addr = "127.0.0.1:" + port
	}
	addr := fs.String("addr", saved.Addr, "loopback address to listen on")
	state := fs.String("state-dir", "", "state directory (default: under ~/.local/state)")
	discover := fs.Bool("discover", saved.Discover == nil || *saved.Discover, "list agents started elsewhere (read-only)")
	cfg := supervisor.Config{Bwrap: saved.Bwrap, Toolchains: saved.Toolchains, Demo: demo, ObserverOnly: observer, ReviewTime: time.Second, ExtraPath: saved.ExtraPath, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	if observer { // someone trying it out should see what to do next, not a log
		cfg.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	if !demo {
		fs.StringVar(&cfg.ClaudeBin, "claude-bin", saved.ClaudeBin, "claude executable (default: search PATH)")
		fs.StringVar(&cfg.CodexBin, "codex-bin", saved.CodexBin, "codex executable (default: search PATH)")
		fs.StringVar(&cfg.CodexHome, "codex-home", saved.CodexHome, "CODEX_HOME for Codex (default: inherited)")
	}
	fs.StringVar(&cfg.Bwrap, "bwrap", saved.Bwrap, "bubblewrap program that isolates approved commands (default: search PATH)")
	fs.Func("toolchain", "directory that isolated commands can read, such as a Node.js installation; can be repeated", func(p string) error {
		cfg.Toolchains = append(cfg.Toolchains, p)
		return nil
	})
	helper := fs.String("windows-helper", "", "agctl-winobserve.exe, which lists agents running on Windows (default: next to agctl)")
	if saved.ApprovalMinutes == 0 {
		saved.ApprovalMinutes = config.DefaultApprovalMinutes
	}
	minutes := fs.Int("approval-minutes", saved.ApprovalMinutes, "minutes an approval request waits before it counts as declined, up to 60")
	_ = fs.Parse(args)
	if *minutes < 1 || *minutes > config.MaxApprovalMinutes {
		return fmt.Errorf("--approval-minutes must be between 1 and %d", config.MaxApprovalMinutes)
	}
	cfg.ApprovalTimeout = time.Duration(*minutes) * time.Minute
	cfg.Discover = *discover

	if cfg.StateDir, err = stateDir(*state, demo); err != nil {
		return err
	}
	if cfg.AgctlBin, err = os.Executable(); err != nil {
		return err
	}
	if cfg.WindowsHelper = *helper; cfg.WindowsHelper == "" && !demo {
		cfg.WindowsHelper = filepath.Join(filepath.Dir(cfg.AgctlBin), "agctl-winobserve.exe")
	}
	// Bind first: a refused address should not touch any state.
	l, err := api.Listen(*addr)
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("%s is in use. If that is agctl, sign in with: agctl login", *addr)
	}
	if err != nil {
		return err
	}
	defer l.Close()
	if demo {
		if err := prepareDemo(&cfg); err != nil {
			return err
		}
	}
	sup, err := supervisor.Open(cfg)
	if err != nil {
		return err
	}
	auth, err := api.OpenAuth(cfg.StateDir)
	if err != nil {
		return errors.Join(err, sup.Close())
	}
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "address"), []byte(l.Addr().String()), 0o600); err != nil {
		return errors.Join(err, sup.Close())
	}
	srv := api.New(sup, auth, l)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	loginCmd := "agctl login"
	if demo {
		loginCmd += " --demo"
		go seedDemo(sup, cfg)
	}
	if *state != "" {
		loginCmd += " --state-dir " + cfg.StateDir
	}
	if observer {
		fmt.Println("Observer: shows limits and running agents. It cannot start, control or approve anything.")
	}
	fmt.Printf("Dashboard: http://%s\n", strings.Replace(l.Addr().String(), "127.0.0.1", "localhost", 1))
	// A code is a credential for five minutes: show it to a person, never write it to a log file.
	if fi, err := os.Stdout.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		if code, _, err := auth.NewCode(); err == nil {
			fmt.Printf("Sign-in code: %s   (one use, 5 minutes)\n", code)
		}
	}
	fmt.Printf("Another code: %s\n", loginCmd)

	select {
	case err = <-served:
	case <-ctx.Done():
		stop() // a second signal ends the process immediately
		cfg.Log.Info("shutting down")
	}
	srv.Shutdown()
	return errors.Join(err, sup.Close())
}

func login(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	state := fs.String("state-dir", "", "state directory of the running supervisor")
	demo := fs.Bool("demo", false, "sign in to the demo")
	_ = fs.Parse(args)
	dir, err := stateDir(*state, *demo)
	if err != nil {
		return err
	}
	addr, err1 := os.ReadFile(filepath.Join(dir, "address"))
	token, err2 := api.ReadCLIToken(dir)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("no supervisor has run with state directory %s", dir)
	}
	req, err := http.NewRequest("POST", "http://"+string(addr)+"/api/v1/login-codes", bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return errors.New("the supervisor is not running")
	}
	defer res.Body.Close()
	var out struct{ Code string }
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&out) != nil {
		return fmt.Errorf("the supervisor refused the request (%s)", res.Status)
	}
	fmt.Printf("Open   http://%s\nCode   %s   (one use, 5 minutes)\n", strings.Replace(string(addr), "127.0.0.1", "localhost", 1), out.Code)
	return nil
}
