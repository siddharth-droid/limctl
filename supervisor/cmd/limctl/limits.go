package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/supervisor"
)

// claudeLimits manages the status line of Claude Code, here or, with --windows, on the Windows side.
func claudeLimits(args []string) error {
	rest := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--windows" || a == "-windows" })
	if len(rest) < len(args) {
		return windowsLimits(rest)
	}
	in, where, err := ownLimits()
	if err != nil {
		return err
	}
	if err := claudelimits.CLI(rest, in, where, os.Stdin, os.Stdout); err != nil {
		return err
	}
	if helper := helperPath(); len(rest) == 0 && helper != "" {
		fmt.Println()
		return windowsLimits(nil)
	}
	return nil
}

func ownLimits() (claudelimits.Install, string, error) {
	where := "Claude Code on this computer"
	if supervisor.OnWSL() {
		where = "Claude Code in WSL"
	}
	self, err := os.Executable()
	if err != nil {
		return claudelimits.Install{}, "", err
	}
	dir, err := stateDir("", false)
	if err != nil {
		return claudelimits.Install{}, "", err
	}
	in, err := supervisor.LimitsInstall(dir, self)
	return in, where, err
}

// helperPath returns the Windows helper if it is installed next to limctl.
func helperPath() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	p := filepath.Join(filepath.Dir(self), "limctl-winobserve.exe")
	if _, err := os.Stat(p); err != nil || !supervisor.OnWSL() {
		return ""
	}
	return p
}

func windowsLimits(args []string) error {
	helper := helperPath()
	if helper == "" {
		return errors.New("this needs WSL and limctl-winobserve.exe next to limctl")
	}
	cmd := exec.Command(helper, append([]string{"claude-limits"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Dir = "/"
	var ee *exec.ExitError
	if err := cmd.Run(); errors.As(err, &ee) {
		if len(args) > 0 && (args[0] == "on" || args[0] == "off") {
			return errors.New("the change on Windows was not made")
		}
		return errors.New("the Windows helper reported a problem")
	} else if err != nil {
		return fmt.Errorf("the Windows helper does not start: %w", err)
	}
	return nil
}
