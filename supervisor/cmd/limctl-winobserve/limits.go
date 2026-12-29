//go:build windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agent-supervisor/internal/build"
	"agent-supervisor/internal/claudelimits"
)

// limitsDir holds the reading, the record for the undo, and a copy of this program. Claude Code runs the
// program often, so it must not lie in WSL: starting it there would be slow, and could start WSL.
func limitsDir() string {
	dir := os.Getenv("LOCALAPPDATA")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, "AppData", "Local")
	}
	return filepath.Join(dir, "limctl")
}

func limitsInstall() claudelimits.Install {
	dir := limitsDir()
	claude := os.Getenv("CLAUDE_CONFIG_DIR")
	if claude == "" {
		home, _ := os.UserHomeDir()
		claude = filepath.Join(home, ".claude")
	}
	return claudelimits.Install{Settings: filepath.Join(claude, "settings.json"), Program: filepath.Join(dir, "limctl-winobserve.exe"),
		Limits: filepath.Join(dir, "claude-limits.json"), Record: filepath.Join(dir, "claude-status-line.json"), Flag: " --windows", Shell: hasGitBash()}
}

// hasGitBash looks where Claude Code's documentation says it looks: a named program, then Git for Windows.
func hasGitBash() bool {
	try := []string{os.Getenv("CLAUDE_CODE_GIT_BASH_PATH")}
	if git, err := exec.LookPath("git.exe"); err == nil {
		try = append(try, filepath.Join(filepath.Dir(filepath.Dir(git)), "bin", "bash.exe"))
	}
	for _, v := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		try = append(try, filepath.Join(os.Getenv(v), "Git", "bin", "bash.exe"))
	}
	try = append(try, filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Git", "bin", "bash.exe"))
	for _, p := range try {
		if fi, err := os.Stat(p); filepath.IsAbs(p) && err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func claudeLimits(args []string) error {
	in := limitsInstall()
	was := in.IsOn()
	if err := claudelimits.CLI(args, in, "Claude Code on Windows", os.Stdin, os.Stdout); err != nil {
		return err
	}
	if on := in.IsOn(); on && !was || on && len(args) > 0 && args[0] == "on" {
		return keepCopy(in.Program)
	}
	if !in.IsOn() {
		_ = os.Remove(in.Program) // fails harmlessly while Claude Code is just running it
		if _, err := os.Stat(in.Limits); err == nil && len(args) > 0 && args[0] == "off" {
			fmt.Println("The last reading stays in", filepath.Dir(in.Limits))
		}
	}
	return nil
}

func keepCopy(to string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if self == to {
		return nil
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to + ".new")
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	return os.Rename(to+".new", to)
}

// refreshCopy replaces the copy that Claude Code runs after an upgrade. An older version, or a build for development,
// that is started beside the installed one leaves it alone: it may not be able to read what the other one stored.
func refreshCopy(to string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	a, err1 := os.ReadFile(self)
	b, err2 := os.ReadFile(to)
	if err1 != nil || err2 == nil && bytes.Equal(a, b) {
		return err1
	}
	if err2 == nil {
		out, err := run(10*time.Second, to, "version")
		if f := strings.Fields(string(out)); err == nil && len(f) > 1 && !build.Follows(build.Version, f[1]) {
			return nil
		}
	}
	return keepCopy(to)
}
