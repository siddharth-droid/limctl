//go:build linux

package runtime

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"golang.org/x/sys/unix"

	"agent-supervisor/internal/guard"
)

// Layer keeps what a command writes apart from the workspace. The command sees its changes at once, but the
// workspace changes only when Keep copies them, so a file that must not appear there never does.
type Layer struct {
	workspace, dir string
	root           ident            // the workspace itself
	before         map[string]ident // everything in it, just before the command started
}

// Changes is the result of Keep. Paths are relative to the workspace.
type Changes struct {
	Written   []string // created or changed
	Deleted   []string
	Blocked   []string // not kept, because a program on this computer would run what they say
	Skipped   []string // sockets, pipes and devices
	Conflicts []string // not kept, because the workspace changed there while the command ran; its version stays
	Failed    []string // not kept, because of an error
}

func newLayer(parent, workspace string) (*Layer, error) {
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "layer-")
	if err != nil {
		return nil, err
	}
	l := &Layer{workspace: workspace, dir: dir}
	for _, d := range []string{"lower", "up", "work", "merged"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			return nil, errors.Join(err, l.Discard())
		}
	}
	if l.root, l.before, err = snapshot(workspace); err != nil {
		return nil, errors.Join(err, l.Discard())
	}
	return l, nil
}

// mountLayer runs in namespaces of its own. Its text is fixed; the directory and the workspace are arguments.
// Paths given to the overlay are relative, so nothing in them can be taken for an option.
const mountLayer = `cd "$1" && mount --bind "$2" lower && mount -t overlay overlay -o lowerdir=lower,upperdir=up,workdir=work,userxattr merged && shift 2 && exec "$@"`

func (l *Layer) command(args []string) []string {
	return append([]string{"/usr/bin/unshare", "--user", "--map-root-user", "--mount", "--propagation", "private", "/bin/sh", "-c", mountLayer, "sh", l.dir, l.workspace}, args...)
}

// Discard removes the layer.
func (l *Layer) Discard() error { return removeLayers(l.dir) }

// RemoveLayers deletes every layer below dir. Only the supervisor that owns the directory may call it, and
// only after RecoverLayers has read what an interrupted copy left behind.
func RemoveLayers(dir string) error { return removeLayers(dir) }

