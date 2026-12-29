//go:build linux

package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Limits bound what one command may use. They are kept by the kernel through a systemd scope of the user's
// own, which needs no privileges.
type Limits struct {
	MemoryMB  int
	Processes int
}

// DefaultLimits suit builds and tests of ordinary projects.
var DefaultLimits = Limits{MemoryMB: 4096, Processes: 512}

func (l Limits) wrap(command []string) (args, env []string) {
	if l == (Limits{}) {
		return command, []string{}
	}
	scope := []string{"/usr/bin/systemd-run", "--user", "--scope", "--quiet", "--collect", "-p", fmt.Sprintf("MemoryMax=%dM", l.MemoryMB), "-p", "MemorySwapMax=0",
		"-p", fmt.Sprintf("TasksMax=%d", l.Processes), "-p", "OOMPolicy=continue", "--"}
	// systemd-run only needs to find the user's service manager. Nothing of this reaches the command: the
	// sandbox clears its environment.
	return append(scope, command...), []string{"XDG_RUNTIME_DIR=" + os.Getenv("XDG_RUNTIME_DIR")}
}

// Check reports whether these limits can be kept here, by reading them back from a process that has them.
func (l Limits) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args, env := l.wrap([]string{"/bin/sh", "-c", `d=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup); cat "$d/memory.max" "$d/pids.max"`})
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("systemd-run cannot limit commands here: %w", err)
	}
	if got, want := strings.Fields(string(out)), fmt.Sprintf("[%d %d]", int64(l.MemoryMB)<<20, l.Processes); fmt.Sprint(got) != want {
		return fmt.Errorf("the limits were not applied: got %v, want %s", got, want)
	}
	return nil
}
