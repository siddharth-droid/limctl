//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExperimentsCannotFindDefaultLogins(t *testing.T) {
	root := t.TempDir()
	home := root + "/me"
	for _, d := range []string{"/.codex", "/.claude", "/other"} {
		if err := os.MkdirAll(home+d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(home+"/.codex", root+"/link")
	base := []string{"PATH=/bin", "HOME=" + home, "CODEX_HOME=" + home + "/.codex", "OPENAI_API_KEY=x", "ANTHROPIC_AUTH_TOKEN=x", "GH_TOKEN=x", "CLAUDE_CODE_OAUTH_TOKEN=x", "TMUX=/tmp/tmux-1000/default,1,0", "LANG=C"}
	env, err := options{profile: root + "/p", home: home}.environment(base)
	if err != nil {
		t.Fatal(err)
	}
	all := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"PATH=/bin", "LANG=C", "HOME=" + root + "/p/home", "CODEX_HOME=" + root + "/p/codex", "CLAUDE_CONFIG_DIR=" + root + "/p/claude", "TMUX_TMPDIR=" + root + "/p/tmux"} {
		if !strings.Contains(all, "\n"+want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(all, home) || strings.Contains(all, "=x\n") || strings.Contains(all, "\nTMUX=") {
		t.Errorf("leaks into the experiment:%s", all)
	}

	for name, o := range map[string]options{
		"no profile":                 {},
		"relative profile":           {profile: "p"},
		"profile around the home":    {profile: root},
		"profile is the home":        {profile: home},
		"profile in a default place": {profile: home + "/.codex/test"},
		"default codex":              {profile: root + "/p", codex: home + "/.codex"},
		"link to default codex":      {profile: root + "/p", codex: root + "/link"},
		"default claude":             {profile: root + "/p", claude: home + "/.claude", allow: []string{"codex"}},
		"missing directory":          {profile: root + "/p", codex: root + "/none"},
	} {
		o.home = home
		if _, err := o.environment(base); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, o := range []options{{codex: home + "/other"}, {codex: home + "/.codex", allow: []string{"codex"}}} {
		o.profile, o.home = root+"/p", home
		if env, err := o.environment(base); err != nil || !strings.Contains(strings.Join(env, "\n"), "CODEX_HOME="+o.codex) {
			t.Errorf("%+v: %v", o, err)
		}
	}
}

func TestChangesAreNoticedWithoutReadingLogins(t *testing.T) {
	home := t.TempDir()
	write := func(p, s string) {
		_ = os.MkdirAll(filepath.Dir(home+p), 0o700)
		if err := os.WriteFile(home+p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("/.claude/settings.json", "{}")
	write("/.codex/auth.json", "SECRET-LOGIN")
	places := []place{}
	for _, p := range defaults(home) {
		if strings.HasPrefix(p.path, home) { // leave the developer's Windows files out of this test
			places = append(places, p)
		}
	}
	before := fingerprint(places)
	if s := strings.Join(compare(before, fingerprint(places)), "\n"); s != "" {
		t.Errorf("nothing changed, but: %s", s)
	}
	write("/.codex/config.toml", "[tui]") // what went wrong once
	write("/.claude/settings.json", "{ }")
	got := strings.Join(compare(before, fingerprint(places)), "\n")
	if strings.Count(got, "\n") != 2 || !strings.Contains(got, "config.toml (absent") || !strings.Contains(got, ".claude/settings.json") || !strings.Contains(got, ".codex (entries") {
		t.Errorf("reported:\n%s", got)
	}
	for _, v := range before {
		if strings.Contains(v, "SECRET") {
			t.Error("a login was read")
		}
	}
}

// A provider renews a login by replacing it, so two copies of one sign each other out.
func TestCopiedLoginsAreRefused(t *testing.T) {
	for name, file := range map[string]string{"claude": ".credentials.json", "codex": "auth.json"} {
		root := t.TempDir()
		std := root + "/me/." + name
		login := func(dir, text string) {
			_ = os.MkdirAll(dir, 0o700)
			if err := os.WriteFile(dir+"/"+file, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		login(std, "synthetic login")
		login(root+"/copy", "synthetic login")
		login(root+"/own", "another synthetic login")
		for _, d := range []string{"/hard", "/soft", "/none"} {
			_ = os.MkdirAll(root+d, 0o700)
		}
		_ = os.Link(std+"/"+file, root+"/hard/"+file)
		_ = os.Symlink(std+"/"+file, root+"/soft/"+file)
		for dir, ok := range map[string]bool{"/copy": false, "/hard": false, "/soft": false, "/own": true, "/none": true, "/me/." + name: true} {
			o := options{profile: root + "/p", home: root + "/me", allow: []string{name}}
			if name == "claude" {
				o.claude = root + dir
			} else {
				o.codex = root + dir
			}
			if _, err := o.environment(nil); (err == nil) != ok {
				t.Errorf("%s %s: %v", name, dir, err)
			}
		}
	}
}
