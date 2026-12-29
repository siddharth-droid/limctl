//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"agent-supervisor/internal/codexlimits"
	"agent-supervisor/internal/observe"
)

// How long one Codex may take, and how long it may take to end by itself. Its first start on a busy computer needs
// several seconds.
var codexLimit, codexGrace = 25 * time.Second, 3 * time.Second

func codexPlaces() codexlimits.Places {
	home, _ := os.UserHomeDir()
	return codexlimits.Places{Path: os.Getenv("PATH"), Home: home, Local: os.Getenv("LOCALAPPDATA"), Roaming: os.Getenv("APPDATA")}
}

// codexState says whether Codex is installed, without starting it.
func codexState() string {
	switch programs, broken := codexlimits.Find(codexPlaces()); {
	case len(programs) > 0:
		return observe.CodexFound
	case broken:
		return observe.CodexBroken
	}
	return observe.CodexMissing
}

// codexQuota asks the Codex of this Windows user for its limits, once, because the user asked.
func codexQuota() error {
	go func() { // the supervisor is gone or no longer waits: end, and Codex with this program
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(1)
	}()
	job, err := newContainer()
	if err != nil {
		return errors.New("Windows did not let agctl contain Codex, so it was not started")
	}
	programs, broken := codexlimits.Find(codexPlaces())
	a := codexlimits.Answer{Problem: "Codex was not found on Windows"}
	if broken {
		a.Problem = "npm has Codex installed on Windows, but its program is missing. Install it again with npm install -g @openai/codex"
	}
	end := time.Now().Add(codexLimit + 10*time.Second) // for all of them together; the supervisor waits a little longer
	for _, p := range programs {
		if time.Now().After(end) {
			break
		}
		if a, err = job.ask(p); err != nil {
			a = codexlimits.Answer{Problem: err.Error()}
		}
		if left := job.end(codexGrace); left > 0 {
			return errors.New("Codex was asked for its limits, but could not be ended afterwards")
		}
		if err == nil || !errors.Is(err, errNotStarted) && !errors.Is(err, codexlimits.ErrSilent) {
			break // otherwise this one does not work, and the next may
		}
	}
	return json.NewEncoder(os.Stdout).Encode(a)
}

var errNotStarted = errors.New("Codex is installed on Windows, but does not start. Run codex --version in a Windows terminal to see why")

// container is a job of Windows. This program is in it, so whatever Codex starts is in it from the first moment and
// cannot leave. When this program ends, for whatever reason, Windows ends the rest.
type container struct{ job windows.Handle }

func newContainer() (*container, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return nil, err
	}
	return &container{job}, windows.AssignProcessToJobObject(job, windows.CurrentProcess())
}

// ask starts one Codex directly, with fixed arguments and no shell.
func (c *container) ask(program string) (codexlimits.Answer, error) {
	cmd := exec.Command(program, codexlimits.Args...)
	cmd.Dir = os.TempDir() // not a project, so no project settings apply
	cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool {
		k, _, _ := strings.Cut(strings.ToUpper(e), "=")
		return k == "OPENAI_API_KEY" || k == "CODEX_API_KEY"
	})
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	in, err1 := cmd.StdinPipe()
	out, err2 := cmd.StdoutPipe()
	if err := errors.Join(err1, err2); err != nil {
		return codexlimits.Answer{}, err
	}
	if cmd.Start() != nil {
		return codexlimits.Answer{}, errNotStarted
	}
	var late atomic.Bool
	timer := time.AfterFunc(codexLimit, func() { late.Store(true); c.end(0) })
	a, err := codexlimits.Ask(out, in, "")
	timer.Stop()
	_ = in.Close() // Codex then ends by itself
	go func() { _ = cmd.Wait() }()
	switch {
	case err != nil && late.Load():
		err = errors.New("Codex on Windows did not answer in time")
	case errors.Is(err, codexlimits.ErrSignedOut):
		err = errors.New("Codex is not signed in on Windows. Run codex login in a Windows terminal")
	}
	return a, err
}

// end waits for everything Codex started to end, then ends it, and returns how many processes are left.
func (c *container) end(grace time.Duration) int {
	began := time.Now()
	for {
		left := c.others()
		waited := time.Since(began)
		if len(left) == 0 || waited > grace+5*time.Second {
			return len(left)
		}
		if waited >= grace {
			for _, pid := range left {
				c.kill(pid)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// others lists the processes in the job except this one.
func (c *container) others() (out []uint32) {
	var list struct {
		Assigned, Listed uint32
		PID              [1024]uintptr
	}
	const basicProcessIDList = 3
	if err := windows.QueryInformationJobObject(c.job, basicProcessIDList, uintptr(unsafe.Pointer(&list)), uint32(unsafe.Sizeof(list)), nil); err != nil {
		return []uint32{0} // unknown is not the same as none
	}
	for _, pid := range list.PID[:list.Listed] {
		if uint32(pid) != windows.GetCurrentProcessId() {
			out = append(out, uint32(pid))
		}
	}
	return
}

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// kill ends a process of the job. A PID can have passed to a stranger since it was listed, so that is checked on the
// open process.
func (c *container) kill(pid uint32) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	var in int32
	if ok, _, _ := isProcessInJob.Call(uintptr(h), uintptr(c.job), uintptr(unsafe.Pointer(&in))); ok != 0 && in != 0 {
		_ = windows.TerminateProcess(h, 1)
	}
}
