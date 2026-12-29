package build

import "testing"

func TestFollows(t *testing.T) {
	order := []string{"0.4.1-dev", "0.4.0", "0.4.1-alpha.1", "0.4.1-alpha.2-personal", "0.4.1-alpha.2", "0.4.1-alpha.3", "0.4.1-alpha.10", "0.4.1-beta.1", "0.4.1", "0.4.2-alpha.1", "0.10.0"}
	for i, a := range order {
		for j, b := range order {
			want := i > j || (i == 0 && j == 0)
			if Follows(a, b) != want {
				t.Errorf("Follows(%s, %s) = %v, want %v", a, b, !want, want)
			}
		}
	}
	if Follows("0.4.1-codex-check", "0.4.1-alpha.1") || !Follows("0.4.1-alpha.1", "something") {
		t.Error("a name that is no release counts as one")
	}
	if Follows("0.4.1-alpha.1", "0.4.1-alpha.1") || Follows("0.4.1-alpha.2-personal", "0.4.1-alpha.2-personal") {
		t.Error("a build with the same release number must not replace a released helper automatically")
	}
	for _, newer := range []string{"0.4.1-alpha.2", "0.4.1-alpha.3", "0.4.1-alpha.10", "0.4.1"} {
		if !Follows(newer, "0.4.1-alpha.2-personal") {
			t.Errorf("%s must replace 0.4.1-alpha.2-personal", newer)
		}
	}
	if Follows("0.4.1-alpha.2-personal", "0.4.1-alpha.2") {
		t.Error("0.4.1-alpha.2-personal must not replace 0.4.1-alpha.2")
	}
}
