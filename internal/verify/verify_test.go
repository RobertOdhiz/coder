package verify

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoAndJSONSyntax(t *testing.T) {
	c := &Checker{Root: t.TempDir()}
	if p, ok := c.Syntax("a.go", []byte("package a\nfunc F() {}\n")); !ok || len(p) != 0 {
		t.Fatalf("valid go: %v %v", p, ok)
	}
	p, _ := c.Syntax("a.go", []byte("package a\n\nfunc F() {\n\treturn 1 +\n}\n"))
	if len(p) == 0 || p[0].Line != 5 {
		t.Fatalf("broken go: %v", p)
	}
	p, _ = c.Syntax("x.json", []byte("{\n  \"a\": 1,\n}\n"))
	if len(p) != 1 || p[0].Line != 3 {
		t.Fatalf("broken json: %v", p)
	}
	if _, ok := c.Syntax("notes.txt", []byte("x")); ok {
		t.Fatal("txt has no checker")
	}
}

func TestPythonSyntax(t *testing.T) {
	c := &Checker{Root: t.TempDir()}
	if c.Python() == "" {
		t.Skip("no python")
	}
	if p, ok := c.Syntax("a.py", []byte("def f():\n    return 1\n")); !ok || len(p) != 0 {
		t.Fatalf("valid py: %v %v", p, ok)
	}
	p, ok := c.Syntax("a.py", []byte("def f():\n    return (1\n\nx = 2\n"))
	if !ok || len(p) != 1 || p[0].Line == 0 {
		t.Fatalf("broken py: %v %v", p, ok)
	}
	if _, err := os.Stat(filepath.Join(c.Root, "__pycache__")); err == nil {
		t.Fatal("syntax check must not write bytecode")
	}
}

func TestNodeSyntax(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	c := &Checker{Root: t.TempDir()}
	p, ok := c.Syntax("a.js", []byte("function f() {\n  return 1;\n}\n"))
	if !ok || len(p) != 0 {
		t.Fatalf("valid js: %v", p)
	}
	p, _ = c.Syntax("a.js", []byte("function f() {\n  return 1;\n\n"))
	if len(p) != 1 {
		t.Fatalf("broken js: %v", p)
	}
}

func TestDetect(t *testing.T) {
	root := t.TempDir()
	c := &Checker{Root: root}
	if p := c.Detect([]string{"go.mod", "a.go"}); strings.Join(p.Commands, ",") != "go build ./...,go test ./..." {
		t.Fatalf("go: %v", p.Commands)
	}
	os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"scripts":{"test":"echo \"Error: no test specified\" && exit 1"}}`), 0o644)
	if p := c.Detect([]string{"package.json"}); len(p.Commands) != 0 {
		t.Fatalf("npm placeholder test must be ignored: %v", p.Commands)
	}
	if c.Python() == "" {
		return
	}
	os.WriteFile(filepath.Join(root, "test_a.py"), []byte("def test_x():\n    assert 1\n"), 0o644)
	p := c.Detect([]string{"a.py", "test_a.py"})
	if len(p.Commands) != 1 || len(p.Hints) == 0 {
		t.Fatalf("python: %+v", p)
	}
	if !c.HasPytest() && !strings.Contains(strings.Join(p.Hints, " "), "test_a.py uses bare pytest-style") {
		t.Fatalf("expected pytest-style warning: %v", p.Hints)
	}
}

func TestScriptRunsNoTests(t *testing.T) {
	root := t.TempDir()
	c := &Checker{Root: root}
	os.WriteFile(filepath.Join(root, "test_a.py"), []byte("def test_x():\n    assert 1\n"), 0o644)
	os.WriteFile(filepath.Join(root, "test_b.py"), []byte("import unittest\ndef test_x():\n    pass\nif __name__ == '__main__':\n    unittest.main()\n"), 0o644)
	if f, ok := c.ScriptRunsNoTests("python3 test_a.py"); !ok || f != "test_a.py" {
		t.Fatal("bare test file run as script should be flagged")
	}
	for _, cmd := range []string{"python3 test_b.py", "python3 -m pytest test_a.py", "go test ./..."} {
		if _, ok := c.ScriptRunsNoTests(cmd); ok {
			t.Fatalf("%q should not be flagged", cmd)
		}
	}
}

func TestFixGo(t *testing.T) {
	broken := "// Package s has helpers.\npackage s\n\nimport \"strings\"\n\nfunc Shout(s string) string { return strings.ToUpper(s) }\nimport \"unicode/utf8\"\n\nfunc N(s string) int {\n    return utf8.RuneCountInString(s)\n}\n"
	got, changed := FixGo([]byte(broken))
	want := "// Package s has helpers.\npackage s\n\nimport (\n\t\"strings\"\n\t\"unicode/utf8\"\n)\n\nfunc Shout(s string) string { return strings.ToUpper(s) }\n\nfunc N(s string) int {\n\treturn utf8.RuneCountInString(s)\n}\n"
	if !changed || string(got) != want {
		t.Fatalf("FixGo =\n%s", got)
	}
	// Import before the package clause.
	if got, _ := FixGo([]byte("import \"fmt\"\n\npackage s\n\nfunc F() { fmt.Println() }\n")); !strings.HasPrefix(string(got), "package s\n\nimport \"fmt\"") {
		t.Fatalf("pre-package import:\n%s", got)
	}
	// Real syntax errors are left alone.
	bad := "package s\n\nfunc F() {\n"
	if got, changed := FixGo([]byte(bad)); changed || string(got) != bad {
		t.Fatal("unfixable file must be unchanged")
	}
}

func TestHygiene(t *testing.T) {
	all := []string{"go.mod", "pkg/a.go", "pkg/a_test.go", "lonely/x_test.go", "NOTES.md", "app.py", "testing_utils.py", "calc.py.bak", "a.go", "b.go"}
	created := []string{"NOTES.md", "lonely/x_test.go", "testing_utils.py", "calc.py.bak", "pkg/a_test.go"}
	changed := map[string][]byte{
		"app.py":       []byte("import os\nAPI_KEY = \"sk-abcdefghijklmnopqrstuvwxyz123456\"\n"),
		"settings.py":  []byte("password = os.environ[\"DB_PASSWORD\"]\n"),
		"test_auth.py": []byte("password = \"hunter2hunter2\"\n"),
	}
	got := strings.Join(Hygiene("add a helper", created, changed, all), "\n")
	for _, want := range []string{"NOTES.md: a documentation file", "lonely/x_test.go: Go tests must sit", "testing_utils.py: Python test files", "calc.py.bak: looks like a backup", "app.py line 2: looks like a hard-coded API token"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"pkg/a_test.go", "settings.py", "test_auth.py"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("false positive for %s:\n%s", unwanted, got)
		}
	}
	if p := Hygiene("update the README", []string{"NOTES.md"}, nil, all); len(p) != 0 {
		t.Errorf("docs were asked for: %v", p)
	}
}

func TestDuplicates(t *testing.T) {
	src := "import unittest\n\nclass TestPricing(unittest.TestCase):\n    pass\n\nclass TestPricing(unittest.TestCase):\n    def test_x(self):\n        pass\n"
	d := Duplicates("tests/test_p.py", []byte(src))
	if len(d) != 1 || d[0].Line != 6 || !strings.Contains(d[0].Msg, "already defined at line 3") {
		t.Fatalf("got %v", d)
	}
	if d := Duplicates("a.py", []byte("class A:\n    def run(self): pass\nclass B:\n    def run(self): pass\n")); len(d) != 0 {
		t.Fatalf("methods in different classes are fine: %v", d)
	}
}
