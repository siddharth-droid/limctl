//go:build unix

package guard

import (
	"io/fs"
	"syscall"
)

// links counts the names of a file.
func links(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 2 // not known, which counts as more than one
}
