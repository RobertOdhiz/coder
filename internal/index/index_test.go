package index

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func names(syms []Symbol) string {
	var s []string
	for _, x := range syms {
		s = append(s, x.Kind+":"+x.Name)
	}
	return strings.Join(s, " ")
}

func TestExtract(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"a.go": {"package a\n\ntype Agent struct{}\n\nconst Max = 3\n\nfunc (a *Agent) Run() {}\n\nfunc New() *Agent { return nil }\n",
			"type:Agent const:Max method:Agent.Run func:New"},
		"a.py": {"class Account:\n    def deposit(self, n):\n        pass\n\nasync def fetch_user(uid):\n    if x:\n        pass\n",
			"class:Account func:deposit func:fetch_user"},
		"a.js": {"function capitalize(s) {\n  if (s) {\n  }\n}\nconst slugify = (t) => t;\nexport class Store {\n  save(item) {\n  }\n}\n",
			"func:capitalize func:slugify class:Store method:save"},
		"a.rs": {"pub struct Point;\nimpl Point {\n    pub fn new() -> Self { Point }\n}\n", "type:Point func:new"},
	}
	for rel, c := range cases {
		if got := names(extract(rel, []byte(c.src))); got != c.want {
			t.Errorf("%s: got %q want %q", rel, got, c.want)
		}
	}
}

func TestUpdateFindPersist(t *testing.T) {
	root := t.TempDir()
	write(t, root, "calc.py", "def add(a, b):\n    return a - b\n")
	write(t, root, "pkg/users.py", "def get_user(uid):\n    return None\n\ndef get_users():\n    return []\n")
	write(t, root, "notes.txt", "def not_code(): pass\n")

	ix := Load(root)
	if n := ix.Update([]string{"calc.py", "pkg/users.py", "notes.txt"}); n != 2 {
		t.Fatalf("parsed %d files, want 2", n)
	}
	got := ix.Find("get_user", 5)
	if len(got) != 2 || got[0].Name != "get_user" || got[0].Path != "pkg/users.py" || got[0].Line != 1 {
		t.Fatalf("Find = %+v", got)
	}
	if err := ix.Save(); err != nil {
		t.Fatal(err)
	}

	// Reloaded index skips unchanged files and picks up edits and deletions.
	ix2 := Load(root)
	if n := ix2.Update([]string{"calc.py", "pkg/users.py"}); n != 0 {
		t.Fatalf("unchanged files re-parsed: %d", n)
	}
	future := time.Now().Add(time.Second)
	write(t, root, "calc.py", "def add(a, b):\n    return a + b\n\n\ndef mul(a, b):\n    return a * b\n")
	os.Chtimes(filepath.Join(root, "calc.py"), future, future)
	if n := ix2.Update([]string{"calc.py"}); n != 1 {
		t.Fatalf("changed file not re-parsed: %d", n)
	}
	if len(ix2.Find("get_user", 5)) != 0 {
		t.Fatal("deleted file's symbols should be gone")
	}
	if s := ix2.Find("mul", 1); len(s) != 1 || s[0].Line != 5 {
		t.Fatalf("mul = %+v", s)
	}
}

func TestRelevant(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.go", "package a\n\ntype Agent struct{}\n\nfunc (a *Agent) Run() {}\n\nfunc Add(x, y int) int { return x + y }\n")
	ix := Load(root)
	ix.Update([]string{"a.go"})
	got := Format(ix.Relevant("the Run method of Agent returns too early; also fix the add helper", 10))
	for _, want := range []string{"a.go:3 type Agent", "a.go:5 method Agent.Run", "a.go:7 func Add"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
