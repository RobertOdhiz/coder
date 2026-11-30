package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newWS(t *testing.T) *Workspace {
	t.Helper()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestResolveSandbox(t *testing.T) {
	w := newWS(t)
	abs := "/etc/passwd"
	if runtime.GOOS == "windows" {
		abs = `C:\Windows\win.ini` // "/etc/passwd" has no drive, so it is relative there
	}
	for _, bad := range []string{"../x", "a/../../x", abs} {
		if _, _, err := w.Resolve(bad); err != ErrOutside {
			t.Errorf("Resolve(%q) err=%v, want ErrOutside", bad, err)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(w.Root, "link")); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	if _, err := w.WriteFile("link/evil.txt", []byte("x")); err != ErrOutside {
		t.Errorf("write through symlink err=%v, want ErrOutside", err)
	}
	if _, err := w.WriteFile(".git/config", []byte("x")); err != ErrProtected {
		t.Errorf("write .git err=%v, want ErrProtected", err)
	}
}

func TestWriteEditDeleteRevert(t *testing.T) {
	w := newWS(t)
	c1, err := w.WriteFile("src/a.go", []byte("package a\n\nfunc A() int {\n\treturn 1\n}\n"))
	if err != nil || c1.Op != OpCreate {
		t.Fatalf("create: %v %v", c1.Op, err)
	}
	c2, err := w.EditFile("src/a.go", "\treturn 1", "\treturn 2")
	if err != nil || c2.Op != OpModify {
		t.Fatalf("edit: %v", err)
	}
	// Trailing-whitespace tolerant match.
	if _, err := w.EditFile("src/a.go", "func A() int {   \n\treturn 2\n", "func A() int {\n\treturn 3\n"); err != nil {
		t.Fatalf("fuzzy edit: %v", err)
	}
	got, _, _ := w.ReadFile("src/a.go")
	if !strings.Contains(string(got), "return 3") {
		t.Fatalf("content = %q", got)
	}
	if _, err := w.EditFile("src/a.go", "nope", "x"); err == nil {
		t.Fatal("expected not-found error")
	}
	c4, err := w.DeleteFile("src/a.go")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Revert(c4); err != nil {
		t.Fatal(err)
	}
	if err := w.Revert(c1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(w.Root, "src/a.go")); !os.IsNotExist(err) {
		t.Fatal("revert of create should remove file")
	}
	// No temp files left behind.
	ents, _ := os.ReadDir(filepath.Join(w.Root, "src"))
	if len(ents) != 0 {
		t.Fatalf("leftover files: %v", ents)
	}
}

func TestTreeAndSearch(t *testing.T) {
	w := newWS(t)
	w.WriteFile("main.go", []byte("package main\n// TODO fix\n"))
	w.WriteFile("node_modules/x/index.js", []byte("TODO"))
	os.WriteFile(filepath.Join(w.Root, ".gitignore"), []byte("*.log\n"), 0o644)
	w.WriteFile("debug.log", []byte("TODO"))
	w.ignore = loadIgnore(w.Root)
	tree, _ := w.Tree(".", 100)
	if strings.Contains(tree, "node_modules") || strings.Contains(tree, "debug.log") || !strings.Contains(tree, "main.go") {
		t.Errorf("tree:\n%s", tree)
	}
	res, _ := w.Search("TODO", 10)
	if !strings.Contains(res, "main.go:2:") || strings.Contains(res, "node_modules") {
		t.Errorf("search: %s", res)
	}
}

func TestRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
	w := newWS(t)
	out, code, err := w.Run(context.Background(), "echo hi; exit 3", 5*time.Second)
	if err != nil || code != 3 || strings.TrimSpace(out) != "hi" {
		t.Fatalf("out=%q code=%d err=%v", out, code, err)
	}
	_, _, err = w.Run(context.Background(), "sleep 5", 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout")
	}
	var c capBuffer
	c.Write([]byte(strings.Repeat("a", MaxOutput)))
	c.Write([]byte(strings.Repeat("b", MaxOutput)))
	if s := c.String(); !strings.Contains(s, "omitted") || len(s) > MaxOutput+100 {
		t.Fatalf("cap buffer len=%d", len(s))
	}
}

func TestLineEditAndNumbers(t *testing.T) {
	w := newWS(t)
	w.WriteFile("c.py", []byte("def add(a, b):\n    return a - b\n\n\ndef mul(a, b):\n    return a * b\n"))
	after, _, err := w.ComputeLineEdit("c.py", 2, 2, "    return a + b")
	if err != nil || string(after) != "def add(a, b):\n    return a + b\n\n\ndef mul(a, b):\n    return a * b\n" {
		t.Fatalf("line edit = %q %v", after, err)
	}
	ins, _, _ := w.ComputeLineEdit("c.py", 1, 0, "import math\n")
	if !strings.HasPrefix(string(ins), "import math\ndef add") {
		t.Fatalf("insert = %q", ins)
	}
	app, _, err := w.ComputeLineEdit("c.py", 7, 6, "x = 1")
	if err != nil || !strings.HasSuffix(string(app), "return a * b\nx = 1\n") {
		t.Fatalf("append = %q %v", app, err)
	}
	// A replacement that lost its indentation gets the original's.
	if fixed, _, _ := w.ComputeLineEdit("c.py", 2, 2, "return a + b"); !strings.Contains(string(fixed), "\n    return a + b\n") {
		t.Fatalf("indent restore = %q", fixed)
	}
	// A too-narrow range whose replacement repeats the neighbouring lines
	// must not duplicate them.
	g := "func Sum(xs []int) int {\n\ttotal := 0\n\tfor i := 0; i < len(xs)-1; i++ {\n\t\ttotal += xs[i]\n\t}\n\treturn total\n}\n"
	w.WriteFile("s.go", []byte(g))
	fixedGo, _, _ := w.ComputeLineEdit("s.go", 3, 5, "\ttotal := 0\n\tfor i := 0; i < len(xs); i++ {\n\t\ttotal += xs[i]\n\t}\n\treturn total")
	if want := strings.Replace(g, "len(xs)-1", "len(xs)", 1); string(fixedGo) != want {
		t.Fatalf("overlap = %q", fixedGo)
	}
	// Same, with the model writing spaces into a tab-indented file.
	spaced, _, _ := w.ComputeLineEdit("s.go", 3, 5, "    total := 0\n    for i := 0; i < len(xs); i++ {\n        total += xs[i]\n    }\n    return total")
	if want := strings.Replace(g, "len(xs)-1", "len(xs)", 1); string(spaced) != want {
		t.Fatalf("spaces into tabs = %q", spaced)
	}
	// A full rewrite sent with a too-short range replaces the whole file.
	full := "package a\n\nfunc A() {}\n\nfunc B() {}\n"
	w.WriteFile("a.go", []byte(full))
	if got, _, _ := w.ComputeLineEdit("a.go", 1, 3, "package a\n\nfunc A() {}\n\nfunc B() {}\n\nfunc C() {}"); string(got) != full+"\nfunc C() {}\n" {
		t.Fatalf("whole file = %q", got)
	}
	// Also when the rewrite changed a line or two (here, the import).
	g2 := "// Package s.\npackage s\n\nimport \"strings\"\n\n// Shout upper-cases.\nfunc Shout(s string) string { return strings.ToUpper(s) }\n"
	w.WriteFile("s2.go", []byte(g2))
	rewrite := "// Package s.\npackage s\n\nimport (\n\t\"strings\"\n\t\"unicode\"\n)\n\n// Shout upper-cases.\nfunc Shout(s string) string { return strings.ToUpper(s) }\n"
	if got, _, _ := w.ComputeLineEdit("s2.go", 1, 1, rewrite); string(got) != rewrite {
		t.Fatalf("near-whole rewrite = %q", got)
	}
	// But replacing just the header keeps the rest.
	if got, _, _ := w.ComputeLineEdit("s2.go", 1, 4, "// Package s.\npackage s\n\nimport (\n\t\"strings\"\n)"); !strings.Contains(string(got), "func Shout") {
		t.Fatalf("header edit lost the body: %q", got)
	}
	// A range past the end appends instead of failing.
	if past, _, err := w.ComputeLineEdit("c.py", 9, 12, "x = 2"); err != nil || !strings.HasSuffix(string(past), "return a * b\nx = 2\n") {
		t.Fatalf("past-end = %q %v", past, err)
	}
	if _, _, err := w.ComputeLineEdit("c.py", 0, 1, "x"); err == nil {
		t.Fatal("expected range error")
	}
	// Wrong indentation in search is tolerated and replace is shifted to match.
	ind, _, err := w.ComputeEdit("c.py", "return a - b", "return a + b")
	if err != nil || !strings.Contains(string(ind), "\n    return a + b\n") {
		t.Fatalf("indent-insensitive = %q %v", ind, err)
	}
	// A near miss points at real line numbers.
	if _, _, err := w.ComputeEdit("c.py", "def mul(x, y):\n    return a * b", "z"); err == nil || !strings.Contains(err.Error(), "closest lines are 5-6") {
		t.Fatalf("closest hint: %v", err)
	}
	// Search text copied from the numbered view still works.
	got, _, err := w.ComputeEdit("c.py", "   2|     return a - b", "   2|     return a + b")
	if err != nil || !strings.Contains(string(got), "return a + b") {
		t.Fatalf("numbered search: %q %v", got, err)
	}
	if n := Numbered([]byte("a\nb\n")); n != "   1| a\n   2| b\n" {
		t.Fatalf("Numbered = %q", n)
	}
	if _, _, err := w.ReadFile("missing.txt"); err == nil || strings.Contains(err.Error(), w.Root) {
		t.Fatalf("error should be relative: %v", err)
	}
}