// removeLayers also removes the directories without permissions that an overlay leaves behind.
func removeLayers(dir string) error {
	_ = filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if e != nil && e.IsDir() {
			_ = os.Chmod(p, 0o700)
			if err != nil {
				return nil
			}
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// keeping allows one copy at a time, so that two commands do not take each other's half-finished work for the
// user's.
var keeping sync.Mutex

// Keep copies the layer into the workspace. The command must have ended.
//
// Nothing outside the workspace can be reached: every step names one entry of an open directory and never
// follows a link. Nothing that changed in the workspace since the command started is replaced or deleted. A
// file appears complete or not at all. owner is handed back by RecoverLayers if this process dies before the
// copy ends.
func (l *Layer) Keep(owner string) (Changes, error) {
	keeping.Lock()
	defer keeping.Unlock()
	k := keeper{root: l.workspace, rootID: l.root, before: l.before, touched: map[uint64]bool{}, prefix: tempPrefix(l.dir)}
	up, err := openDir(unix.AT_FDCWD, filepath.Join(l.dir, "up"))
	if err != nil {
		return k.Changes, err
	}
	defer unix.Close(up)
	if k.ws, err = openDir(unix.AT_FDCWD, l.workspace); err != nil {
		return k.Changes, err
	}
	defer unix.Close(k.ws)
	if err := k.here(k.ws, ""); err != nil {
		return k.Changes, err
	}
	if k.log, err = startJournal(l, owner); err != nil {
		return k.Changes, err
	}
	defer k.log.f.Close()
	err = k.dir(up, k.ws, "", false)
	for _, s := range [][]string{k.Written, k.Deleted, k.Blocked, k.Skipped, k.Conflicts, k.Failed} {
		sort.Strings(s)
	}
	return k.Changes, errors.Join(err, k.errs, k.log.write(entry{Op: opEnd}))
}

type keeper struct {
	Changes
	root    string // path of the workspace
	rootID  ident
	ws      int // the open workspace
	before  map[string]ident
	touched map[uint64]bool // files of which this copy replaced or removed one name
	log     *journal
	prefix  string // of temporary names
	n       int
	errs    error
}

// testStep lets tests act at a certain point of a copy.
var testStep = func(point, path string) {}

var (
	errConflict = errors.New("changed in the workspace while the command ran")
	errMoved    = errors.New("the folder was moved or replaced")
)

func openDir(at int, name string) (int, error) {
	return unix.Openat(at, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func names(fd int) ([]string, error) {
	d, err := openDir(fd, ".")
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(d), "dir")
	defer f.Close()
	list, err := f.Readdirnames(-1)
	sort.Strings(list)
	return list, err
}

func lstat(fd int, name string) (st unix.Stat_t, ok bool) {
	return st, unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
}

func whiteout(st unix.Stat_t) bool { return st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == 0 }
func isDir(st unix.Stat_t) bool    { return st.Mode&unix.S_IFMT == unix.S_IFDIR }

// unchanged reports whether an entry of the workspace is what it was before the command started.
func (k *keeper) unchanged(path string, now unix.Stat_t, exists bool) bool {
	was, existed := k.before[path]
	if !exists || !existed {
		return exists == existed
	}
	return was.same(identOf(now), !k.touched[now.Ino])
}

// here checks that an open directory is still the one at this place in the workspace. Without it, a folder
// that another program moves elsewhere would take our writes with it.
func (k *keeper) here(dir int, rel string) error {
	var root, st unix.Stat_t
	if err := unix.Lstat(k.root, &root); err != nil || !k.rootID.sameFile(identOf(root)) {
		return errMoved
	}
	fd, err := beneath(k.ws, rel)
	if err != nil {
		return errMoved
	}
	defer unix.Close(fd)
	var want unix.Stat_t
	if unix.Fstat(fd, &want) != nil || unix.Fstat(dir, &st) != nil || !identOf(want).sameFile(identOf(st)) {
		return errMoved
	}
	return nil
}

// beneath opens a directory of the workspace without passing any link.
func beneath(root int, rel string) (int, error) {
	if rel == "" {
		rel = "."
	}
	return unix.Openat2(root, rel, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS})
}

func (k *keeper) skip(list *[]string, path string) error {
	*list = append(*list, path)
	return k.log.write(entry{Op: opSkip, Path: path})
}

func (k *keeper) done(list *[]string, path string) error {
	*list = append(*list, path)
	return k.log.write(entry{Op: opDone, Path: path})
}

// dir copies one directory. fresh means that the command deleted the directory and made it again, so that
// nothing of the old one may stay.
func (k *keeper) dir(up, ws int, rel string, fresh bool) error {
	list, err := names(up)
	if err != nil {
		return err
	}
	in := map[string]unix.Stat_t{}
	for _, n := range list {
		if st, ok := lstat(up, n); ok {
			in[n] = st
		}
	}
	// Would this directory become a git directory, or is it one already?
	before := rel != "" && guard.GitLike(func(n string) bool { _, ok := lstat(ws, n); return ok })
	after := rel != "" && guard.GitLike(func(n string) bool {
		if st, ok := in[n]; ok {
			return !whiteout(st)
		}
		_, ok := lstat(ws, n)
		return ok
	})
	for _, n := range list {
		st, path := in[n], filepath.Join(rel, n)
		if guard.Name(n) || guard.Linked(k.root, path) || before || after && guard.GitParts[n] {
			if err := k.skip(&k.Blocked, path); err != nil {
				return err
			}
			continue
		}
		switch err := k.entry(up, ws, n, path, st, fresh); {
		case errors.Is(err, errConflict), errors.Is(err, errMoved), errors.Is(err, unix.EEXIST), errors.Is(err, unix.ENOENT), errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
			// The workspace is not what it was, at the latest since we looked.
			if err := k.refuse(up, n, path, &k.Conflicts); err != nil {
				return err
			}
		case errors.Is(err, errJournal):
			return err
		case err != nil:
			k.errs = errors.Join(k.errs, fmt.Errorf("%s: %w", path, err))
			if err := k.refuse(up, n, path, &k.Failed); err != nil {
				return err
			}
		}
	}
	return nil
}

// refuse lists every change of the command at or below path that has not been dealt with.
func (k *keeper) refuse(up int, name, path string, list *[]string) error {
	return leaves(up, name, path, func(p string) error {
		if k.log.settled[p] {
			return nil
		}
		if guard.Path(p) {
			return k.skip(&k.Blocked, p)
		}
		return k.skip(list, p)
	})
}

// leaves calls f for every change in a layer: files, deletions, and directories with nothing in them.
func leaves(up int, name, path string, f func(string) error) error {
	st, ok := lstat(up, name)
	if !ok {
		return nil
	}
	if !isDir(st) {
		return f(path)
	}
	fd, err := openDir(up, name)
	if err != nil {
		return f(path)
	}
	defer unix.Close(fd)
	list, err := names(fd)
	if err != nil || len(list) == 0 {
		return f(path)
	}
	for _, n := range list {
		if err := leaves(fd, n, filepath.Join(path, n), f); err != nil {
			return err
		}
	}
	return nil
}

func opaque(fd int) bool {
	flag := make([]byte, 4)
	n, err := unix.Fgetxattr(fd, "user.overlay.opaque", flag)
	return err == nil && n == 1 && flag[0] == 'y'
}

func (k *keeper) entry(up, ws int, name, path string, st unix.Stat_t, fresh bool) error {
	now, exists := lstat(ws, name)
	testStep("looked", path)
	was, existed := k.before[path]
	mode := st.Mode & 0o777 // never set-user-ID and the like
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFCHR:
		switch {
		case !whiteout(st):
			return k.skip(&k.Skipped, path)
		case !exists:
			return nil // gone either way
		case isDir(now) && existed && was.dir():
			gone, err := k.clear(ws, name, path)
			if gone {
				return errors.Join(err, k.done(&k.Deleted, path))
			}
			return err
		case isDir(now) || !k.unchanged(path, now, true):
			return errConflict
		}
		if err := k.take(ws, name, path, false); err != nil {
			return err
		}
		return k.done(&k.Deleted, path)

	case unix.S_IFDIR:
		src, err := openDir(up, name)
		if err != nil {
			return err
		}
		defer unix.Close(src)
		made := false
		if !exists || !isDir(now) {
			if !k.unchanged(path, now, exists) {
				return errConflict
			}
			if exists {
				if err := k.take(ws, name, path, true); err != nil {
					return err
				}
			}
			if err := k.here(ws, filepath.Dir(path)); err != nil {
				return err
			}
			if err := unix.Mkdirat(ws, name, 0o700); err != nil {
				return err
			}
			made = true
		}
		dst, err := openDir(ws, name) // refuses a link that has appeared here since we looked
		if err != nil {
			return err
		}
		defer unix.Close(dst)
		fresh = fresh || opaque(src)
		if fresh && !made {
			if err := k.clearOthers(src, dst, path); err != nil {
				return err
			}
		}
		if made { // usable from the start, in case this process does not get to the end
			if err := k.chmod(dst, path, mode|0o700); err != nil {
				return err
			}
		}
		if err := k.dir(src, dst, path, fresh); err != nil {
			return err
		}
		if made {
			// A new directory whose whole content was refused should not stay behind.
			if left, err := names(dst); err == nil && len(left) == 0 {
				if in, _ := names(src); len(in) > 0 {
					return unix.Unlinkat(ws, name, unix.AT_REMOVEDIR)
				}
				if err := k.done(&k.Written, path); err != nil {
					return err
				}
			}
			return k.chmod(dst, path, mode)
		}
		if existed && was.dir() && mode != was.Mode&0o777 {
			if now.Mode&0o777 != was.Mode&0o777 {
				return k.skip(&k.Conflicts, path)
			}
			return k.chmod(dst, path, mode|now.Mode&0o7000)
		}
		return nil

	case unix.S_IFREG, unix.S_IFLNK:
		if exists && isDir(now) {
			// A folder gives way to a file only if all of it may go.
			if !existed || !was.dir() {
				return errConflict
			}
			if blocked, changed := k.holds(ws, name, path); blocked {
				return k.skip(&k.Blocked, path)
			} else if changed {
				return errConflict
			}
			if gone, err := k.clear(ws, name, path); err != nil || !gone {
				return errors.Join(err, errConflict)
			}
			exists = false
		} else if !k.unchanged(path, now, exists) {
			return errConflict
		}
		tmp, err := k.copy(up, ws, name, path, mode, st)
		if err != nil {
			return err
		}
		if err := k.place(ws, tmp, name, path, exists, was); err != nil {
			return err
		}
		return k.done(&k.Written, path)
	}
	return k.skip(&k.Skipped, path)
}

func (k *keeper) chmod(dir int, path string, mode uint32) error {
	testStep("permissions", path)
	if err := k.here(dir, path); err != nil {
		return err
	}
	return unix.Fchmod(dir, mode)
}

func (k *keeper) temp() string {
	k.n++
	return fmt.Sprintf("%s%d", k.prefix, k.n)
}

// copy makes a complete copy of a file or link beside its target.
func (k *keeper) copy(up, ws int, name, path string, mode uint32, st unix.Stat_t) (tmp string, err error) {
	tmp = k.temp()
	if err := k.log.write(entry{Op: opTemp, Path: path, Temp: tmp}); err != nil {
		return "", err
	}
	if err := k.here(ws, filepath.Dir(path)); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = unix.Unlinkat(ws, tmp, 0)
		}
	}()
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		buf := make([]byte, 4097)
		n, err := unix.Readlinkat(up, name, buf)
		if err != nil || n == len(buf) {
			return "", errors.Join(err, errors.New("unreadable link"))
		}
		return tmp, unix.Symlinkat(string(buf[:n]), ws, tmp)
	}
	in, err := unix.Openat(up, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	src := os.NewFile(uintptr(in), name)
	defer src.Close()
	out, err := unix.Openat(ws, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return "", err
	}
	dst := os.NewFile(uintptr(out), tmp)
	testStep("copying", path)
	_, err = io.Copy(dst, src)
	err = errors.Join(err, unix.Fchmod(out, mode))
	err = errors.Join(err, dst.Close())
	if err == nil {
		err = unix.UtimesNanoAt(ws, tmp, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW) // builds compare times
	}
	return tmp, err
}

