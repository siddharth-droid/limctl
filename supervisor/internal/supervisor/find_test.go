package supervisor

import (
	"os"
	"testing"
)

func TestFindProgramSkipsWindows(t *testing.T) {
	root := t.TempDir()
	drives := root + "/mnt/"
	for _, d := range []string{"linux", "mnt/c", "empty", "plain", "dir/codex"} {
		_ = os.MkdirAll(root+"/"+d, 0o755)
	}
	for f, mode := range map[string]os.FileMode{"linux/codex": 0o755, "mnt/c/codex": 0o755, "plain/codex": 0o644} {
		_ = os.WriteFile(root+"/"+f, nil, mode)
	}
	linux, windows := root+"/linux", root+"/mnt/c"
	for _, c := range []struct {
		path, bin string
		onWindows bool
	}{
		{linux, linux + "/codex", false},
		{windows, "", true},
		{linux + ":" + windows, linux + "/codex", false},
		{windows + ":" + linux, linux + "/codex", false}, // Windows first must not hide the one that works
		{root + "/empty:" + root + "/plain:" + root + "/dir:.:", "", false},
	} {
		if bin, on := findProgram(c.path, "codex", drives); bin != c.bin || on != c.onWindows {
			t.Errorf("%s: %q %v", c.path, bin, on)
		}
	}
}
