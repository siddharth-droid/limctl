//go:build linux

package recovery

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestCleanupEndsCommandsThatLeftTheProcessGroup(t *testing.T) {
	// The child starts a command in a session of its own, as Codex and Claude do.
	cmd := exec.Command("sh", "-c", "setsid sleep 47 & setsid sh -c 'sleep 48' & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	bystander := exec.Command("sleep", "49")
	if err := bystander.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bystander.Process.Kill(); _ = bystander.Wait() }()
	tr := Track(cmd.Process.Pid)
	// On a busy machine the commands can be seen before setsid has moved them out of the group.
	left := func() (n int) {
		for _, p := range tr.alive() {
			if g, err := syscall.Getpgid(p.PID); err == nil && g != cmd.Process.Pid {
				n++
			}
		}
		return n
	}
	for end := time.Now().Add(5 * time.Second); left() < 2 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		tr.Sample()
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()
	if len(tr.alive()) == 0 {
		t.Fatal("fixture: the commands should survive a kill of the group")
	}
	found, remaining := tr.Cleanup()
	if found < 2 || len(remaining) != 0 {
		t.Fatalf("found %d, remaining %+v", found, remaining)
	}
	if err := bystander.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal("an unrelated process was killed")
	}
}
