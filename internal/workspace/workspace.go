// Package workspace performs all file-system operations for the agent,
// confined to a single project root. Every mutating operation is atomic
// and returns a Change describing the before/after state so it can be
// journaled and undone.
package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// MaxFileSize is the largest file the agent may read or write.
const MaxFileSize = 1 << 20 // 1 MiB

// Op is a kind of file change.
type Op string

const (
	OpCreate Op = "create"
	OpModify Op = "modify"
	OpDelete Op = "delete"
)

// Change records one mutation. Before is nil for creates; After is nil
// for deletes.
type Change struct {
	Path   string // relative, slash-separated
	Op     Op
	Before []byte
	After  []byte
}

// Workspace is a sandbox rooted at an absolute, symlink-resolved path.
type Workspace struct {
	Root   string
	ignore *ignorer
}

// ErrOutside is returned for any path that escapes the root.
var ErrOutside = errors.New("path is outside the project folder")

// ErrProtected is returned for writes into coder's own or VCS metadata.
var ErrProtected = errors.New("path is protected (.git or .coder)")

// Open creates a workspace for root.
func Open(root string) (*Workspace, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", abs)
	}
	return &Workspace{Root: abs, ignore: loadIgnore(abs)}, nil
}

// Resolve maps a user/agent-supplied path to an absolute path inside the
// root. It rejects traversal (..), absolute paths elsewhere, and symlinks
// whose target lies outside the root.
func (w *Workspace) Resolve(p string) (abs, rel string, err error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "." || p == "/" {
		return w.Root, ".", nil
	}
	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Join(w.Root, filepath.FromSlash(p))
	}
	if !within(w.Root, candidate) {
		return "", "", ErrOutside
	}
	// Resolve symlinks on the deepest existing ancestor so a link inside
	// the project cannot point writes outside of it.
	existing := candidate
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", "", err
	}
	if !within(w.Root, real) {
		return "", "", ErrOutside
	}
	rel, _ = filepath.Rel(w.Root, candidate)
	return candidate, filepath.ToSlash(rel), nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func protected(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	return first == ".git" || first == ".coder"
}

// ReadFile returns a file's contents, refusing binaries and huge files.
func (w *Workspace) ReadFile(p string) ([]byte, string, error) {
	abs, rel, err := w.Resolve(p)
	if err != nil {
		return nil, "", err
	}
	st, err := os.Stat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, rel, fmt.Errorf("%s does not exist", rel)
	}
	if err != nil {
		return nil, rel, err
	}
	if st.IsDir() {
		return nil, rel, fmt.Errorf("%s is a directory", rel)
	}
	if st.Size() > MaxFileSize {
		return nil, rel, fmt.Errorf("%s is too large (%d bytes)", rel, st.Size())
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil, rel, err
	}
	if isBinary(b) {
		return nil, rel, fmt.Errorf("%s is a binary file", rel)
	}
	return b, rel, nil
}

// WriteFile creates or overwrites a file atomically.
func (w *Workspace) WriteFile(p string, content []byte) (Change, error) {
	abs, rel, err := w.Resolve(p)
	if err != nil {
		return Change{}, err
	}
	if rel == "." || protected(rel) {
		return Change{}, ErrProtected
	}
	if len(content) > MaxFileSize {
		return Change{}, fmt.Errorf("content too large (%d bytes)", len(content))
	}
	ch := Change{Path: rel, Op: OpCreate, After: content}
	mode := fs.FileMode(0o644)
	if st, err := os.Stat(abs); err == nil {
		if st.IsDir() {
			return Change{}, fmt.Errorf("%s is a directory", rel)
		}
		before, err := os.ReadFile(abs)
		if err != nil {
			return Change{}, err
		}
		if bytes.Equal(before, content) {
			return Change{}, fmt.Errorf("%s already has this content; no change made", rel)
		}
		ch.Op, ch.Before, mode = OpModify, before, st.Mode().Perm()
	}
	if err := atomicWrite(abs, content, mode); err != nil {
		return Change{}, err
	}
	return ch, nil
}

