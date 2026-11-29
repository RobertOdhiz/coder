package verify

import (
	"go/format"
	"go/parser"
	"go/token"
	"regexp"
	"strings"
)

var (
	reImportLine  = regexp.MustCompile(`^\s*import\s+((?:[A-Za-z_.][A-Za-z0-9_]*\s+)?"[^"]+")\s*$`)
	reImportOpen  = regexp.MustCompile(`^\s*import\s*\(\s*$`)
	rePackageLine = regexp.MustCompile(`^\s*package\s+[A-Za-z_][A-Za-z0-9_]*\s*$`)
)

// FixGo repairs the Go mistakes small models make most and that have a
// single correct answer: import declarations placed after other code (or
// before the package clause) are merged into one block after the package
// clause, and the file is gofmt-formatted. It returns the content
// unchanged if the file still does not parse, so it never makes things
// worse.
func FixGo(src []byte) ([]byte, bool) {
	fixed := src
	if !parses(src) {
		moved, ok := hoistImports(string(src))
		if !ok || !parses([]byte(moved)) {
			return src, false
		}
		fixed = []byte(moved)
	}
	out, err := format.Source(fixed)
	if err != nil {
		return src, false
	}
	return out, string(out) != string(src)
}

func parses(src []byte) bool {
	_, err := parser.ParseFile(token.NewFileSet(), "x.go", src, parser.ImportsOnly|parser.AllErrors)
	if err != nil {
		return false
	}
	_, err = parser.ParseFile(token.NewFileSet(), "x.go", src, parser.AllErrors)
	return err == nil
}

// hoistImports moves every import spec to a single block after the
// package clause, dropping duplicates.
func hoistImports(src string) (string, bool) {
	lines := strings.Split(src, "\n")
	var specs []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			specs = append(specs, s)
		}
	}
	var keep []string
	pkg := -1
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		switch {
		case reImportLine.MatchString(l):
			add(reImportLine.FindStringSubmatch(l)[1])
		case reImportOpen.MatchString(l):
			j := i + 1
			for ; j < len(lines) && strings.TrimSpace(lines[j]) != ")"; j++ {
				add(lines[j])
			}
			if j == len(lines) {
				return "", false // unterminated block
			}
			i = j
		default:
			if pkg < 0 && rePackageLine.MatchString(l) {
				pkg = len(keep)
			}
			keep = append(keep, l)
		}
	}
	if pkg < 0 || len(specs) == 0 {
		return "", false
	}
	block := []string{"", "import " + specs[0]}
	if len(specs) > 1 {
		block = []string{"", "import ("}
		for _, s := range specs {
			block = append(block, "\t"+s)
		}
		block = append(block, ")")
	}
	out := append(append(append([]string{}, keep[:pkg+1]...), block...), keep[pkg+1:]...)
	return strings.Join(out, "\n"), true
}

// Gofmted reports whether src is valid Go already in gofmt style.
func Gofmted(src []byte) bool {
	out, err := format.Source(src)
	return err == nil && string(out) == string(src)
}

// Parses reports whether src is syntactically valid Go.
func Parses(src []byte) bool { return parses(src) }
