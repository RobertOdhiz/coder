// Package verify gives the agent deterministic feedback that does not
// depend on the model's judgement: per-file syntax checks right after an
// edit, and the project's own build and test commands before a task is
// accepted. Small models routinely claim success; these checks don't.
package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Problem is a syntax error at a 1-based line (0 if unknown).
type Problem struct {
	Line int
	Msg  string
}

func (p Problem) String() string {
	if p.Line > 0 {
		return fmt.Sprintf("line %d: %s", p.Line, p.Msg)
	}
	return p.Msg
}

const checkTimeout = 15 * time.Second

// Checker runs syntax checks and detects project commands. External tool
// lookups are cached; it is safe for concurrent use.
type Checker struct {
	Root string

	once   sync.Once
	python string // interpreter path, "" if none
	node   string
	pytest bool
}

func (c *Checker) probe() {
	c.once.Do(func() {
		for _, name := range []string{"python3", "python"} {
			if p, err := exec.LookPath(name); err == nil {
				c.python = p
				break
			}
		}
		if p, err := exec.LookPath("node"); err == nil {
			c.node = p
		}
		if c.python != "" {
			ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
			defer cancel()
			c.pytest = exec.CommandContext(ctx, c.python, "-c", "import pytest").Run() == nil
		}
	})
}

// Python returns the command name to run Python with ("" if none).
func (c *Checker) Python() string {
	c.probe()
	if c.python == "" {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(c.python), ".exe")
}

// HasPytest reports whether pytest is importable.
func (c *Checker) HasPytest() bool { c.probe(); return c.pytest }

var reTopDef = regexp.MustCompile(`^(?:async\s+)?(?:def|class|function)\s+([A-Za-z_$][\w$]*)`)

// Duplicates finds top-level functions or classes defined twice in a
// Python or JavaScript file. Both languages accept it, but the second
// definition silently replaces the first (e.g. a second TestCase class
// hides the original tests). Go reports duplicates as compile errors.
func Duplicates(rel string, content []byte) []Problem {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".py", ".js", ".mjs", ".cjs", ".ts", ".jsx", ".tsx":
	default:
		return nil
	}
	first := map[string]int{}
	var out []Problem
	for i, l := range strings.Split(string(content), "\n") {
		m := reTopDef.FindStringSubmatch(strings.TrimPrefix(l, "export "))
		if m == nil {
			continue
		}
		if at, ok := first[m[1]]; ok {
			out = append(out, Problem{Line: i + 1, Msg: fmt.Sprintf("%s is already defined at line %d; this second definition replaces the first. Merge them into one", m[1], at)})
			continue
		}
		first[m[1]] = i + 1
	}
	return out
}

// Syntax checks one file's content. ok is false when no checker exists
// for the file type (so "no problems" can't be claimed).
func (c *Checker) Syntax(rel string, content []byte) (probs []Problem, ok bool) {
	if d := Duplicates(rel, content); len(d) > 0 {
		return d, true
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		return goSyntax(rel, content), true
	case ".json":
		return jsonSyntax(content), true
	case ".py":
		c.probe()
		if c.python == "" {
			return nil, false
		}
		return c.pySyntax(content)
	case ".js", ".cjs", ".mjs":
		c.probe()
		if c.node == "" {
			return nil, false
		}
		return c.nodeSyntax(rel, content)
	}
	return nil, false
}

func goSyntax(rel string, content []byte) []Problem {
	_, err := parser.ParseFile(token.NewFileSet(), rel, content, parser.AllErrors)
	if err == nil {
		return nil
	}
	var out []Problem
	if list, ok := err.(scanner.ErrorList); ok {
		for i, e := range list {
			if i == 3 {
				break
			}
			out = append(out, Problem{Line: e.Pos.Line, Msg: e.Msg})
		}
		return out
	}
	return []Problem{{Msg: err.Error()}}
}

func jsonSyntax(content []byte) []Problem {
	var v any
	err := json.Unmarshal(content, &v)
	if err == nil {
		return nil
	}
	if se, ok := err.(*json.SyntaxError); ok {
		return []Problem{{Line: 1 + bytes.Count(content[:min(int(se.Offset), len(content))], []byte("\n")), Msg: se.Error()}}
	}
	return []Problem{{Msg: err.Error()}}
}

// pyCheck parses stdin with ast (no .pyc files are written) and prints
// "line<TAB>message" on error.
const pyCheck = `import ast, sys
src = sys.stdin.buffer.read()
try:
    ast.parse(src)
except SyntaxError as e:
    print(f"{e.lineno or 0}\t{e.msg}")
    sys.exit(1)`

func (c *Checker) pySyntax(content []byte) ([]Problem, bool) {
	out, err := c.runTool(content, c.python, "-I", "-c", pyCheck)
	if err == nil {
		return nil, true
	}
	line, msg, found := strings.Cut(strings.TrimSpace(out), "\t")
	if !found {
		return nil, false // interpreter trouble, not a syntax verdict
	}
	n, _ := strconv.Atoi(line)
	return []Problem{{Line: n, Msg: msg}}, true
}

var reNodeLine = regexp.MustCompile(`:(\d+)\n`)

func (c *Checker) nodeSyntax(rel string, content []byte) ([]Problem, bool) {
	// node --check reads a file, so check a temp copy with the same
	// extension (module type depends on it).
	f, err := os.CreateTemp("", "coder-check-*"+filepath.Ext(rel))
	if err != nil {
		return nil, false
	}
	defer os.Remove(f.Name())
	f.Write(content)
	f.Close()
	out, err := c.runTool(nil, c.node, "--check", f.Name())
	if err == nil {
		return nil, true
	}
	if _, isExit := err.(*exec.ExitError); !isExit {
		return nil, false
	}
	p := Problem{Msg: "syntax error"}
	if m := reNodeLine.FindStringSubmatch(out); m != nil {
		p.Line, _ = strconv.Atoi(m[1])
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "Error:") {
			p.Msg = strings.TrimSpace(l)
			break
		}
	}
	return []Problem{p}, true
}

func (c *Checker) runTool(stdin []byte, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = c.Root
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.String(), err
}
