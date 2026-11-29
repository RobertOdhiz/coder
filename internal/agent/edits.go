package agent

// Edit interpretation: repairing the line-range mistakes small models make.

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var reLines = regexp.MustCompile(`^\s*(insert\s+)?(\d{1,6})\s*(?:[-–:,]|to|\.\.)?\s*(\d{1,6})?\s*$`)

// appendLine is past the end of any file; the workspace treats it as append.
const appendLine = 1 << 30

// parseLines reads "N", "N-M" or "insert N" into a 1-based range; insert
// is expressed as end = start-1.
func parseLines(s string) (int, int, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "append", "end", "eof", "insert end":
		return appendLine, appendLine - 1, nil
	}
	m := reLines.FindStringSubmatch(strings.ToLower(s))
	if m == nil {
		return 0, 0, fmt.Errorf(`lines must look like "4", "4-7" or "insert 4", got %q`, s)
	}
	start, _ := strconv.Atoi(m[2])
	if m[1] != "" {
		return start, start - 1, nil
	}
	end := start
	if m[3] != "" {
		end, _ = strconv.Atoi(m[3])
	}
	if end < start {
		return 0, 0, fmt.Errorf("lines %q: end is before start", s)
	}
	return start, end, nil
}

// redefinition detects an edit whose text starts with a definition header
// that already exists exactly once in the file, outside the target range:
// the model is rewriting that definition but aimed at the wrong lines,
// which would leave two copies. It returns the existing block's range.
func redefinition(content []byte, start, end int, replace string) (int, int, bool) {
	repl := strings.Split(strings.Trim(replace, "\n"), "\n")
	header := strings.TrimSpace(repl[0])
	if !reDefinition.MatchString(header) || len(header) < 6 {
		return 0, 0, false
	}
	lines := splitLines(content)
	at := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == header {
			if at >= 0 {
				return 0, 0, false // ambiguous
			}
			at = i
		}
	}
	if at < 0 || (at+1 >= start && at+1 <= end) {
		return 0, 0, false
	}
	last := blockEnd(lines, at)
	if last < 0 {
		return 0, 0, false
	}
	return at + 1, last + 1, true
}

// blockEnd finds the last line (0-based) of the definition starting at i:
// by indentation for "header:" blocks, by brace matching otherwise.
func blockEnd(lines []string, i int) int {
	h := strings.TrimRight(lines[i], " \t")
	if strings.HasSuffix(h, ":") {
		ind := len(leadingWS(lines[i]))
		last := i
		for j := i + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == "" {
				continue
			}
			if len(leadingWS(lines[j])) <= ind {
				break
			}
			last = j
		}
		return last
	}
	depth, opened := 0, false
	for j := i; j < len(lines); j++ {
		depth += strings.Count(lines[j], "{") - strings.Count(lines[j], "}")
		if strings.Contains(lines[j], "{") {
			opened = true
		}
		if opened && depth <= 0 {
			return j
		}
	}
	return -1
}

func leadingWS(s string) string { return s[:len(s)-len(strings.TrimLeft(s, " \t"))] }

