//go:build unix

package claudelimits

import (
	"os"
	"os/signal"
	"syscall"
)

func tryLock(path string) (unlock func(), ok bool) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		_ = f.Close()
		return nil, false
	}
	return func() { _ = f.Close() }, true
}

// ignoreBrokenPipe keeps this process alive when the status line it feeds does not read its input.
func ignoreBrokenPipe() { signal.Ignore(syscall.SIGPIPE) }
