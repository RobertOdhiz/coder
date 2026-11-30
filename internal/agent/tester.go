package agent

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/RobertOdhiz/coder/internal/verify"
)

// The tester is deterministic, not a model: it syntax-checks every file
// right after it changes and runs the project's build and test commands
// before a task is accepted. Its output is ground truth the coder and the
// reviewer can rely on.

const (
	maxGateRejects = 2 // syntax/test rejections per task before handing over to the reviewer
	windowLines    = 30
)

func (a *Agent) checker() *verify.Checker {
	if a.check == nil {
		a.check = &verify.Checker{Root: a.WS.Root}
	}
	return a.check
}

func (a *Agent) profile() verify.Profile {
	return a.checker().Detect(a.WS.Files(5000))
}

// afterWrite describes a file the coder just changed: the edited lines as
// they now read, and any syntax error. Seeing the result immediately lets
// a small model catch indentation slips and wrong line ranges without
// spending a step on read_file.
func (a *Agent) afterWrite(rel string, before, after []byte) string {
	var sb strings.Builder
	if before != nil {
		if gone := removedLines(before, after); len(gone) > 0 && len(gone) <= 8 {
			sb.WriteString("\nRemoved:\n")
			for _, l := range gone {
				sb.WriteString("  - " + l + "\n")
			}
		}
		if from, to := changedLines(before, after); to >= from {
			fmt.Fprintf(&sb, "\nLines %d-%d now read:\n%s", from, to, numberedWindow(after, from, to))
		} else {
			sb.WriteString("\n(lines removed)\n")
		}
		sb.WriteString("Line numbers below the edit may have shifted.")
	}
	probs, ok := a.checker().Syntax(rel, after)
	switch {
	case len(probs) > 0:
		a.syntaxBad[rel] = probs[0].String()
		sb.WriteString("\nSYNTAX ERROR in " + rel + ":")
		for _, p := range probs {
			sb.WriteString("\n  " + p.String())
		}
		if l := probs[0].Line; l > 0 {
			sb.WriteString("\n" + numberedWindow(after, l-3, l+3))
		}
		sb.WriteString("Fix this before doing anything else.")
	case ok:
		delete(a.syntaxBad, rel)
		sb.WriteString("\nSyntax check: OK.")
	}
	return sb.String()
}

// changedLines returns the 1-based range of lines in after that differ
// from before, padded with two lines of context. to < from means the edit
// only removed lines.
func changedLines(before, after []byte) (from, to int) {
	b := splitLines(before)
	f := splitLines(after)
	i := 0
	for i < len(b) && i < len(f) && b[i] == f[i] {
		i++
	}
	k := 0
	for k < len(b)-i && k < len(f)-i && b[len(b)-1-k] == f[len(f)-1-k] {
		k++
	}
	first, last := i+1, len(f)-k // 1-based, inclusive
	if last < first {
		return 1, 0
	}
	from, to = max(1, first-2), min(len(f), last+2)
	if to-from >= windowLines {
		to = from + windowLines - 1
	}
	return from, to
}

// removedLines returns the lines of before that the change replaced.
func removedLines(before, after []byte) []string {
	b, f := splitLines(before), splitLines(after)
	i := 0
	for i < len(b) && i < len(f) && b[i] == f[i] {
		i++
	}
	k := 0
	for k < len(b)-i && k < len(f)-i && b[len(b)-1-k] == f[len(f)-1-k] {
		k++
	}
	var out []string
	for _, l := range b[i : len(b)-k] {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// numberedWindow renders lines from..to (1-based, clamped) with numbers.
func numberedWindow(content []byte, from, to int) string {
	lines := splitLines(content)
	from, to = max(1, from), min(len(lines), to)
	var sb strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&sb, "%4d| %s\n", i, lines[i-1])
	}
	return sb.String()
}

// syntaxGate re-checks every file changed in this task.
func (a *Agent) syntaxGate() string {
	var bad []string
	files := make([]string, 0, len(a.taskFiles))
	for f := range a.taskFiles {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		content := a.WS.Current(f)
		if content == nil {
			continue
		}
		if probs, _ := a.checker().Syntax(f, content); len(probs) > 0 {
			bad = append(bad, f+" "+probs[0].String())
		}
	}
	return strings.Join(bad, "; ")
}