var reWord = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*|\d+`)

// similarity is the Jaccard overlap of the identifiers in two lines.
func similarity(a, b string) float64 {
	wa, wb := map[string]bool{}, map[string]bool{}
	for _, w := range reWord.FindAllString(a, -1) {
		wa[w] = true
	}
	for _, w := range reWord.FindAllString(b, -1) {
		wb[w] = true
	}
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(wa)+len(wb)-inter)
}

// offByOne detects a one-line replacement aimed at the wrong line: the
// text barely resembles line n but closely matches a line next to it.
// It returns the line the model most likely meant.
func offByOne(content []byte, n int, replace string) (int, bool) {
	if strings.Contains(strings.TrimRight(replace, "\n"), "\n") {
		return 0, false
	}
	lines := splitLines(content)
	if n < 1 || n > len(lines) {
		return 0, false
	}
	here := similarity(lines[n-1], replace)
	best, bestSim := 0, 0.0
	for _, m := range []int{n - 1, n + 1, n - 2, n + 2} {
		if m < 1 || m > len(lines) {
			continue
		}
		if sim := similarity(lines[m-1], replace); sim > bestSim {
			best, bestSim = m, sim
		}
	}
	if bestSim >= 0.75 && bestSim-here >= 0.4 {
		return best, true
	}
	// Replacing a comment or docstring with code is almost never meant:
	// with a code line nearby that resembles the new text, that is the
	// target.
	if isComment(lines[n-1]) && !isComment(replace) && bestSim >= 0.4 && bestSim > here && !isComment(lines[best-1]) {
		return best, true
	}
	// Same for a definition header replaced by ordinary code: that would
	// delete the function's signature.
	if reDefinition.MatchString(lines[n-1]) && !reDefinition.MatchString(replace) && bestSim >= 0.4 && bestSim > here && !reDefinition.MatchString(lines[best-1]) {
		return best, true
	}
	return 0, false
}

var reComment = regexp.MustCompile(`^\s*(#|//|/\*|\*|"""|\'\'\'|<!--|--)`)

func isComment(line string) bool { return reComment.MatchString(line) }

var reDefinition = regexp.MustCompile(`^\s*(export\s+)?(default\s+)?(async\s+)?(def|func|function|class|const|let|var|type|interface|fn|pub|impl|struct|enum)\b`)

// insertIntent reports whether replacing single line n with replace was
// most likely meant as an insert: replace is a multi-line block that
// starts a new definition, while line n is ordinary code that does not
// appear in replace (so replacing would silently delete it).
func insertIntent(content []byte, n int, replace string) (string, bool) {
	lines := splitLines(content)
	if n < 1 || n > len(lines) {
		return "", false
	}
	orig := strings.TrimSpace(lines[n-1])
	repl := strings.Split(strings.Trim(replace, "\n"), "\n")
	if orig == "" || len(repl) < 3 || !reDefinition.MatchString(repl[0]) || reDefinition.MatchString(lines[n-1]) {
		return "", false
	}
	for _, l := range repl {
		if strings.TrimSpace(l) == orig {
			return "", false
		}
	}
	return orig, true
}

var rePlaceholder = regexp.MustCompile(`(?im)^\s*(#|//|/\*|<!--)?\s*(\.\.\.|…).*\b(rest|existing|remaining|unchanged|previous|other|same)\b.*$`)

// placeholder returns a "... rest of the code ..." style line, which small
// models write instead of the full file.
func placeholder(content string) string {
	return strings.TrimSpace(rePlaceholder.FindString(content))
}

var (
	reMainGuard   = regexp.MustCompile(`^if\s+__name__\s*==`)
	rePyImport    = regexp.MustCompile(`^(import\s+\S|from\s+\S+\s+import\s)`)
	rePyClass     = regexp.MustCompile(`^class\s+(\w+)`)
	rePyStructure = regexp.MustCompile(`(?m)^\s*((async\s+)?def\s|class\s|import\s|from\s+\S+\s+import\s)`)
)

// placePython handles code appended to a Python file at the end or below
// its `if __name__ == "__main__":` block, where small models put new tests
// (outside the class, so they never run). It merges the code where it
// belongs: new imports next to the existing ones, a repeated class header
// dropped, and methods moved into that class above the __main__ block.
// It returns the new file content and a note for the model.
func placePython(content []byte, start int, replace string) ([]byte, string, bool) {
	lines := splitLines(content)
	mainIdx := -1
	for i, l := range lines {
		if reMainGuard.MatchString(l) {
			mainIdx = i
		}
	}
	if start <= len(lines) && (mainIdx < 0 || start-1 <= mainIdx) {
		return nil, "", false // not an append below the end of the code
	}
	if !rePyStructure.MatchString(replace) {
		return nil, "", false // e.g. a real edit to the __main__ block itself
	}
	have := map[string]bool{}
	for _, l := range lines {
		have[strings.TrimSpace(l)] = true
	}
	var imports, body []string
	target := ""
	for _, l := range strings.Split(strings.Trim(replace, "\n"), "\n") {
		t := strings.TrimSpace(l)
		switch {
		case rePyImport.MatchString(t) && leadingWS(l) == "":
			if !have[t] {
				imports = append(imports, t)
			}
		case rePyClass.MatchString(l) && have[t]:
			target = rePyClass.FindStringSubmatch(l)[1] // existing class: merge into it
		case reMainGuard.MatchString(l) || (t == "unittest.main()" && have[t]):
			// a second __main__ block adds nothing
		default:
			body = append(body, l)
		}
	}
	for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
		body = body[1:]
	}
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		body = body[:len(body)-1]
	}
	if len(body) == 0 && len(imports) == 0 {
		return nil, "", false
	}

	// Indented code (methods) goes into a class: the one named in the
	// replacement, else the last class in the file.
	classAt := -1
	for i, l := range lines {
		if m := rePyClass.FindStringSubmatch(l); m != nil && (target == "" || m[1] == target) && (mainIdx < 0 || i < mainIdx) {
			classAt = i
		}
	}
	indented := len(body) > 0 && minIndent(body) > 0
	insertAt := len(lines) // index to insert body before
	if mainIdx >= 0 {
		insertAt = mainIdx
	}
	note := ""
	if indented && classAt >= 0 {
		end := classAt
		for j := classAt + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == "" {
				continue
			}
			if leadingWS(lines[j]) == "" {
				break
			}
			end = j
		}
		insertAt = end + 1
		body = reindentTo(body, 4)
		body = append([]string{""}, body...)
		note = "the new methods were placed inside class " + rePyClass.FindStringSubmatch(lines[classAt])[1]
	}
	keepFrom := insertAt // where the original lines resume
	if len(body) > 0 && !(indented && classAt >= 0) {
		// Top-level code: two blank lines on each side (PEP 8), replacing
		// whatever blank lines were there.
		for insertAt > 0 && strings.TrimSpace(lines[insertAt-1]) == "" {
			insertAt--
		}
		body = append(append([]string{"", ""}, reindentTo(body, 0)...), "", "")
		if keepFrom == len(lines) {
			body = body[:len(body)-2]
		}
		note = "the new code was placed above the __main__ block"
	}

	out := append([]string{}, lines[:insertAt]...)
	out = append(out, body...)
	out = append(out, lines[keepFrom:]...)
	if len(imports) > 0 {
		last := -1
		for i, l := range out {
			if rePyImport.MatchString(l) {
				last = i
			}
		}
		merged := append([]string{}, out[:last+1]...)
		merged = append(merged, imports...)
		out = append(merged, out[last+1:]...)
		if note != "" {
			note += "; "
		}
		note += "new imports were added next to the existing ones"
	}
	return []byte(strings.Join(out, "\n") + "\n"), note, true
}

