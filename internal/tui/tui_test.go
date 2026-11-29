package tui

import (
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
	for _, want := range []string{"Fixed", "add", "calc.py", "  return a + b", "- one"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "```") || strings.Contains(out, "**") {
		t.Errorf("markup left in %q", out)
	}
}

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
