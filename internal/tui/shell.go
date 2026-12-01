package tui

// Shell commands typed by the user ("!cmd") and commands the coder
// suggests for the user to run. Both run in the user's own terminal,
// outside the sandbox, with full access to it (sudo prompts, logins), and
// their output is handed to the coder as context.

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/RobertOdhiz/coder/internal/agent"
)

// shellMode reports whether the input holds a "!" command.
func (m *Model) shellMode() bool {
	return m.question == nil && m.approval == nil && strings.HasPrefix(strings.TrimSpace(m.input.Value()), "!")
}

// applyInputStyle colours the input for shell mode.
func (m *Model) applyInputStyle() {
	if m.shellMode() {
		m.input.FocusedStyle.Prompt = sYellow.Bold(true)
		m.input.FocusedStyle.Text = sYellow
	} else {
		m.input.FocusedStyle.Prompt = sAccentB
		m.input.FocusedStyle.Text = sText
	}
}

type userCmdDoneMsg struct {
	cmd     string
	out     string
	code    int
	err     error
	suggest *agent.EvSuggest // set when the user ran a suggested command
}

// capture keeps a copy of a command's output (capped) while it is also
// shown on the terminal.
type capture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buf.Len() < 256<<10 {
		c.buf.Write(p)
	}
	return len(p), nil
}

// runUserCommand hands the terminal to cmd (so prompts such as sudo's
// work), shows its output live, and returns to coder afterwards.
func (m *Model) runUserCommand(cmd string, s *agent.EvSuggest) tea.Cmd {
	var c *exec.Cmd
	if runtime.GOOS == "windows" {
		c = exec.Command("cmd", "/C", cmd)
	} else {
		// Show the command, run it, then wait for enter so its output can
		// be read before coder takes the screen back.
		script := `printf '\033[33m$ %s\033[0m\n' "$1"; eval "$1"; s=$?; ` +
			`printf '\n\033[2m[exit %d. Press enter to return to coder]\033[0m' "$s"; read _; exit $s`
		c = exec.Command("sh", "-c", script, "sh", cmd)
	}
	c.Dir = m.opt.WS.Root
	out := &capture{}
	c.Stdout = io.MultiWriter(os.Stdout, out)
	c.Stderr = io.MultiWriter(os.Stderr, out)
	m.status = "running your command"
	return tea.ExecProcess(c, func(err error) tea.Msg {
		code := 0
		if c.ProcessState != nil {
			code = c.ProcessState.ExitCode()
		}
		if _, ok := err.(*exec.ExitError); ok {
			err = nil // a non-zero exit is reported by code
		}
		return userCmdDoneMsg{cmd: cmd, out: cleanOutput(out.buf.String()), code: code, err: err, suggest: s}
	})
}

// cleanOutput drops the "$ cmd" header and the "press enter" footer the
// wrapper prints.
func cleanOutput(s string) string {
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && strings.Contains(lines[0], "\033[33m$ ") {
		lines = lines[1:]
	}
	if n := len(lines); n > 0 && strings.Contains(lines[n-1], "Press enter to return to coder") {
		lines = lines[:n-1]
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// userCmdDone records the command in the transcript and gives its result
// to the coder: as the answer to its suggestion, or as context for the
// next task.
func (m *Model) userCmdDone(msg userCmdDoneMsg) tea.Cmd {
	result, bad := "ok", false
	if msg.err != nil {
		result, bad = "could not run: "+msg.err.Error(), true
	} else if msg.code != 0 {
		result, bad = "exit "+itoa(msg.code), true
	}
	m.addItem(item{kind: itStep, role: "you", text: "run " + msg.cmd, tool: "user-run", full: msg.cmd,
		detail: msg.out, result: result, resultBad: bad})
	if msg.suggest != nil {
		msg.suggest.Reply <- agent.SuggestResult{Ran: msg.err == nil, Command: msg.cmd, Code: msg.code, Output: msg.out}
		m.setState(stThinking)
	} else if m.ag != nil && msg.err == nil {
		m.ag.NoteUserCommand(msg.cmd, msg.code, msg.out)
		if m.running {
			m.addItem(item{kind: itInfo, text: "the output will be shared with coder in your next message"})
		} else {
			// Like a message from the user: coder reads the output and
			// answers (what it shows, and what to fix if it failed).
			m.layout()
			return m.runTask(agent.ReviewCommandTask(msg.cmd, msg.code), nil)
		}
	}
	if !m.running {
		m.setState(stIdle)
	}
	m.layout()
	return nil
}

func itoa(n int) string {
	if n < 0 {
		return "-" + itoa(-n)
	}
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

// ---- suggestions ------------------------------------------------------

func (m *Model) openSuggest(e *agent.EvSuggest) {
	m.suggest = e
	m.setState(stWaiting)
	m.layout()
}

// suggestKey handles keys while a suggestion is shown.
func (m *Model) suggestKey(k tea.KeyMsg) tea.Cmd {
	s := m.suggest
	switch k.String() {
	case "enter", "y":
		m.suggest = nil
		m.layout()
		return m.runUserCommand(s.Command, s)
	case "e":
		// Edit first: the command goes into the input; running it (enter)
		// answers the suggestion.
		m.pendingSuggest, m.suggest = s, nil
		m.input.SetValue("!" + s.Command)
		m.input.CursorEnd()
		m.layout()
	case "esc", "n":
		s.Reply <- agent.SuggestResult{}
		m.addItem(item{kind: itInfo, text: "skipped the suggested command: " + s.Command})
		m.suggest = nil
		m.setState(stThinking)
		m.layout()
	}
	return nil
}

func (m *Model) viewSuggest() string {
	s := m.suggest
	w := m.width - 6
	var b strings.Builder
	b.WriteString(sYellow.Bold(true).Render("coder suggests running this in your terminal") + "\n")
	b.WriteString(sYellow.Bold(true).Width(w).Render("$ "+s.Command) + "\n")
	if strings.TrimSpace(s.Why) != "" {
		b.WriteString(sDim.Width(w).Render(s.Why) + "\n")
	}
	b.WriteString(sDim.Render("It runs outside the sandbox with your permissions; its output goes back to coder.") + "\n\n")
	b.WriteString(button("enter", "Run it", cGreen) + "   " + button("e", "Edit first", cAccent) + "   " + button("esc", "Skip", cMuted))
	return m.box(b.String(), cAmber)
}
