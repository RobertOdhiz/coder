package tui

import (
	"fmt"
	tea "github.com/charmbracelet/bubbletea"
	"strings"
	"testing"

	"github.com/RobertOdhiz/coder/internal/agent"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

func TestExitSummary(t *testing.T) {
	if r, bad := exitSummary("exit code 0\nok"); r != "ok" || bad {
		t.Fatal(r)
	}
	if r, bad := exitSummary("exit code 2\nFAIL"); r != "exit 2" || !bad {
		t.Fatal(r)
	}
}

func TestMatchFiles(t *testing.T) {
	files := []string{"README.md", "internal/calc/calc.go", "cmd/calc/main.go", "calc_test.go"}
	got := matchFiles(files, "calc")
	if len(got) == 0 || got[0].text != "@calc_test.go" {
		t.Fatalf("got %+v", got)
	}
	if got := matchFiles(files, "main"); len(got) != 1 || got[0].text != "@cmd/calc/main.go" {
		t.Fatalf("got %+v", got)
	}
	if w, i := completionWord("fix @ca"); w != "@ca" || i != 4 {
		t.Fatal(w, i)
	}
}

func TestStepResultsInline(t *testing.T) {
	m := &Model{}
	m.items = []item{{kind: itUser, text: "fix"}}
	m.handleAgent(agent.EvStep{Role: "coder", Summary: "run go test ./...", Action: agent.Action{Tool: agent.ToolRun}})
	m.handleAgent(agent.EvToolResult{Role: "coder", Tool: agent.ToolRun, Output: "exit code 1\nFAIL"})
	m.handleAgent(agent.EvStep{Role: "coder", Summary: "edit calc.py", Action: agent.Action{Tool: agent.ToolEdit, Path: "calc.py"}})
	m.handleAgent(agent.EvToolResult{Role: "coder", Tool: agent.ToolEdit, Output: "modified calc.py"})
	m.handleAgent(agent.EvChange{Change: journal.Change{Path: "calc.py", Op: workspace.OpModify, Added: 1, Removed: 1}})
	if len(m.items) != 3 {
		t.Fatalf("results and changes should merge into their steps, got %d items", len(m.items))
	}
	if m.items[1].result != "exit 1" || !m.items[1].resultBad || m.items[2].change == nil {
		t.Fatalf("items = %+v", m.items)
	}
	line := m.renderItem(2, m.items[2], 80)
	if !strings.Contains(line, "edit") || !strings.Contains(line, "calc.py") || !strings.Contains(line, "+1") {
		t.Fatalf("rendered %q", line)
	}
}

func TestRenderMarkdown(t *testing.T) {
	out := renderMarkdown("Fixed **add** in `calc.py`:\n```python\nreturn a + b\n```\n- one", 60)
	out = stripANSI(out)
	for _, want := range []string{"Fixed", "add", "calc.py", "  return a + b", "• one"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "```") || strings.Contains(out, "**") {
		t.Errorf("markup left in %q", out)
	}
}

func TestRenderMarkdownReadme(t *testing.T) {
	in := "Releases are checked by `Verify`.\n\n## Layout\n\n```text\ninternal/\n└── update/   release checks\n```\n\n" +
		"## Steps\n\n1. Download\n2. Check\n   - nested\n\n| File | Purpose |\n|---|---|\n| `update.go` | verify |\n\n" +
		"```go\nfunc Verify() error {\n\treturn nil\n}\n```\n\n**Not done:** nothing ran"
	out := stripANSI(renderMarkdown(in, 70))
	for _, want := range []string{"Layout", "└── update/   release checks", "1. Download", "• nested", "│ Purpose", "      return nil", "Not done: nothing ran"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	for _, bad := range []string{"## ", "```", "**", "\n\n\n"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q left in\n%s", bad, out)
		}
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasSuffix(l, " ") {
			t.Errorf("trailing padding in %q", l)
		}
	}
}

func stripANSI(s string) string { return reANSI.ReplaceAllString(s, "") }

func TestExpandRow(t *testing.T) {
	m := &Model{screen: scrMain}
	m.chat.Width, m.chat.Height = 100, 30
	m.items = []item{{kind: itUser, text: "fix"}}
	m.handleAgent(agent.EvStep{Role: "coder", Summary: "run go test ./...", Action: agent.Action{Tool: agent.ToolRun, Command: "go test ./... -run TestVeryLongName"}})
	m.handleAgent(agent.EvToolResult{Role: "coder", Tool: agent.ToolRun, Output: "exit code 1\n--- FAIL: TestX\nFAIL"})
	collapsed := m.renderItem(1, m.items[1], 98)
	if strings.Contains(collapsed, "--- FAIL") || !strings.Contains(collapsed, "▸") {
		t.Fatalf("collapsed row should be one line with ▸: %q", collapsed)
	}
	m.items[1].expanded = true
	open := m.renderItem(1, m.items[1], 98)
	for _, want := range []string{"▾", "$ go test ./... -run TestVeryLongName", "--- FAIL: TestX"} {
		if !strings.Contains(open, want) {
			t.Errorf("expanded row missing %q:\n%s", want, open)
		}
	}
	// A click on the row's line toggles it back.
	m.refreshChat()
	line := -1
	for ln, idx := range m.lineMap {
		if idx == 1 {
			line = ln
			break
		}
	}
	m.handleMouse(tea.MouseMsg{X: 5, Y: line + 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	if m.items[1].expanded {
		t.Fatal("click should collapse the row")
	}
}

func key(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case " ":
		return tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func newQuestionModel(multi bool) (*Model, chan string) {
	m := New(Options{})
	m.screen, m.width, m.height = scrMain, 100, 40
	reply := make(chan string, 1)
	m.openQuestion(&agent.EvQuestion{Text: "Which database?", Multi: multi, Reply: reply, Options: []agent.Option{
		{Label: "SQLite", Why: "no server needed", Recommended: true},
		{Label: "PostgreSQL", Why: "scales"},
	}})
	return m, reply
}

func TestQuestionSingleChoice(t *testing.T) {
	m, reply := newQuestionModel(false)
	view := m.viewQuestion()
	for _, want := range []string{"Which database?", "SQLite", "recommended", "no server needed", "Type your own answer"} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q", want)
		}
	}
	m.questionKey(key("down"))
	m.questionKey(key("enter")) // choose PostgreSQL -> review
	if !m.q.review || !strings.Contains(m.viewQuestion(), "YOUR ANSWER") {
		t.Fatal("enter should open the review")
	}
	m.questionKey(key("esc")) // back to change it
	m.questionKey(key("up"))
	m.questionKey(key("enter"))
	m.questionKey(key("enter")) // submit
	if got := <-reply; got != "I choose: SQLite" {
		t.Fatalf("answer = %q", got)
	}
}

func TestQuestionMultiAndTyped(t *testing.T) {
	m, reply := newQuestionModel(true)
	m.questionKey(key(" "))
	m.questionKey(key("down"))
	m.questionKey(key(" "))
	m.questionKey(key("enter"))
	m.questionKey(key("enter"))
	if got := <-reply; got != "I choose: SQLite; PostgreSQL" {
		t.Fatalf("multi answer = %q", got)
	}
	m, reply = newQuestionModel(false)
	for _, r := range "redis" { // typing goes straight to "your own answer"
		m.questionKey(key(string(r)))
	}
	m.questionKey(key("enter"))
	m.questionKey(key("enter"))
	if got := <-reply; got != "redis" {
		t.Fatalf("typed answer = %q", got)
	}
}

func TestShellModeAndSuggestions(t *testing.T) {
	m := New(Options{})
	m.screen, m.width, m.height = scrMain, 100, 40
	m.input.SetValue("!git status")
	if !m.shellMode() || m.shownState() != stShell || m.inputBorder() != cAmber {
		t.Fatal("a ! command should switch the input to shell mode")
	}
	m.input.SetValue("fix the bug")
	if m.shellMode() {
		t.Fatal("normal text is not shell mode")
	}

	// Skipping a suggestion tells the agent.
	reply := make(chan agent.SuggestResult, 1)
	m.openSuggest(&agent.EvSuggest{Command: "sudo apt install sqlite3", Why: "needs root", Reply: reply})
	if v := m.viewSuggest(); !strings.Contains(v, "$ sudo apt install sqlite3") || !strings.Contains(v, "needs root") {
		t.Fatalf("suggest view: %s", v)
	}
	m.suggestKey(key("esc"))
	if r := <-reply; r.Ran {
		t.Fatal("skip should report not run")
	}

	// Running it (here: the command finished) returns its output.
	reply = make(chan agent.SuggestResult, 1)
	s := &agent.EvSuggest{Command: "echo hi", Reply: reply}
	m.userCmdDone(userCmdDoneMsg{cmd: "echo hi", out: "hi", code: 0, suggest: s})
	if r := <-reply; !r.Ran || r.Output != "hi" || r.Command != "echo hi" {
		t.Fatalf("result = %+v", r)
	}
	if last := m.items[len(m.items)-1]; last.role != "you" || last.full != "echo hi" {
		t.Fatalf("transcript row = %+v", last)
	}
}

func TestCleanOutput(t *testing.T) {
	raw := "\033[33m$ ls\033[0m\na.txt\nb.txt\n\n\033[2m[exit 0. Press enter to return to coder]\033[0m"
	if got := cleanOutput(raw); got != "a.txt\nb.txt" {
		t.Fatalf("clean = %q", got)
	}
}

func TestWheelScrollsTranscript(t *testing.T) {
	m := New(Options{})
	m.screen, m.width, m.height = scrMain, 100, 30
	m.layout()
	for i := 0; i < 80; i++ {
		m.items = append(m.items, item{kind: itInfo, text: fmt.Sprintf("line %d", i)})
	}
	m.refreshChat()
	if !m.chat.AtBottom() {
		t.Fatal("should start at the bottom")
	}
	m.handleMouse(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress, X: 10, Y: 10})
	if m.chat.AtBottom() {
		t.Fatal("the wheel should scroll the transcript up")
	}
	if !strings.Contains(m.viewLive(), "below") {
		t.Fatalf("scrolled up should show an indicator, got %q", m.viewLive())
	}
}

func TestHighlightNumberedSource(t *testing.T) {
	const source = "   1| def shipping(total):\n   2|     return total >= 50\n   3| "
	out, ok := highlightSource("cart.py", source)
	if !ok || stripANSI(out) != source {
		t.Fatalf("highlightSource returned %q, ok=%t", out, ok)
	}
}

func TestToggleTextSelection(t *testing.T) {
	m := &Model{screen: scrMain}
	if cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyF2}); cmd == nil || !m.selectText {
		t.Fatal("F2 should enable native terminal selection")
	}
	if cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyF2}); cmd == nil || m.selectText {
		t.Fatal("F2 should restore mouse controls")
	}
}
