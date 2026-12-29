package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"agent-supervisor/internal/supervisor"
)

// prepareDemo points the supervisor at simulated providers and creates disposable repositories.
func prepareDemo(cfg *supervisor.Config) error {
	bin := filepath.Join(cfg.StateDir, "demo-bin")
	cfg.CodexHome = filepath.Join(cfg.StateDir, "demo-codex-home")
	for _, d := range []string{bin, cfg.CodexHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	for _, name := range []string{"claude", "codex"} {
		script := fmt.Sprintf("#!/bin/sh\nexec '%s' fake-%s \"$@\"\n", strings.ReplaceAll(cfg.LimctlBin, "'", `'\''`), name)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			return err
		}
	}
	cfg.ClaudeBin, cfg.CodexBin = filepath.Join(bin, "claude"), filepath.Join(bin, "codex")
	for _, name := range demoRepos {
		dir := demoRepo(*cfg, name)
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# "+name+"\n\nDisposable demo repository.\n"), 0o644); err != nil {
			return err
		}
		for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=Demo", "-c", "user.email=demo@example.invalid", "commit", "-q", "-m", "Initial commit"}} {
			if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
				return fmt.Errorf("create demo repository: %w: %s", err, out)
			}
		}
	}
	return nil
}

var demoRepos = []string{"storefront", "billing-api"}

func demoRepo(cfg supervisor.Config, name string) string {
	return filepath.Join(cfg.StateDir, "demo-workspaces", name)
}

// seedDemo starts a varied set of sessions the first time, through the same path a user would.
func seedDemo(sup *supervisor.Supervisor, cfg supervisor.Config) {
	if have, err := sup.Store.ListSessions(context.Background(), 1); err != nil || len(have) > 0 {
		return
	}
	commands := supervisor.IsolatedCommands // a real sandbox, also in the demo
	if !sup.Sandbox().Available {
		commands = supervisor.WorkspaceWrite // then without commands
	}
	for _, r := range []supervisor.StartRequest{
		{Provider: supervisor.Codex, Workspace: demoRepo(cfg, "billing-api"), Prompt: "loop", Title: "Fix the failing date test"},
		{Provider: supervisor.Codex, Workspace: demoRepo(cfg, "billing-api"), Prompt: "crash", Title: "Upgrade the build toolchain"},
		{Provider: supervisor.Codex, Workspace: demoRepo(cfg, "storefront"), Prompt: "slow", Title: "Run the end-to-end suite"},
		{Provider: supervisor.Codex, Workspace: demoRepo(cfg, "storefront"), Prompt: "patch", Title: "Correct the date picker"},
		{Provider: supervisor.Claude, Workspace: demoRepo(cfg, "storefront"), Prompt: "Check the project with one command", Access: commands},
		{Provider: supervisor.Claude, Workspace: demoRepo(cfg, "billing-api"), Prompt: "Find where invoice dates ignore the customer's timezone, and fix it", Access: supervisor.WorkspaceWrite},
	} {
		if _, err := sup.Start(r); err != nil {
			cfg.Log.Error("start demo session", "err", err)
		}
	}
}