// EditFile replaces exactly one occurrence of search with replace. Making
// the model send only the changed region keeps output tokens small.
func (w *Workspace) EditFile(p, search, replace string) (Change, error) {
	after, rel, err := w.ComputeEdit(p, search, replace)
	if err != nil {
		return Change{}, err
	}
	return w.WriteFile(rel, after)
}

// ComputeEdit returns the content EditFile would write, without writing,
// so callers can preview a diff and ask for approval first.
func (w *Workspace) ComputeEdit(p, search, replace string) ([]byte, string, error) {
	if search == "" {
		return nil, "", errors.New("search text is empty; use write_file to create files")
	}
	before, rel, err := w.ReadFile(p)
	if err != nil {
		return nil, rel, err
	}
	src := string(before)
	if stripped, ok := stripNumbers(search); ok && !strings.Contains(src, search) {
		search = stripped
		if r, ok := stripNumbers(replace); ok {
			replace = r
		}
	}
	n := strings.Count(src, search)
	if n == 0 {
		// Small models often get whitespace slightly wrong; retry with
		// trailing-whitespace-insensitive matching before giving up.
		if idx, length, ok := fuzzyFind(src, search); ok {
			return []byte(src[:idx] + replace + src[idx+length:]), rel, nil
		}
		// Then ignore indentation too, shifting replace by the same amount
		// the search text was off.
		if idx, length, shift, ok := indentFind(src, search); ok {
			return []byte(src[:idx] + reindent(replace, shift) + src[idx+length:]), rel, nil
		}
		msg := fmt.Sprintf("search text not found in %s", rel)
		if from, to, ok := closest(src, search); ok {
			msg += fmt.Sprintf(`. The closest lines are %d-%d:
%sIf those are the lines you mean, send {"tool":"edit_file","path":%q,"lines":"%d-%d","replace":"<new text>"} instead`,
				from, to, NumberedLines(before, from, to), rel, from, to)
		}
		return nil, rel, errors.New(msg)
	}
	if n > 1 {
		return nil, rel, fmt.Errorf("search text occurs %d times in %s; include more surrounding lines so it is unique", n, rel)
	}
	return []byte(strings.Replace(src, search, replace, 1)), rel, nil
}

// ComputeLineEdit replaces lines start..end (1-based, inclusive) with
// replace. end == start-1 inserts before start without removing lines.
func (w *Workspace) ComputeLineEdit(p string, start, end int, replace string) ([]byte, string, error) {
	before, rel, err := w.ReadFile(p)
	if err != nil {
		return nil, rel, err
	}
	lines := strings.SplitAfter(string(before), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	n := len(lines)
	// end 0 with start > 1 means the model omitted end_line; with start 1
	// it is the documented "insert before line 1" form (end = start-1).
	if end == 0 && start > 1 {
		end = start
	}
	// Past the end means "append": small models often ask for lines
	// 8-15 of a 7-line file when adding a new function.
	if start > n+1 {
		start, end = n+1, n
	}
	if end > n {
		end = n
	}
	if start < 1 || end < start-1 {
		return nil, rel, fmt.Errorf("line range %d-%d is outside %s (1-%d)", start, end, rel, n)
	}
	// Small models often drop indentation from a replacement line. If the
	// replaced code was indented and the new text has no indentation at
	// all, give it the original line's indentation.
	if end >= start {
		if ind := leading(lines[start-1]); ind != "" && !hasIndented(replace) {
			replace = reindent(replace, "+"+ind)
		}
	}
	replace = matchIndentStyle(lines, replace)
	end = wholeFile(lines, start, end, replace)
	replace = trimOverlap(lines, start, end, replace)
	if replace != "" && !strings.HasSuffix(replace, "\n") {
		replace += "\n"
	}
	var sb strings.Builder
	for _, l := range lines[:start-1] {
		sb.WriteString(l)
	}
	if start-1 > 0 && !strings.HasSuffix(lines[start-2], "\n") {
		sb.WriteByte('\n')
	}
	sb.WriteString(replace)
	for _, l := range lines[end:] {
		sb.WriteString(l)
	}
	return []byte(sb.String()), rel, nil
}

// Numbered renders content with line numbers for the model.
func Numbered(content []byte) string {
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	var sb strings.Builder
	for i, l := range lines {
		fmt.Fprintf(&sb, "%4d| %s\n", i+1, l)
	}
	return sb.String()
}

var numberPrefix = regexp.MustCompile(`(?m)^\s*\d+\| ?`)

// stripNumbers removes "  12| " prefixes a model copied from a numbered view.
func stripNumbers(s string) (string, bool) {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for _, l := range lines {
		if !numberPrefix.MatchString(l) {
			return s, false
		}
	}
	return numberPrefix.ReplaceAllString(s, ""), true
}

// NumberedRange parses text whose every line has a "N| " prefix and
// returns the covered line range and the text without prefixes.
func NumberedRange(s string) (start, end int, text string, ok bool) {
	stripped, ok := stripNumbers(s)
	if !ok || strings.TrimSpace(s) == "" {
		return 0, 0, "", false
	}
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(l), "%d|", &n); err != nil {
			return 0, 0, "", false
		}
		if start == 0 || n < start {
			start = n
		}
		if n > end {
			end = n
		}
	}
	return start, end, stripped, start > 0
}

