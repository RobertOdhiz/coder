package tui

// The question panel: when the coder needs a decision it offers options
// (its recommendation first, each with a reason) plus a row to type your
// own answer. Single or multiple choice; you review the answer before it
// is sent.

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/RobertOdhiz/coder/internal/agent"
)

type questionUI struct {
	cur    int          // cursor row; len(options) is the "type your own" row
	picked map[int]bool // chosen options
	review bool         // showing the answer before sending it
	typed  string       // custom answer, once entered
}

func (m *Model) openQuestion(e *agent.EvQuestion) {
	m.question = e
	m.q = questionUI{picked: map[int]bool{}}
	if len(e.Options) == 0 {
		m.q.cur = 0 // free text: the typing row is the only row
	}
	m.input.Reset()
	m.input.Focus()
}

func (m *Model) customRow() int { return len(m.question.Options) }

// answerText is what the coder receives.
func (m *Model) answerText() string {
	if m.q.typed != "" {
		return m.q.typed
	}
	var labels []string
	for i, o := range m.question.Options {
		if m.q.picked[i] {
			labels = append(labels, o.Label)
		}
	}
	if len(labels) == 0 {
		return ""
	}
	return "I choose: " + strings.Join(labels, "; ")
}

// questionKey handles keys while a question is open. It returns true if
// the key was used.
func (m *Model) questionKey(k tea.KeyMsg) (tea.Cmd, bool) {
	key := k.String()
	q := &m.q
	if q.review {
		switch key {
		case "enter":
			ans := m.answerText()
			m.question.Reply <- ans
			m.addItem(item{kind: itUser, text: "↳ " + ans})
			m.question = nil
			m.setState(stThinking)
			m.layout()
		case "esc", "e", "backspace", "left":
			q.review = false
			if q.typed != "" {
				m.input.SetValue(q.typed)
				q.typed = ""
			}
			m.layout()
		}
		return nil, true
	}
	opts := m.question.Options
	onCustom := q.cur == m.customRow()
	switch key {
	case "esc":
		m.question.Reply <- ""
		m.addItem(item{kind: itInfo, text: "question skipped"})
		m.question = nil
		m.setState(stThinking)
		m.layout()
		return nil, true
	case "up":
		if q.cur > 0 {
			q.cur--
		}
		return nil, true
	case "down", "tab":
		if q.cur < m.customRow() {
			q.cur++
		}
		return nil, true
	case " ":
		if !onCustom {
			m.toggle(q.cur)
			return nil, true
		}
	case "enter":
		if onCustom {
			if t := strings.TrimSpace(m.input.Value()); t != "" {
				q.typed = t
				q.picked = map[int]bool{}
				m.input.Reset()
				q.review = true
				m.layout()
			}
			return nil, true
		}
		if !m.question.Multi || len(q.picked) == 0 {
			if !m.question.Multi {
				q.picked = map[int]bool{}
			}
			q.picked[q.cur] = true
		}
		q.review = true
		m.layout()
		return nil, true
	}
	if len(opts) > 0 && !onCustom && len(k.Runes) > 0 && key != " " {
		q.cur = m.customRow() // typing goes to "your own answer"
	}
	if q.cur == m.customRow() {
		before := m.input.Value()
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(k)
		if m.input.Value() != before {
			m.layout()
		}
		return cmd, true
	}
	return nil, true
}

func (m *Model) toggle(i int) {
	if !m.question.Multi {
		m.q.picked = map[int]bool{i: true}
		return
	}
	if m.q.picked[i] {
		delete(m.q.picked, i)
	} else {
		m.q.picked[i] = true
	}
}

var (
	sRecBadge = lipgloss.NewStyle().Background(cGreen).Foreground(cOnPill).Bold(true).Padding(0, 1)
	sOrangeB  = lipgloss.NewStyle().Foreground(cOrange).Bold(true)
)

func (m *Model) viewQuestion() string {
	e := m.question
	w := m.width - 6
	var b strings.Builder
	kind := "your answer"
	switch {
	case len(e.Options) > 0 && e.Multi:
		kind = "choose any"
	case len(e.Options) > 0:
		kind = "choose one"
	}
	b.WriteString(sOrangeB.Render("coder needs a decision") + "  " + sDim.Render(kind) + "\n")
	b.WriteString(sBold.Width(w).Render(e.Text) + "\n\n")

	if m.q.review {
		b.WriteString(sSection.Render("YOUR ANSWER") + "\n")
		if m.q.typed != "" {
			b.WriteString(sCyan.Width(w).Render("✎ "+m.q.typed) + "\n")
		} else {
			for i, o := range e.Options {
				if m.q.picked[i] {
					b.WriteString(sGreen.Render("✓ ") + sText.Render(o.Label) + "\n")
				}
			}
		}
		b.WriteString("\n" + button("enter", "Submit", cGreen) + "   " + button("esc", "Change", cMuted))
		return m.box(b.String(), cOrange)
	}

	for i, o := range e.Options {
		mark := "○"
		if e.Multi {
			mark = "□"
		}
		if m.q.picked[i] {
			mark = "●"
			if e.Multi {
				mark = "■"
			}
		}
		label := o.Label
		row := mark + " " + label
		if o.Recommended {
			row += "  " + sRecBadge.Render("recommended")
		}
		if i == m.q.cur {
			line := sSelMark.Render("› ") + sSel.Render(mark+" "+label)
			if o.Recommended {
				line += sSel.Render("  ") + sRecBadge.Render("recommended")
			}
			b.WriteString(line + sSel.Render(strings.Repeat(" ", max(0, w-lipgloss.Width(line)))) + "\n")
		} else {
			st := sText
			if m.q.picked[i] {
				st = sAccent
			}
			b.WriteString("  " + st.Render(row) + "\n")
		}
		if o.Why != "" {
			b.WriteString(sDim.Width(w-4).Render(indentBlock(o.Why, "    ")) + "\n")
		}
	}
	// The row for typing your own answer.
	custom := m.q.cur == m.customRow()
	prefix := "  "
	if custom {
		prefix = sSelMark.Render("› ")
	}
	if len(e.Options) > 0 {
		b.WriteString("\n")
	}
	if custom || len(e.Options) == 0 {
		b.WriteString(prefix + sCyan.Render("✎ ") + m.input.View())
	} else {
		b.WriteString(prefix + sCyan.Render("✎ Type your own answer…"))
	}
	return m.box(b.String(), cOrange)
}

func (m *Model) questionHints() []hint {
	if m.q.review {
		return []hint{{"enter", "submit"}, {"esc", "change answer"}}
	}
	if len(m.question.Options) == 0 {
		return []hint{{"enter", "review answer"}, {"esc", "skip"}}
	}
	h := []hint{{"↑↓", "move"}}
	if m.question.Multi {
		h = append(h, hint{"space", "toggle"}, hint{"enter", "review"})
	} else {
		h = append(h, hint{"enter", "choose"})
	}
	return append(h, hint{"type", "your own answer"}, hint{"esc", "skip"})
}
