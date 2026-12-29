package conversation

import (
	"fmt"
	"strings"
)

// WholeFile renders a file's full content as an addition or removal.
func WholeFile(content string, added bool) string {
	if content == "" {
		return ""
	}
	sign := "-"
	if added {
		sign = "+"
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	head := fmt.Sprintf("@@ -1,%d +0,0 @@", len(lines))
	if added {
		head = fmt.Sprintf("@@ -0,0 +1,%d @@", len(lines))
	}
	return head + "\n" + sign + strings.Join(lines, "\n"+sign) + "\n"
}

// Replacement renders a proposed text replacement, whose position in the file is not known yet.
func Replacement(old, new string) string {
	var b strings.Builder
	b.WriteString("@@ replace @@\n")
	for _, part := range []struct{ sign, text string }{{"-", old}, {"+", new}} {
		if part.text != "" {
			b.WriteString(part.sign + strings.Join(strings.Split(strings.TrimSuffix(part.text, "\n"), "\n"), "\n"+part.sign) + "\n")
		}
	}
	return b.String()
}
