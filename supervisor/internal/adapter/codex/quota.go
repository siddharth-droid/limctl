package codex

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"agent-supervisor/internal/codexlimits"
)

// ReadQuota asks Codex for the account's limits and ends. It opens no thread and starts no turn, so no
// model runs.
func ReadQuota(ctx context.Context, bin, home string, extraPath []string, profileID string) (codexlimits.Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, codexlimits.Args...)
	cmd.Dir = os.TempDir() // not a project, so no project settings apply
	cmd.Env = environment(os.Environ(), home, extraPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return codexlimits.Answer{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return codexlimits.Answer{}, err
	}
	if err := cmd.Start(); err != nil {
		return codexlimits.Answer{}, errors.New("Codex could not be started")
	}
	defer func() { _ = stdin.Close(); cancel(); _ = cmd.Wait() }()

	a, err := codexlimits.Ask(stdout, stdin, profileID)
	if err != nil && ctx.Err() != nil {
		err = errors.New("Codex did not answer in time")
	}
	return a, err
}
