//go:build !unix

package guard

import "io/fs"

func links(fs.FileInfo) uint64 { return 2 } // not known, which counts as more than one
