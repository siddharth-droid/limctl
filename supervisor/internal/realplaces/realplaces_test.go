package realplaces

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("TEST_ROLE") == "find" {
		p, err := find()
		fmt.Print(strings.Join(p.bases[:min(3, len(p.bases))], "|"), err)
		return
	}
	os.Exit(m.Run())
}

func TestRealFoldersAreRecognised(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "me")
	r := places{bases: []string{home, filepath.Join(home, "AppData", "Local")}, private: []string{filepath.Join(home, ".claude"), filepath.Join(home, "AppData", "Local", "limctl")}}
	for _, d := range []string{".claude", "AppData/Local/limctl", "AppData/Local/Temp", "work"} {
		_ = os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	for p, ok := range map[string]bool{
		home: false, tmp: false, filepath.Dir(tmp): false, filepath.Join(home, ".claude"): false, filepath.Join(home, ".claude", "deeper", "still"): false,
		filepath.Join(home, "work", "..", ".claude"): false, filepath.Join(home, "AppData", "Local"): false, filepath.Join(home, "AppData", "Local", "limctl"): false, "": false, "relative": false,
		filepath.Join(home, "AppData", "Local", "Temp", "x"): true, filepath.Join(home, "work"): true, filepath.Join(home, ".claude2"): true, filepath.Join(tmp, "other"): true,
	} {
		if err := r.check(map[string]string{"IT": p}); (err == nil) != ok {
			t.Errorf("%q: %v", p, err)
		}
	}
	if os.Symlink(filepath.Join(home, ".claude"), filepath.Join(tmp, "link")) == nil { // Windows may not allow it
		if r.check(map[string]string{"IT": filepath.Join(tmp, "link", "new")}) == nil {
			t.Error("a link to a real folder was accepted")
		}
	}
	if runtime.GOOS != "windows" {
		for p, ok := range map[string]bool{"/mnt/c/Users/me/.claude": false, "/mnt/c/Users/me/.codex/x": false, "/mnt/c/Users/me/AppData/Local/limctl": false, "/mnt/c/users/me": false,
			"/mnt/c/Users/me/AppData/Local": false, "/mnt/c/Users/me/AppData/Local/Temp/x": true, "/mnt/d/work": true} {
			if err := r.check(map[string]string{"IT": p}); (err == nil) != ok {
				t.Errorf("%q: %v", p, err)
			}
		}
	}
}

// The environment these tests were started with is the real one, or a test home. The answer must not depend on it.
func TestTheEnvironmentIsNotBelieved(t *testing.T) {
	real, err := find()
	if err != nil {
		t.Fatal(err)
	}
	fake := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(k, filepath.Join(fake, strings.ToLower(k)))
	}
	if again, err := find(); err != nil || strings.Join(again.bases, "|") != strings.Join(real.bases, "|") {
		t.Errorf("%v, before %v, %v", again, real, err)
	}
	// Windows works some of it out when a program starts. The first folders must be right without what the registry adds.
	self, _ := os.Executable()
	c := exec.Command(self)
	c.Env = append(os.Environ(), "TEST_ROLE=find")
	if out, _ := c.Output(); string(out) != strings.Join(real.bases[:3], "|")+"<nil>" {
		t.Errorf("a new program finds %s", out)
	}
	if err := Isolated(); err != nil {
		t.Errorf("everything moved: %v", err)
	}
	for k := range fromEnvironment() { // each one alone must be enough to refuse
		t.Run(k, func(t *testing.T) {
			at := map[string]string{"CLAUDE_CONFIG_DIR": ".claude", "CODEX_HOME": ".codex"}
			p := filepath.Join(real.bases[0], at[k])
			if k == "LOCALAPPDATA" {
				p = real.bases[1]
			} else if k == "APPDATA" {
				p = real.bases[2]
			}
			t.Setenv(k, p)
			if Isolated() == nil {
				t.Errorf("%s is the real folder and was accepted", k)
			}
		})
	}
}
