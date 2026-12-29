package api

import (
	"io/fs"
	"os/exec"
	"regexp"
	"testing"
)

func TestDashboardModules(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if out, err := exec.Command(node, "--test", "webtest/markdown.test.mjs", "webtest/dom.test.mjs", "webtest/confirm.test.mjs", "webtest/notify.test.mjs", "webtest/format.test.mjs", "webtest/limits.test.mjs", "webtest/colours.test.mjs", "webtest/room.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// The dashboard must have no way to turn agent text into markup or code.
func TestDashboardHasNoUnsafeSinks(t *testing.T) {
	unsafe := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|document\.write|\beval\(|new Function|DOMParser|createContextualFragment|srcdoc|setHTML`)
	remote := regexp.MustCompile(`(src|href)="(https?:)?//|@import|url\(`)
	err := fs.WalkDir(webFiles, "web", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := webFiles.ReadFile(path)
		if m := unsafe.Find(b); m != nil {
			t.Errorf("%s uses %s", path, m)
		}
		if m := remote.Find(b); m != nil && path != "web/icon.svg" {
			t.Errorf("%s loads something remote: %s", path, m)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
