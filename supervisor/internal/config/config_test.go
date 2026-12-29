package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestConfigRoundTripAndRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-supervisor", "config.json")
	if c, err := Load(path); err != nil || !reflect.DeepEqual(c, Config{}) {
		t.Fatalf("missing file: %+v %v", c, err)
	}
	off := false
	want := Config{CodexBin: "/x/codex", CodexHome: "/x/home", ExtraPath: []string{"/n/bin"}, Discover: &off, ApprovalMinutes: 60}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	if c, err := Load(path); err != nil || !reflect.DeepEqual(c, want) {
		t.Fatalf("%+v %v", c, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	_ = os.Chmod(path, 0o666)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "chmod") {
		t.Fatalf("writable by others: %v", err)
	}
	_ = os.Chmod(path, 0o600)
	for _, bad := range []string{`{"codex_bin":"codex"}`, `{"api_key":"x"}`, `{"approval_minutes":61}`, `{"approval_minutes":-1}`, `{`} {
		_ = os.WriteFile(path, []byte(bad), 0o600)
		if _, err := Load(path); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
