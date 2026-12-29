package recovery

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Process identifies one process; the start time guards against reused PIDs.
type Process struct {
	PID, PPID  int
	StartTicks int64
	Name       string // executable name only
}

// processes lists everything visible in /proc. It reads stat only, never arguments or environments.
func processes() map[int]Process {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	out := map[int]Process{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		s := string(b)
		open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		ticks, err := ParseProcStatStartTicks(s)
		if err != nil || open < 0 || end < open {
			continue
		}
		f := strings.Fields(s[end+1:])
		if f[0] == "Z" {
			continue // exited, waiting to be reaped
		}
		ppid, _ := strconv.Atoi(f[1])
		out[pid] = Process{PID: pid, PPID: ppid, StartTicks: ticks, Name: s[open+1 : end]}
	}
	return out
}

// Processes lists everything visible in /proc: identifiers and names only.
func Processes() map[int]Process { return processes() }

func descendants(all map[int]Process, root int) []Process {
	children := map[int][]Process{}
	for _, p := range all {
		children[p.PPID] = append(children[p.PPID], p)
	}
	var out []Process
	for queue := []int{root}; len(queue) > 0; queue = queue[1:] {
		for _, c := range children[queue[0]] {
			out = append(out, c)
			queue = append(queue, c.PID)
		}
	}
	return out
}

// Descendants lists the live descendants of a process.
func Descendants(root int) []Process { return descendants(processes(), root) }

// Tracker remembers the descendants of an owned process. Agents put commands in process groups and
// sessions of their own, so signalling the agent's group alone can leave some behind.
type Tracker struct {
	root int
	mu   sync.Mutex
	seen map[int]Process
	stop chan struct{}
	once sync.Once
}

// Track samples the tree once a second until Cleanup. A process that both starts and is orphaned
// between two samples can be missed.
func Track(root int) *Tracker {
	t := &Tracker{root: root, seen: map[int]Process{}, stop: make(chan struct{})}
	t.Sample()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				t.Sample()
			case <-t.stop:
				return
			}
		}
	}()
	return t
}

// Sample records the current descendants, including those of processes seen earlier.
func (t *Tracker) Sample() {
	all := processes()
	t.mu.Lock()
	defer t.mu.Unlock()
	roots := []int{t.root}
	for pid, p := range t.seen {
		if now, ok := all[pid]; ok && now.StartTicks == p.StartTicks {
			roots = append(roots, pid)
		} else {
			delete(t.seen, pid)
		}
	}
	for _, r := range roots {
		for _, p := range descendants(all, r) {
			t.seen[p.PID] = p
		}
	}
}

func (t *Tracker) alive() []Process {
	all := processes()
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Process
	for pid, p := range t.seen {
		if now, ok := all[pid]; ok && now.StartTicks == p.StartTicks {
			out = append(out, now)
		}
	}
	return out
}

// Cleanup runs after the owned process has exited. It ends descendants that are still running, each
// verified by PID and start time, and returns how many were found and any that would not end.
func (t *Tracker) Cleanup() (found int, remaining []Process) {
	t.once.Do(func() { close(t.stop) })
	remaining = t.alive()
	// Give processes that are already exiting a moment.
	for end := time.Now().Add(500 * time.Millisecond); len(remaining) > 0 && time.Now().Before(end); remaining = t.alive() {
		time.Sleep(50 * time.Millisecond)
	}
	found = len(remaining)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, p := range remaining {
			_ = syscall.Kill(p.PID, sig)
		}
		for end := time.Now().Add(time.Second); len(remaining) > 0 && time.Now().Before(end); remaining = t.alive() {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return found, remaining
}
