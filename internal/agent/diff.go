package agent

import (
	"fmt"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
)

// MaxDiffLines caps stored/displayed diffs.
const MaxDiffLines = 400

// Diff returns a unified diff of before→after plus added/removed counts.
func Diff(path string, before, after []byte) (string, int, int) {
	a := difflib.SplitLines(string(before))
	b := difflib.SplitLines(string(after))
	if len(before) == 0 {
		a = nil
	}
	if len(after) == 0 {
		b = nil
	}
	text, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A: a, B: b, FromFile: "a/" + path, ToFile: "b/" + path, Context: 3,
	})
	added, removed := 0, 0
	lines := strings.Split(text, "\n")
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
		case strings.HasPrefix(l, "+"):
			added++
		case strings.HasPrefix(l, "-"):
			removed++
		}
	}
	if len(lines) > MaxDiffLines {
		text = strings.Join(lines[:MaxDiffLines], "\n") + fmt.Sprintf("\n… (%d more lines)\n", len(lines)-MaxDiffLines)
	}
	return text, added, removed
}
