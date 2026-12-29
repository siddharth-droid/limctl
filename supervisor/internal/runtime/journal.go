//go:build linux

package runtime

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"agent-supervisor/internal/guard"
)

// ident tells whether a file is still the same one with the same content, without reading it.
type ident struct {
	Dev, Ino     uint64
	Mode         uint32
	Size         int64
	Mtime, Ctime int64
}

func identOf(st unix.Stat_t) ident {
	return ident{Dev: st.Dev, Ino: st.Ino, Mode: st.Mode, Size: st.Size, Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano()}
}

func (a ident) dir() bool             { return a.Mode&unix.S_IFMT == unix.S_IFDIR }
func (a ident) sameFile(b ident) bool { return a.Dev == b.Dev && a.Ino == b.Ino }

// same compares two states of a file. Programs can set every time but ctime, so ctime counts unless our own
// renaming has just changed it. Folders are the same as long as they are folders: what is in them is compared
// one by one.
func (a ident) same(b ident, ctime bool) bool {
	if a.dir() && b.dir() {
		return true
	}
	return a.sameFile(b) && a.Mode == b.Mode && a.Size == b.Size && a.Mtime == b.Mtime && (!ctime || a.Ctime == b.Ctime)
}

// settle is longer than the coarsest step of a file system's clock in use on Linux.
const settle = 20 * time.Millisecond

// snapshot records the state of everything in the workspace, except inside directories that are never written.
func snapshot(root string) (self ident, all map[string]ident, err error) {
	all = map[string]ident{}
	recent := []string{}
	look := func(path, rel string) bool {
		var st unix.Stat_t
		if unix.Lstat(path, &st) != nil {
			delete(all, rel)
			return false
		}
		all[rel] = identOf(st)
		return time.Since(time.Unix(0, st.Ctim.Nano())) < settle
	}
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if p == root {
			return err
		}
		rel := p[len(root)+1:]
		if err != nil { // unreadable, or gone: a command cannot read it either
			return nil
		}
		if look(p, rel) {
			recent = append(recent, rel)
		}
		if e.IsDir() && guard.Name(e.Name()) {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return self, nil, err
	}
	// A file that changed a moment ago could change again without its times showing it. Look once more when
	// the clock has moved on.
	if len(recent) > 0 {
		time.Sleep(settle)
		for _, rel := range recent {
			look(filepath.Join(root, rel), rel)
		}
	}
	var st unix.Stat_t
	if err := unix.Lstat(root, &st); err != nil {
		return self, nil, err
	}
	return identOf(st), all, nil
}

// The journal of a copy says what is about to happen before it happens. It is written for the case that this
// process is killed. A power failure can lose its last lines.
const (
	opStart = "start"
	opTemp  = "temp"  // a temporary file is about to be written
	opPlace = "place" // it is complete and about to get its name
	opTake  = "take"  // a file is about to be deleted, under a temporary name first
	opDone  = "done"
	opSkip  = "skip" // refused, for a reason that was reported
	opEnd   = "end"
)