// Current returns a file's content, or nil if it does not exist.
func (w *Workspace) Current(p string) []byte {
	abs, _, err := w.Resolve(p)
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil
	}
	return b
}

// fuzzyFind matches search against src line by line, ignoring trailing
// whitespace. It returns the byte span in src of the unique match.
func fuzzyFind(src, search string) (int, int, bool) {
	norm := func(s string) []string {
		lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " \t\r")
		}
		return lines
	}
	want := norm(search)
	srcLines := strings.SplitAfter(src, "\n")
	found, start := -1, 0
	offsets := make([]int, len(srcLines)+1)
	for i, l := range srcLines {
		offsets[i+1] = offsets[i] + len(l)
	}
	for i := 0; i+len(want) <= len(srcLines); i++ {
		ok := true
		for j, wl := range want {
			if strings.TrimRight(srcLines[i+j], " \t\r\n") != wl {
				ok = false
				break
			}
		}
		if ok {
			if found >= 0 {
				return 0, 0, false // ambiguous
			}
			found, start = i, offsets[i]
		}
	}
	if found < 0 {
		return 0, 0, false
	}
	end := offsets[found+len(want)]
	// Preserve the original trailing newline if search didn't include one.
	if !strings.HasSuffix(search, "\n") && end > start && src[end-1] == '\n' {
		end--
	}
	return start, end - start, true
}

// indentFind matches search line by line ignoring leading and trailing
// whitespace. shift is the indentation the matched code has beyond the
// search text ("+ws"), or lacks ("-ws"), for reindent to apply to replace.
func indentFind(src, search string) (idx, length int, shift string, ok bool) {
	if strings.TrimSpace(search) == "" {
		return 0, 0, "", false
	}
	want := strings.Split(strings.TrimRight(search, "\n"), "\n")
	srcLines := strings.SplitAfter(src, "\n")
	offsets := make([]int, len(srcLines)+1)
	for i, l := range srcLines {
		offsets[i+1] = offsets[i] + len(l)
	}
	found := -1
	for i := 0; i+len(want) <= len(srcLines); i++ {
		match := true
		for j, wl := range want {
			if strings.TrimSpace(srcLines[i+j]) != strings.TrimSpace(wl) {
				match = false
				break
			}
		}
		if match {
			if found >= 0 {
				return 0, 0, "", false // ambiguous
			}
			found = i
		}
	}
	if found < 0 {
		return 0, 0, "", false
	}
	for j, wl := range want { // indentation difference at the first non-blank line
		if strings.TrimSpace(wl) == "" {
			continue
		}
		have, got := leading(srcLines[found+j]), leading(wl)
		switch {
		case strings.HasPrefix(have, got):
			shift = "+" + have[len(got):]
		case strings.HasPrefix(got, have):
			shift = "-" + got[len(have):]
		default:
			return 0, 0, "", false // tabs vs spaces: too risky to guess
		}
		break
	}
	start, end := offsets[found], offsets[found+len(want)]
	if !strings.HasSuffix(search, "\n") && end > start && src[end-1] == '\n' {
		end--
	}
	return start, end - start, shift, true
}

