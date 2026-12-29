//go:build windows

// Command agctl-winobserve tells the supervisor in WSL which coding agents run on Windows. It is started
// by the supervisor, talks only over stdin and stdout, and ends when stdin closes. It opens no network
// port and needs no administrator rights. It changes nothing, except one setting of Claude Code when the user
// asks for that and confirms it.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"agent-supervisor/internal/build"
	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/realplaces"
)

const scanEvery = 5 * time.Second

func main() {
	cmd := "watch"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "watch":
		err = watch()
	case "once":
		agents, e := scan()
		if err = e; err == nil {
			err = json.NewEncoder(os.Stdout).Encode(observe.Report{Protocol: observe.Protocol, Agents: agents})
		}
	case "antigravity-quota":
		err = antigravityQuota()
	case "codex-quota":
		err = codexQuota()
	case "statusline": // run by Claude Code
		claudelimits.Tap(os.Args[2:], os.Stdin, os.Stdout)
		return
	case "claude-limits":
		err = claudeLimits(os.Args[2:])
	case "check-isolated": // for tests: fails if this would use the real folders of the Windows user
		if err = realplaces.Isolated(); err == nil {
			fmt.Println("isolated") // an answer, so that a program that never ran does not count
		}
	case "version":
		fmt.Println(build.String())
	default:
		err = errors.New("usage: agctl-winobserve [watch | once | antigravity-quota | codex-quota | claude-limits | version]")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func watch() error {
	requests := make(chan observe.Request)
	go func() {
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			var r observe.Request
			if json.Unmarshal(in.Bytes(), &r) == nil {
				requests <- r
			}
		}
		os.Exit(0) // the supervisor or WSL is gone
	}()
	out, limits := json.NewEncoder(os.Stdout), limitsInstall()
	if limits.IsOn() {
		_ = refreshCopy(limits.Program) // after an upgrade
	}
	statuses := make(chan *observe.ClaudeStatus, 1)
	var want, asking bool
	var status *observe.ClaudeStatus
	var asked, next, looked time.Time
	codex := ""
	tick := time.NewTicker(scanEvery)
	defer tick.Stop()
	for {
		agents, err := scan()
		r := observe.Report{Protocol: observe.Protocol, Agents: agents, Claude: status}
		if err != nil {
			r.Error = err.Error()
		}
		l, err := claudelimits.Load(limits.Limits)
		if err == nil {
			r.Limits = &l
		}
		r.LimitsProblem = claudelimits.Problem(err)
		r.LimitsOn = limits.IsOn()
		if time.Since(looked) > time.Minute {
			looked, codex = time.Now(), codexState()
		}
		r.Codex = codex
		if err := out.Encode(r); err != nil {
			return err
		}
		if want && !asking && !time.Now().Before(next) {
			running := false
			for _, a := range agents {
				running = running || a.Provider == observe.Claude
			}
			if running {
				asking, asked = true, time.Now()
				go func() { statuses <- claudeStatus() }()
			} else {
				status = nil
			}
		}
		select {
		case <-tick.C:
		case status = <-statuses:
			asking, next = false, time.Now().Add(observe.StatusPause(time.Since(asked)))
			if !want {
				status = nil
			}
		case q := <-requests:
			if want = q.ClaudeStatus; !want {
				status = nil
			}
			next = time.Time{}
		}
	}
}

// find locates a program the user installed. exec.LookPath never returns one from the current directory.
func find(name string, usual ...string) (string, error) {
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(append([]string{home}, usual...)...)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p, nil
		}
	}
	return exec.LookPath(name)
}

func run(limit time.Duration, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...)
	c.Dir = os.TempDir() // not a project, so no project settings apply
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return c.Output()
}

func claudeStatus() *observe.ClaudeStatus {
	st := &observe.ClaudeStatus{At: time.Now().UTC()}
	bin, err := find("claude.exe", ".local", "bin", "claude.exe")
	if err != nil {
		st.Error = "claude.exe was not found on Windows"
		return st
	}
	out, err := run(observe.StatusLimit, bin, "agents", "--json")
	if err != nil {
		st.Error = "Claude Code did not list its sessions"
		return st
	}
	if st.Sessions, err = observe.ParseClaudeAgents(out); err != nil {
		st.Error = err.Error()
	}
	return st
}