// place gives a finished copy its name. Replacing swaps the two files, which the kernel does in one step, and
// only then looks at what was there: an edit made at the last moment is found, and put back.
func (k *keeper) place(ws int, tmp, name, path string, replace bool, was ident) (err error) {
	ours := true // tmp holds our copy, not the workspace's version
	defer func() {
		if err != nil && ours {
			_ = unix.Unlinkat(ws, tmp, 0)
		}
	}()
	st, ok := lstat(ws, tmp)
	if !ok {
		return errors.New("the copy disappeared")
	}
	e := entry{Op: opPlace, Path: path, Temp: tmp, New: ptr(identOf(st))}
	if replace {
		e.Old = &was
	}
	if err := k.log.write(e); err != nil {
		return err
	}
	testStep("placing", path)
	if err := k.here(ws, filepath.Dir(path)); err != nil {
		return err
	}
	if !replace {
		return unix.Renameat2(ws, tmp, ws, name, unix.RENAME_NOREPLACE)
	}
	if err := unix.Renameat2(ws, tmp, ws, name, unix.RENAME_EXCHANGE); err != nil {
		return err
	}
	testStep("placed", path)
	if old, ok := lstat(ws, tmp); !ok || !was.same(identOf(old), false) {
		if err := unix.Renameat2(ws, tmp, ws, name, unix.RENAME_EXCHANGE); err != nil {
			ours = false
			return fmt.Errorf("the workspace's version is now called %s: %v", tmp, err)
		}
		return errConflict
	}
	k.touched[was.Ino] = true
	return unix.Unlinkat(ws, tmp, 0)
}