func leading(s string) string { return s[:len(s)-len(strings.TrimLeft(s, " \t"))] }

// reindent adds ("+ws") or removes ("-ws") indentation on non-blank lines.
func reindent(text, shift string) string {
	if len(shift) <= 1 {
		return text
	}
	ws := shift[1:]
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if shift[0] == '+' {
			lines[i] = ws + l
		} else {
			lines[i] = strings.TrimPrefix(l, ws)
		}
	}
	return strings.Join(lines, "\n")
}

// closest finds the window of lines in src sharing the most words with
// search, so a failed edit can point the model at real line numbers.
func closest(src, search string) (from, to int, ok bool) {
	want := strings.Split(strings.TrimSpace(search), "\n")
	have := strings.Split(strings.TrimRight(src, "\n"), "\n")
	if len(have) > 5000 || len(want) > len(have) {
		return 0, 0, false
	}
	wantTok := map[string]bool{}
	for _, l := range want {
		for _, t := range strings.Fields(l) {
			wantTok[t] = true
		}
	}
	best, bestScore := -1, 0.0
	for i := 0; i+len(want) <= len(have); i++ {
		hit, total := 0, 0
		for _, l := range have[i : i+len(want)] {
			for _, t := range strings.Fields(l) {
				total++
				if wantTok[t] {
					hit++
				}
			}
		}
		if total == 0 {
			continue
		}
		if score := float64(hit) / float64(max(total, len(wantTok))); score > bestScore {
			best, bestScore = i, score
		}
	}
	if best < 0 || bestScore < 0.3 {
		return 0, 0, false
	}
	return best + 1, best + len(want), true
}

// NumberedLines renders lines from..to (1-based, clamped) with numbers.
func NumberedLines(content []byte, from, to int) string {
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	var sb strings.Builder
	for i := max(1, from); i <= min(len(lines), to); i++ {
		fmt.Fprintf(&sb, "%4d| %s\n", i, lines[i-1])
	}
	return sb.String()
}

// DeleteFile removes a file (not directories, to limit blast radius).
func (w *Workspace) DeleteFile(p string) (Change, error) {
	abs, rel, err := w.Resolve(p)
	if err != nil {
		return Change{}, err
	}
	if rel == "." || protected(rel) {
		return Change{}, ErrProtected
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return Change{}, err
	}
	if st.IsDir() {
		return Change{}, fmt.Errorf("%s is a directory; delete the files inside it individually", rel)
	}
	before, err := os.ReadFile(abs)
	if err != nil {
		return Change{}, err
	}
	if err := os.Remove(abs); err != nil {
		return Change{}, err
	}
	return Change{Path: rel, Op: OpDelete, Before: before}, nil
}

// Revert undoes a change previously returned by this workspace.
func (w *Workspace) Revert(c Change) error {
	abs, rel, err := w.Resolve(c.Path)
	if err != nil {
		return err
	}
	if protected(rel) {
		return ErrProtected
	}
	switch c.Op {
	case OpCreate:
		err := os.Remove(abs)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	case OpModify, OpDelete:
		return atomicWrite(abs, c.Before, 0o644)
	}
	return fmt.Errorf("unknown op %q", c.Op)
}

// atomicWrite writes via a temp file + fsync + rename so an interrupted
// write never leaves a truncated file behind.
func atomicWrite(abs string, content []byte, mode fs.FileMode) error {
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".coder-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(content); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, abs); err != nil {
		return err
	}
	ok = true
	return nil
}

func isBinary(b []byte) bool {
	if len(b) > 8000 {
		b = b[:8000]
	}
	return bytes.IndexByte(b, 0) >= 0
}

// hasIndented reports whether any non-blank line of s starts with whitespace.
func hasIndented(s string) bool {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" && leading(l) != "" {
			return true
		}
	}
	return false
}