// testGate runs the project's build and test commands and returns the
// failure report, or "" if all passed (or none apply). Command output is
// recorded as the reviewer's evidence.
func (a *Agent) testGate(ctx context.Context, events chan<- Event) string {
	cmds := a.profile().Commands
	if len(cmds) == 0 {
		return ""
	}
	var evidence, all strings.Builder
	defer func() { a.lastRun = truncate(evidence.String(), 3000) }()
	for _, c := range cmds {
		if !a.commandAllowed(c) && !a.ask(events, "command", "Run tests?", c, &a.allowCommands) {
			fmt.Fprintf(&evidence, "$ %s\n(skipped: not approved)\n", c)
			return ""
		}
		events <- EvStatus{Text: "tester running " + c}
		rr := a.runCommand(ctx, c, events, false, false)
		out, code, err := rr.out, rr.code, rr.err
		if ctx.Err() != nil {
			return ""
		}
		if err != nil {
			fmt.Fprintf(&evidence, "$ %s\n%s\n", c, err)
			events <- EvStep{Role: "tester", Action: Action{Tool: ToolRun, Command: c}, Summary: c + " could not run"}
			return "" // tooling problem, not the coder's fault
		}
		out = strings.TrimSpace(out)
		fmt.Fprintf(&evidence, "$ %s\nexit code %d\n%s\n", c, code, headTail(out, 1500))
		if code != 0 {
			events <- EvStep{Role: "tester", Action: Action{Tool: ToolRun, Command: c}, Summary: c + " failed"}
			events <- EvToolResult{Role: "tester", Tool: ToolRun, Output: out}
			return fmt.Sprintf("$ %s\nexit code %d\n%s", c, code, headTail(out, a.outputCap(3000)))
		}
		events <- EvStep{Role: "tester", Action: Action{Tool: ToolRun, Command: c}, Summary: c + " passed"}
		a.checks = append(a.checks, "`"+c+"` passed")
		all.WriteString(out + "\n")
	}
	// Passing is not enough: a new test placed where the runner never
	// finds it (outside the TestCase class, under `if __name__ ==
	// "__main__"`) passes trivially. Every test the task added must show
	// up in the runner's verbose output.
	if missing := a.testsNotRun(all.String()); len(missing) > 0 {
		events <- EvStep{Role: "tester", Action: Action{Tool: ToolFinish}, Summary: "new tests never ran: " + strings.Join(missing, ", ")}
		return fmt.Sprintf("the tests pass, but these new tests never ran: %s. They are probably outside the test class or below `if __name__ == \"__main__\":`. "+
			"Move each one inside the TestCase class (indented as a method), above the __main__ block.", strings.Join(missing, ", "))
	}
	return ""
}

var rePyNewTest = regexp.MustCompile(`(?m)^\+\s*(?:async\s+)?def (test_\w+)\(`)

// testsNotRun lists Python test functions added in this task's diffs that
// do not appear in the (verbose) test output.
func (a *Agent) testsNotRun(out string) []string {
	if !strings.Contains(out, "test_") && !strings.Contains(out, "Ran ") && !strings.Contains(out, "passed") {
		return nil // not a Python runner's output
	}
	seen := map[string]bool{}
	var missing []string
	for _, d := range a.taskDiffs {
		for _, m := range rePyNewTest.FindAllStringSubmatch(d, -1) {
			name := m[1]
			if seen[name] {
				continue
			}
			seen[name] = true
			if !regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`).MatchString(out) {
				missing = append(missing, name)
			}
		}
	}
	return missing
}

// headTail keeps the start (build errors) and the end (test summaries)
// of long output.
func headTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	head := n / 3
	return truncate(s, head) + "\n…\n" + s[len(s)-(n-head):]
}

// hygieneGate checks the task's created and changed files for docs nobody
// asked for, secrets, junk files and misplaced tests.
func (a *Agent) hygieneGate() []string {
	changed := map[string][]byte{}
	for f := range a.taskFiles {
		if b := a.WS.Current(f); b != nil {
			changed[f] = b
		}
	}
	return verify.Hygiene(a.task, sortedKeys(a.taskCreated), changed, a.WS.Files(5000))
}

var reRename = regexp.MustCompile("(?i)\\brename\\s+(?:the\\s+)?(?:function|method|class|variable|field|type|constant|struct|var)?\\s*[`'\"]?([A-Za-z_][A-Za-z0-9_]*)[`'\"]?(?:\\s+(?:function|method|class|variable))?\\s+(?:to|as|into)\\s+[`'\"]?([A-Za-z_][A-Za-z0-9_]*)")

// renameGate checks a "rename X to Y" task deterministically: any whole-
// word X left in the project is a missed reference.
func (a *Agent) renameGate() string {
	m := reRename.FindStringSubmatch(a.task)
	if m == nil || m[1] == m[2] {
		return ""
	}
	out, err := a.WS.Search(`\b`+regexp.QuoteMeta(m[1])+`\b`, 20)
	if err != nil || strings.TrimSpace(out) == "" || strings.HasPrefix(out, "no matches") {
		return ""
	}
	return fmt.Sprintf("%q still appears (rename it to %q everywhere, including call sites and imports):\n%s", m[1], m[2], out)
}

var reBugTask = regexp.MustCompile(`(?i)\b(test|tests|fail|failing|fails|error|errors|bug|broken|crash|crashes|fix)\b`)

// preflight runs the tests before a bug-fix task starts, so the coder sees
// the actual failure instead of guessing where it is.
func (a *Agent) preflight(ctx context.Context, task string, events chan<- Event) string {
	if !reBugTask.MatchString(task) {
		return ""
	}
	p := a.profile()
	for _, c := range p.Commands {
		if !a.commandAllowed(c) {
			return ""
		}
		events <- EvStatus{Text: "tester running " + c}
		rr := a.runCommand(ctx, c, events, false, false)
		out, code, err := rr.out, rr.code, rr.err
		if err != nil || ctx.Err() != nil {
			return ""
		}
		if code != 0 {
			a.preflightFailed = true
			events <- EvStep{Role: "tester", Action: Action{Tool: ToolRun, Command: c}, Summary: c + " fails before any change"}
			return fmt.Sprintf("$ %s\nexit code %d\n%s", c, code, headTail(strings.TrimSpace(out), a.outputCap(3000)))
		}
	}
	return ""
}
