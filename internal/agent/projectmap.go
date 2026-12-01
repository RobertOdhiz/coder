package agent

// A compact map of the project for questions about larger projects: each
// directory, what it is for (from its leading doc comment), and its files.
// It is built from the files themselves, so the model does not have to
// guess paths.

import (
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	mapMaxFiles = 400  // files considered
	mapMaxDirs  = 40   // directories listed
	mapMaxChars = 3000 // total size, to leave room in a small context
)

// projectMap describes the project's layout, or "" if there is nothing.
func (a *Agent) projectMap() string {
	files := a.WS.Files(mapMaxFiles)
	if len(files) == 0 {
		return ""
	}
	byDir := map[string][]string{}
	for _, f := range files {
		d := path.Dir(f)
		byDir[d] = append(byDir[d], path.Base(f))
	}
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	var b strings.Builder
	for i, d := range dirs {
		if i == mapMaxDirs {
			b.WriteString("… more directories not shown\n")
			break
		}
		names := byDir[d]
		sort.Strings(names)
		label := d + "/"
		if d == "." {
			label = "(root)"
		}
		line := label
		if desc := a.dirPurpose(d, names); desc != "" {
			line += " — " + desc
		}
		shown := names
		if len(shown) > 12 {
			shown = append(append([]string{}, shown[:12]...), "…")
		}
		line += "\n    " + strings.Join(shown, ", ") + "\n"
		if b.Len()+len(line) > mapMaxChars {
			b.WriteString("… (truncated)\n")
			break
		}
		b.WriteString(line)
	}
	return b.String()
}

// dirPurpose finds a one-line description of a directory: a Go package or
// command comment, a Python module docstring, or a leading comment.
func (a *Agent) dirPurpose(dir string, names []string) string {
	pick := func(n string) bool {
		for _, ext := range []string{".go", ".py", ".js", ".ts", ".rs", ".java", ".rb"} {
			if strings.HasSuffix(n, ext) && !strings.HasSuffix(n, "_test.go") && !strings.HasPrefix(n, "test_") {
				return true
			}
		}
		return false
	}
	// Prefer the conventional "doc" files of a directory.
	order := append([]string{}, names...)
	sort.SliceStable(order, func(i, j int) bool { return docRank(order[i]) < docRank(order[j]) })
	for _, n := range order {
		if !pick(n) {
			continue
		}
		data, _, err := a.WS.ReadFile(path.Join(dir, n))
		if err != nil {
			continue
		}
		if d := leadingDoc(string(data)); d != "" {
			return d
		}
	}
	return ""
}

func docRank(n string) int {
	switch strings.TrimSuffix(n, path.Ext(n)) {
	case "doc", "main", "__init__", "index", "lib", "mod":
		return 0
	}
	return 1
}

// leadingDoc returns the first sentence of a file's leading comment or
// docstring, skipping build tags and shebangs.
func leadingDoc(src string) string {
	var text []string
	inDoc := false
	for _, l := range strings.Split(src, "\n") {
		t := strings.TrimSpace(l)
		switch {
		case inDoc:
			if i := strings.Index(t, `"""`); i >= 0 {
				text = append(text, t[:i])
				return sentence(strings.Join(text, " "))
			}
			text = append(text, t)
		case strings.HasPrefix(t, "//go:build"), strings.HasPrefix(t, "#!"), strings.HasPrefix(t, "# -*-"):
		case strings.HasPrefix(t, "//"), strings.HasPrefix(t, "#"):
			text = append(text, strings.TrimSpace(strings.TrimLeft(t, "/#")))
		case strings.HasPrefix(t, `"""`) && len(text) == 0:
			rest := strings.TrimPrefix(t, `"""`)
			if i := strings.Index(rest, `"""`); i >= 0 {
				return sentence(rest[:i])
			}
			inDoc, text = true, append(text, rest)
		case t == "" && len(text) == 0:
		default:
			return sentence(strings.Join(text, " "))
		}
	}
	return sentence(strings.Join(text, " "))
}

// sentence keeps the first sentence, at most 140 characters.
func sentence(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.Index(s, ". "); i >= 0 {
		s = s[:i+1]
	}
	return oneLine(s, 140)
}

// reIntentOnly matches a "finish" message that only announces a next step
// ("I'll read main.go to…") instead of answering.
var reIntentOnly = regexp.MustCompile(`(?i)^\s*(i'll|i will|let me|i need to|i'm going to|next,? i)\b`)