// trimOverlap drops lines at the start or end of replace that repeat the
// lines just outside start..end. Small models often pick a range one or
// two lines too narrow but still write those lines, which would duplicate
// them. Only distinctive lines count, so a repeated "}" is left alone.
func trimOverlap(lines []string, start, end int, replace string) string {
	if replace == "" {
		return replace
	}
	repl := strings.Split(strings.TrimSuffix(replace, "\n"), "\n")
	same := func(a, b string) bool { return strings.TrimSpace(a) == strings.TrimSpace(b) }
	distinctive := func(ls []string) bool {
		for _, l := range ls {
			if t := strings.TrimSpace(l); len(t) >= 6 && strings.ContainsAny(t, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") {
				return true
			}
		}
		return false
	}
	// Leading overlap: repl[:k] equals the k lines before start.
	for k := min(len(repl), start-1); k > 0; k-- {
		before := lines[start-1-k : start-1]
		ok := true
		for i := 0; i < k; i++ {
			if !same(repl[i], before[i]) {
				ok = false
				break
			}
		}
		if ok && distinctive(repl[:k]) {
			repl = repl[k:]
			break
		}
	}
	// Trailing overlap: repl's last k lines equal the k lines after end.
	for k := min(len(repl), len(lines)-end); k > 0; k-- {
		after := lines[end : end+k]
		ok := true
		for i := 0; i < k; i++ {
			if !same(repl[len(repl)-k+i], after[i]) {
				ok = false
				break
			}
		}
		if ok && distinctive(repl[len(repl)-k:]) {
			repl = repl[:len(repl)-k]
			break
		}
	}
	if len(repl) == 0 {
		return ""
	}
	return strings.Join(repl, "\n") + "\n"
}

// wholeFile extends a range starting at line 1 to the end of the file when
// replace is evidently a rewrite of the whole file (it contains at least
// 75% of the file's distinctive lines) but the model guessed its length
// short, which would leave a duplicated copy of the rest behind.
func wholeFile(lines []string, start, end int, replace string) int {
	if start != 1 || end >= len(lines) || end < start {
		return end
	}
	have := map[string]bool{}
	for _, l := range strings.Split(replace, "\n") {
		have[strings.TrimSpace(l)] = true
	}
	total, hit := 0, 0
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if len(t) < 4 {
			continue // blank lines and lone brackets say nothing
		}
		total++
		if have[t] {
			hit++
		}
	}
	if total >= 3 && hit*4 >= total*3 {
		return len(lines)
	}
	return end
}

// matchIndentStyle converts replace's leading spaces to tabs (or tabs to
// spaces) when the file consistently uses the other style, so a model
// that always writes 4 spaces does not produce mixed indentation (which
// breaks Python and fails gofmt).
func matchIndentStyle(lines []string, replace string) string {
	tabs, spaces, unit := 0, 0, 0
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "\t"):
			tabs++
		case strings.HasPrefix(l, " ") && strings.TrimSpace(l) != "":
			spaces++
			if n := len(leading(l)); unit == 0 || n < unit {
				unit = n
			}
		}
	}
	rl := strings.Split(replace, "\n")
	switch {
	case tabs > 0 && spaces == 0:
		runit := 0
		for _, l := range rl {
			if ld := leading(l); ld != "" && !strings.Contains(ld, "\t") && strings.TrimSpace(l) != "" {
				if runit == 0 || len(ld) < runit {
					runit = len(ld)
				}
			}
		}
		if runit == 0 {
			return replace
		}
		for i, l := range rl {
			ld := leading(l)
			if ld == "" || strings.Contains(ld, "\t") {
				continue
			}
			rl[i] = strings.Repeat("\t", len(ld)/runit) + strings.Repeat(" ", len(ld)%runit) + l[len(ld):]
		}
	case spaces > 0 && tabs == 0 && unit > 0:
		for i, l := range rl {
			ld := leading(l)
			if !strings.Contains(ld, "\t") {
				continue
			}
			rl[i] = strings.ReplaceAll(ld, "\t", strings.Repeat(" ", unit)) + l[len(ld):]
		}
	default:
		return replace
	}
	return strings.Join(rl, "\n")
}