func antigravityQuota() error {
	bin, err := find("agy.exe", "AppData", "Local", "agy", "bin", "agy.exe")
	if err != nil {
		return errors.New("agy.exe was not found on Windows")
	}
	out, err := run(45*time.Second, bin, "usage", "--json")
	if err != nil {
		return errors.New("agy did not report its usage; check that it is signed in")
	}
	w, err := observe.ParseAntigravityUsage(out)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(w)
}

// ---- Windows

var (
	kernel32      = syscall.NewLazyDLL("kernel32.dll")
	queryPath     = kernel32.NewProc("QueryFullProcessImageNameW")
	versionDLL    = syscall.NewLazyDLL("version.dll")
	versionSize   = versionDLL.NewProc("GetFileVersionInfoSizeW")
	versionInfo   = versionDLL.NewProc("GetFileVersionInfoW")
	versionValue  = versionDLL.NewProc("VerQueryValueW")
	knownVersions = map[string]string{}
)

// scan lists processes. Only those that could be agents are opened, with the narrowest access right that
// gives a path and a start time; it does not allow reading memory or command lines.
func scan() ([]observe.Agent, error) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("list Windows processes: %w", err)
	}
	defer syscall.CloseHandle(snap)
	var all []observe.Raw
	index := map[int]int{}
	e := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	for err = syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
		index[int(e.ProcessID)] = len(all)
		all = append(all, observe.Raw{PID: int(e.ProcessID), PPID: int(e.ParentProcessID), Name: syscall.UTF16ToString(e.ExeFile[:])})
	}
	for i := range all {
		if !observe.Candidate(all[i].Name) {
			continue
		}
		inspect(&all[i])
		// Ancestors need a start time too, to tell a real parent from a reused PID.
		for pid, depth := all[i].PPID, 0; depth < 8; depth++ {
			j, ok := index[pid]
			if !ok || all[j].Start != "" {
				break
			}
			inspect(&all[j])
			pid = all[j].PPID
		}
	}
	return observe.Agents(observe.HostWindows, all, time.Now(), os.Getpid()), nil
}

func inspect(p *observe.Raw) {
	const queryLimited = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	h, err := syscall.OpenProcess(queryLimited, false, uint32(p.PID))
	if err != nil {
		return // another user's process: only its name is known
	}
	defer syscall.CloseHandle(h)
	var created, exited, kernel, user syscall.Filetime
	if syscall.GetProcessTimes(h, &created, &exited, &kernel, &user) == nil {
		p.StartedAt = time.Unix(0, created.Nanoseconds())
		p.Start = fmt.Sprint(uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime))
	}
	if !observe.Candidate(p.Name) {
		return
	}
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	if ok, _, _ := queryPath.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); ok != 0 {
		p.Path = syscall.UTF16ToString(buf[:n])
		p.Version = fileVersion(p.Path)
	}
}

// fileVersion reads the version stored in a program file, or "" when it has none.
func fileVersion(path string) string {
	if v, ok := knownVersions[path]; ok {
		return v
	}
	v := ""
	if name, err := syscall.UTF16PtrFromString(path); err == nil {
		if size, _, _ := versionSize.Call(uintptr(unsafe.Pointer(name)), 0); size > 0 {
			data := make([]byte, size)
			root, _ := syscall.UTF16PtrFromString(`\`)
			var info *[13]uint32 // VS_FIXEDFILEINFO
			var n uint32
			if ok, _, _ := versionInfo.Call(uintptr(unsafe.Pointer(name)), 0, size, uintptr(unsafe.Pointer(&data[0]))); ok != 0 {
				if ok, _, _ := versionValue.Call(uintptr(unsafe.Pointer(&data[0])), uintptr(unsafe.Pointer(root)), uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&n))); ok != 0 && n >= 16 {
					if ms, ls := info[2], info[3]; ms|ls != 0 {
						v = fmt.Sprintf("%d.%d.%d", ms>>16, ms&0xffff, ls>>16)
					}
				}
			}
		}
	}
	knownVersions[path] = v
	return v
}
