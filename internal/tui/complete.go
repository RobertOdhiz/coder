package tui

import (
	"github.com/charmbracelet/lipgloss"
	"path"
	"sort"
	"strings"
)

// commands is the single list behind /help, the completion menu and the
// command dispatcher.
var commands = []struct{ name, desc string }{
	{"/help", "shortcuts and commands"},
	{"/new", "start fresh (forget the previous task)"},
	{"/undo", "undo the last change"},
	{"/diff", "show the last change"},
	{"/changes", "show or hide the side panel"},
	{"/model", "switch model"},
	{"/verbose", "show or hide details"},
	{"/jobs", "background jobs and their progress files"},
	{"/memory", "show project notes"},
	{"/config", "where the config file is"},
	{"/clear", "clear the screen"},
	{"/quit", "quit"},
}

type suggestion struct {
	text string // what is inserted
	desc string
}

const maxSuggestions = 8

// completionWord returns the word being completed (the input's last word)
// and where it starts.
func completionWord(v string) (string, int) {
	i := strings.LastIndexAny(v, " \n\t") + 1
	return v[i:], i
}

// suggestions lists completions for the current input: commands when it
// starts with "/", project files after "@".
func (m *Model) suggestions() []suggestion {
	if m.menuOff || m.approval != nil || m.focusSide {
		return nil
	}
	v := m.input.Value()
	if strings.HasPrefix(v, "/") && !strings.ContainsAny(v, " \n") {
		var out []suggestion
		for _, c := range commands {
			if strings.HasPrefix(c.name, v) && c.name != v {
				out = append(out, suggestion{c.name, c.desc})
			}
		}
		return out
	}
	word, _ := completionWord(v)
	if !strings.HasPrefix(word, "@") {
		return nil
	}
	return matchFiles(m.files, word[1:])
}

// matchFiles ranks files for a partial path: base-name prefix, then path
// prefix, then substring.
func matchFiles(files []string, q string) []suggestion {
	lq := strings.ToLower(q)
	type hit struct {
		f     string
		score int
	}
	var hits []hit
	for _, f := range files {
		lf := strings.ToLower(f)
		base := path.Base(lf)
		score := 0
		switch {
		case lq == "":
			score = 1
		case strings.HasPrefix(base, lq):
			score = 4
		case strings.HasPrefix(lf, lq):
			score = 3
		case strings.Contains(lf, lq):
			score = 2
		}
		if score > 0 && lf != lq {
			hits = append(hits, hit{f, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return len(hits[i].f) < len(hits[j].f)
	})
	var out []suggestion
	for _, h := range hits {
		if len(out) == maxSuggestions {
			break
		}
		out = append(out, suggestion{"@" + h.f, ""})
	}
	return out
}

// complete replaces the word being completed with s.
func (m *Model) complete(s suggestion) {
	v := m.input.Value()
	_, start := completionWord(v)
	if strings.HasPrefix(s.text, "/") {
		start = 0
	}
	m.input.SetValue(v[:start] + s.text + " ")
	m.input.CursorEnd()
	m.menuIdx = 0
}

func (m *Model) viewMenu(sugg []suggestion) string {
	w := min(70, m.width-6)
	nameW := 0
	for _, s := range sugg {
		nameW = max(nameW, len(s.text))
	}
	var lines []string
	for i, s := range sugg {
		name := pad(s.text, nameW+3)
		if i == m.menuIdx {
			row := sSelMark.Render("› ") + sSel.Render(name) + sSel.Render(s.desc)
			lines = append(lines, row+sSel.Render(strings.Repeat(" ", max(0, w-lipgloss.Width(row)))))
			continue
		}
		lines = append(lines, "  "+sText.Render(name)+sDim.Render(s.desc))
	}
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cFaint).
		Padding(0, 1).MarginLeft(1).Render(strings.Join(lines, "\n"))
}