// take removes a file that has not changed. It is renamed first and looked at again, for the same reason as in
// place. part means that something else is to take its place.
func (k *keeper) take(ws int, name, path string, part bool) error {
	was := k.before[path]
	tmp := k.temp()
	if err := k.log.write(entry{Op: opTake, Path: path, Temp: tmp, Old: &was, Part: part}); err != nil {
		return err
	}
	testStep("taking", path)
	if err := k.here(ws, filepath.Dir(path)); err != nil {
		return err
	}
	if err := unix.Renameat2(ws, name, ws, tmp, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	testStep("taken", path)
	if old, ok := lstat(ws, tmp); !ok || !was.same(identOf(old), false) {
		if err := unix.Renameat2(ws, tmp, ws, name, unix.RENAME_NOREPLACE); err != nil {
			return fmt.Errorf("the workspace's version is now called %s: %v", tmp, err)
		}
		return errConflict
	}
	k.touched[was.Ino] = true
	return unix.Unlinkat(ws, tmp, 0)
}

// holds says whether a folder contains protected files, or anything that changed since the command started.
func (k *keeper) holds(ws int, name, path string) (blocked, changed bool) {
	if guard.Name(name) || guard.Linked(k.root, path) {
		return true, false
	}
	st, ok := lstat(ws, name)
	if !ok || !isDir(st) {
		return false, !k.unchanged(path, st, ok)
	}
	if was, existed := k.before[path]; !existed || !was.dir() {
		return false, true
	}
	fd, err := openDir(ws, name)
	if err != nil {
		return false, true
	}
	defer unix.Close(fd)
	list, err := names(fd)
	if err != nil {
		return false, true
	}
	for _, n := range list {
		b, c := k.holds(fd, n, filepath.Join(path, n))
		blocked, changed = blocked || b, changed || c
	}
	return blocked, changed
}

// clearOthers deletes what a folder held before the command made it anew.
func (k *keeper) clearOthers(src, dst int, path string) error {
	old, err := names(dst)
	if err != nil {
		return err
	}
	for _, n := range old {
		if _, again := lstat(src, n); again {
			continue
		}
		p := filepath.Join(path, n)
		gone, err := k.clear(dst, n, p)
		if err != nil {
			return err
		}
		if gone {
			if err := k.done(&k.Deleted, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// clear deletes an entry that the command deleted. Protected files and files that changed since stay, and so
// do the directories that lead to them. If all of it is gone, the caller reports it as one deletion.
func (k *keeper) clear(ws int, name, path string) (gone bool, err error) {
	if guard.Name(name) || guard.Linked(k.root, path) {
		return false, k.skip(&k.Blocked, path)
	}
	st, ok := lstat(ws, name)
	if !ok {
		return true, nil
	}
	was, existed := k.before[path]
	if !isDir(st) {
		err := errConflict
		if k.unchanged(path, st, true) {
			err = k.take(ws, name, path, false)
		}
		if errors.Is(err, errConflict) || errors.Is(err, errMoved) || errors.Is(err, unix.ENOENT) {
			return false, k.skip(&k.Conflicts, path)
		}
		return err == nil, err
	}
	if !existed || !was.dir() {
		return false, k.skip(&k.Conflicts, path)
	}
	fd, err := openDir(ws, name)
	if err != nil {
		return false, k.skip(&k.Conflicts, path)
	}
	defer unix.Close(fd)
	list, err := names(fd)
	if err != nil {
		return false, err
	}
	all, mark := true, len(k.Deleted)
	for _, n := range list {
		p := filepath.Join(path, n)
		g, err := k.clear(fd, n, p)
		if err != nil {
			return false, err
		}
		if g {
			if err := k.done(&k.Deleted, p); err != nil {
				return false, err
			}
		}
		all = all && g
	}
	if !all {
		return false, nil
	}
	if err := unix.Unlinkat(ws, name, unix.AT_REMOVEDIR); err != nil { // not empty any more
		return false, k.skip(&k.Conflicts, path)
	}
	k.Deleted = k.Deleted[:mark]
	return true, nil
}

func ptr[T any](v T) *T { return &v }