func minIndent(lines []string) int {
	m := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if n := len(leadingWS(strings.ReplaceAll(l, "\t", "    "))); m < 0 || n < m {
			m = n
		}
	}
	return max(m, 0)
}

// reindentTo shifts lines so the least-indented one starts at n spaces.
func reindentTo(lines []string, n int) []string {
	cur := minIndent(lines)
	out := make([]string, len(lines))
	for i, l := range lines {
		l = strings.ReplaceAll(l, "\t", "    ")
		if strings.TrimSpace(l) == "" {
			out[i] = ""
			continue
		}
		out[i] = strings.Repeat(" ", n) + l[min(cur, len(leadingWS(l))):]
	}
	return out
}

var rePyDefStart = regexp.MustCompile(`^(async\s+)?def\s|^class\s`)

// placePythonDef handles a new function or class written into the body of
// an existing Python function (small models aim at a line inside the
// previous method when adding a test). The definition is placed after
// that function, at its indentation, and the lines aimed at are kept.
func placePythonDef(content []byte, start, end int, replace string) ([]byte, string, bool) {
	lines := splitLines(content)
	if start < 1 || start > len(lines) {
		return nil, "", false
	}
	repl := strings.Split(strings.Trim(replace, "\n"), "\n")
	if !rePyDefStart.MatchString(strings.TrimSpace(repl[0])) {
		return nil, "", false
	}
	idx := start - 1
	for idx < len(lines) && strings.TrimSpace(lines[idx]) == "" {
		idx++
	}
	if idx >= len(lines) {
		return nil, "", false
	}
	ind := len(leadingWS(lines[idx]))
	enc := -1
	for j := idx - 1; j >= 0; j-- {
		l := lines[j]
		if strings.TrimSpace(l) == "" || len(leadingWS(l)) >= ind {
			continue
		}
		if rePyDefStart.MatchString(strings.TrimSpace(l)) && strings.HasPrefix(strings.TrimSpace(l), "def") || strings.HasPrefix(strings.TrimSpace(l), "async def") {
			enc = j
		}
		break
	}
	if enc < 0 {
		return nil, "", false // aimed at module or class level: fine as is
	}
	last := blockEnd(lines, enc)
	if last < 0 {
		return nil, "", false
	}
	def := reindentTo(repl, len(leadingWS(lines[enc])))
	out := append([]string{}, lines[:last+1]...)
	out = append(out, "")
	out = append(out, def...)
	out = append(out, lines[last+1:]...)
	name := strings.TrimSuffix(strings.Fields(strings.TrimSpace(lines[enc]))[1], ":")
	if i := strings.IndexByte(name, '('); i >= 0 {
		name = name[:i]
	}
	return []byte(strings.Join(out, "\n") + "\n"),
		fmt.Sprintf("a new definition cannot go inside %s, so it was placed after it (line %d) and the lines you aimed at were kept", name, last+3), true
}