type entry struct {
	Op        string `json:"op"`
	Path      string `json:"path,omitempty"`
	Temp      string `json:"temp,omitempty"`
	New       *ident `json:"new,omitempty"`
	Old       *ident `json:"old,omitempty"`
	Part      bool   `json:"part,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Workspace string `json:"workspace,omitempty"`
}

type journal struct {
	f       *os.File
	settled map[string]bool
}

var errJournal = errors.New("the record of the copy could not be written, so it was stopped")

func startJournal(l *Layer, owner string) (*journal, error) {
	f, err := os.OpenFile(filepath.Join(l.dir, "journal"), os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	j := &journal{f: f, settled: map[string]bool{}}
	return j, errors.Join(j.write(entry{Op: opStart, Owner: owner, Workspace: l.workspace, Old: &l.root}), f.Sync())
}

func (j *journal) write(e entry) error {
	if e.Op == opDone || e.Op == opSkip {
		j.settled[e.Path] = true
	}
	b, err := json.Marshal(e)
	if err == nil {
		_, err = j.f.Write(append(b, '\n'))
	}
	if err != nil {
		return errors.Join(errJournal, err)
	}
	testStep("wrote "+e.Op, e.Path)
	return nil
}

func tempPrefix(dir string) string { return ".limctl-" + filepath.Base(dir) + "-" }

// Interrupted describes a copy that did not finish because its process died. The command itself had ended, and
// is never run again.
type Interrupted struct {
	Owner      string
	Workspace  string
	Applied    []string // changed or deleted, as the command did
	NotApplied []string // as before the copy
	Unclear    []string // to be looked at
}

// RecoverLayers finds interrupted copies below dir and removes the temporary files they left in workspaces. It
// neither continues them nor deletes the layers.
func RecoverLayers(dir string) ([]Interrupted, error) {
	found, err := filepath.Glob(filepath.Join(dir, "layer-*", "journal"))
	var out []Interrupted
	for _, p := range found {
		r, open, e := recoverLayer(filepath.Dir(p))
		err = errors.Join(err, e)
		if open {
			out = append(out, r)
		}
	}
	return out, err
}

func recoverLayer(dir string) (r Interrupted, open bool, err error) {
	f, err := os.OpenFile(filepath.Join(dir, "journal"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return r, false, err
	}
	defer f.Close()
	var root ident
	state := map[string]entry{} // the last word on each path
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var e entry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			break // the last line, cut short
		}
		switch e.Op {
		case opStart:
			open, r.Owner, r.Workspace = true, e.Owner, e.Workspace
			if e.Old != nil {
				root = *e.Old
			}
		case opEnd:
			return r, false, nil
		default:
			state[e.Path] = e
		}
	}
	if !open {
		return r, false, nil
	}
	ws, wsErr := openDir(unix.AT_FDCWD, r.Workspace)
	if wsErr == nil {
		defer unix.Close(ws)
		var st unix.Stat_t
		if unix.Fstat(ws, &st) != nil || !root.sameFile(identOf(st)) {
			wsErr = errMoved
		}
	}
	for p, e := range state {
		switch {
		case e.Op == opDone:
			r.Applied = append(r.Applied, p)
		case e.Op == opSkip:
			r.NotApplied = append(r.NotApplied, p)
		case wsErr != nil:
			r.Unclear = append(r.Unclear, p)
		default:
			list := &r.Unclear
			if d, err := beneath(ws, filepath.Dir(p)); err == nil {
				list = map[progress]*[]string{applied: &r.Applied, notApplied: &r.NotApplied, unclear: &r.Unclear}[settleStep(d, e)]
				_ = unix.Close(d)
			}
			*list = append(*list, p)
		}
	}
	// What the journal does not mention was not reached.
	if up, e := openDir(unix.AT_FDCWD, filepath.Join(dir, "up")); e == nil {
		defer unix.Close(up)
		list, _ := names(up)
		for _, n := range list {
			_ = leaves(up, n, n, func(p string) error {
				if _, known := state[p]; !known {
					r.NotApplied = append(r.NotApplied, p)
				}
				return nil
			})
		}
	}
	for _, s := range [][]string{r.Applied, r.NotApplied, r.Unclear} {
		sort.Strings(s)
	}
	return r, true, errors.Join(sc.Err(), wsErr)
}

type progress int

const (
	unclear progress = iota
	applied
	notApplied
)

// settleStep finds out how far one step came, removes its temporary file, and puts back the workspace's own
// version if that is what the temporary name now holds.
func settleStep(dir int, e entry) progress {
	name := filepath.Base(e.Path)
	tmp, hasTmp := lstat(dir, e.Temp)
	now, exists := lstat(dir, name)
	drop := func(o progress) progress {
		if unix.Unlinkat(dir, e.Temp, 0) != nil {
			return unclear
		}
		return o
	}
	switch e.Op {
	case opTemp:
		if hasTmp {
			return drop(notApplied)
		}
		return notApplied
	case opPlace:
		isNew := exists && e.New.sameFile(identOf(now))
		switch {
		case hasTmp && e.New.sameFile(identOf(tmp)): // not placed yet, or put back
			return drop(notApplied)
		case hasTmp && isNew && e.Old != nil && e.Old.same(identOf(tmp), false):
			return drop(applied)
		case hasTmp && isNew: // an edit made at the last moment
			if unix.Renameat2(dir, e.Temp, dir, name, unix.RENAME_EXCHANGE) == nil {
				return drop(notApplied)
			}
		case !hasTmp && isNew:
			return applied
		}
	case opTake:
		switch {
		case hasTmp && !e.Part && e.Old.same(identOf(tmp), false):
			return drop(applied)
		case hasTmp:
			if unix.Renameat2(dir, e.Temp, dir, name, unix.RENAME_NOREPLACE) == nil {
				return notApplied
			}
		case exists && e.Old.sameFile(identOf(now)):
			return notApplied
		case !exists && !e.Part:
			return applied
		}
	}
	return unclear
}
