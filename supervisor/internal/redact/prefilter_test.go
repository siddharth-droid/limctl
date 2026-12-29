package redact

import (
	"math/rand"
	"strings"
	"testing"
)

// The literal prefilter is an optimisation only: a rule may be skipped only if its regexp cannot match.
func TestPrefilterNeverSkipsAMatch(t *testing.T) {
	frags := []string{
		"sk-abcdefghij123", "ghp_" + strings.Repeat("a", 24), "AKIA0123456789ABCDEF", "AIza" + strings.Repeat("b", 24),
		"eyJhbGciOiJI.eyJzdWIiOiJ.c2lnbmF0dXJl", "redis://u:pw@h", "BEARER abcdefghijklmnop1234", "bearer ", "My_ToKeN = abcdef99",
		"DB_PA\u017f\u017fWORD=longvalue", "API_\u212aEY=longvalue", "a.b@example.invalid", "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----",
		"plain", " ", "\n", "=", "@", "://", "\u0130",
	}
	rng := rand.New(rand.NewSource(1))
	matched := map[string]int{}
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		for n := rng.Intn(6); n >= 0; n-- {
			b.WriteString(frags[rng.Intn(len(frags))])
		}
		s := b.String()
		for _, r := range rules {
			if r.re.MatchString(s) {
				matched[r.name]++
				if !r.canMatch(s, foldCase(s)) {
					t.Fatalf("%s skipped a match in %q", r.name, s)
				}
			}
		}
	}
	for _, r := range rules {
		if matched[r.name] == 0 {
			t.Errorf("%s was never exercised", r.name)
		}
	}
}
