package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func root(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestGuardRestores(t *testing.T) {
	r := root(t)
	os.WriteFile(filepath.Join(r, "app.py"), []byte("x = 1\n"), 0o644)
	os.WriteFile(filepath.Join(r, "keep.py"), []byte("y = 2\n"), 0o644)
	os.WriteFile(filepath.Join(r, "notes.log"), []byte("a\n"), 0o644)
	s := Take(r)
	os.WriteFile(filepath.Join(r, "app.py"), []byte("x = 999\n"), 0o644)   // changed
	os.Remove(filepath.Join(r, "keep.py"))                                 // deleted
	os.WriteFile(filepath.Join(r, "new.go"), []byte("package x\n"), 0o644) // created
	os.WriteFile(filepath.Join(r, "notes.log"), []byte("b\n"), 0o644)      // not protected
	os.MkdirAll(filepath.Join(r, "__pycache__"), 0o755)
	os.WriteFile(filepath.Join(r, "__pycache__", "app.pyc"), []byte("bytecode"), 0o644)

	got := strings.Join(s.Restore(), ", ")
	if got != "app.py (changed), keep.py (deleted), new.go (created)" {
		t.Fatalf("restored: %s", got)
	}
	for f, want := range map[string]string{"app.py": "x = 1\n", "keep.py": "y = 2\n", "notes.log": "b\n"} {
		if b, _ := os.ReadFile(filepath.Join(r, f)); string(b) != want {
			t.Errorf("%s = %q", f, b)
		}
	}
	if _, err := os.Stat(filepath.Join(r, "new.go")); err == nil {
		t.Error("created source file should be removed")
	}
	if _, err := os.Stat(filepath.Join(r, "__pycache__", "app.pyc")); err != nil {
		t.Error("build output must be left alone")
	}
}

func TestJobLogsAndProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	r := root(t)
	run := &Runner{Policy: Policy{Root: r}, Dir: filepath.Join(r, ".coder", "jobs")}
	j, err := run.Start("echo one; echo two; exit 3", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	<-j.Done()
	if code, err := j.Result(); code != 3 || err != nil {
		t.Fatalf("result %d %v", code, err)
	}
	if out := j.Output(1000); !strings.Contains(out, "one\ntwo") {
		t.Fatalf("log = %q", out)
	}
	info, _ := os.ReadFile(j.InfoPath)
	if !strings.Contains(string(info), "status:  exit 3") || !strings.Contains(string(info), "two") {
		t.Fatalf("progress file = %s", info)
	}
	slow, _ := run.Start("sleep 30", time.Minute)
	if !slow.Running() {
		t.Fatal("should be running")
	}
	run.Close()
	select {
	case <-slow.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Close should stop running jobs")
	}
}

func TestMacSandboxBlocksOutside(t *testing.T) {
	if Available() != SandboxMac {
		t.Skip("no sandbox-exec")
	}
	r := root(t)
	outside := filepath.Join(home(), ".coder-sandbox-test")
	defer os.Remove(outside)
	run := &Runner{Policy: Policy{Root: r}, Dir: filepath.Join(r, ".coder", "jobs")}
	os.MkdirAll(filepath.Join(r, ".git"), 0o755)
	j, err := run.Start("echo in > inside.txt; echo out > "+outside+"; echo g > .git/x; curl -s -m 3 https://example.com >/dev/null && echo NET || echo NONET", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	<-j.Done()
	out := j.Output(4000)
	if _, err := os.Stat(filepath.Join(r, "inside.txt")); err != nil {
		t.Fatal("writing inside the project should work: " + out)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("writing outside the project must be blocked")
	}
	if _, err := os.Stat(filepath.Join(r, ".git", "x")); err == nil {
		t.Fatal(".git must be read-only")
	}
	if !strings.Contains(out, "NONET") {
		t.Fatalf("network must be blocked: %s", out)
	}
}
