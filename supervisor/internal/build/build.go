// Package build says which version this is.
package build

import (
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strconv"
)

// Version is set by scripts/release.sh.
var Version = "0.4.1-dev"

// Follows reports whether version a may take the place of version b automatically: a strictly later release, or a
// build for development replacing another one. Two builds with the same release number and different contents do not
// replace each other automatically, so a local build stamped with a release number cannot overwrite a released helper.
func Follows(a, b string) bool {
	x, okA := parse(a)
	y, okB := parse(b)
	switch {
	case !okA:
		return !okB
	case !okB:
		return true
	}
	return slices.Compare(x, y) > 0
}

var release = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?:-(alpha|beta)\.(\d+))?(-personal)?$`)

// parse turns a release into numbers in the order of releases. A "-personal" build sorts just before the matching
// release, so installing that release replaces it. ok is false for anything else.
func parse(v string) (out []int, ok bool) {
	m := release.FindStringSubmatch(v)
	if m == nil {
		return nil, false
	}
	stage := map[string]int{"alpha": 0, "beta": 1, "": 2}[m[4]]
	personal := 1
	if m[6] != "" {
		personal = 0
	}
	for _, s := range []string{m[1], m[2], m[3], strconv.Itoa(stage), "0" + m[5], strconv.Itoa(personal)} {
		n, err := strconv.Atoi(s)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

func String() string { return fmt.Sprintf("agctl %s %s/%s", Version, runtime.GOOS, runtime.GOARCH) }
