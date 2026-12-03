package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/RobertOdhiz/coder/internal/agent"
	"github.com/RobertOdhiz/coder/internal/config"
)

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		return m, nil
	case tickMsg:
		if !m.running {
			if mem, err := readMem(); err == nil {
				m.mem = mem
			}
		}
		m.watchJobs()
		return m, tick()
	case spinner_tick:
		if m.running {
			var cmd tea.Cmd
			m.spin, cmd = m.spin.Update(msg)
			return m, cmd
		}
		return m, nil
	case agentEventMsg:
		return m, m.handleAgent(msg.ev)
	case tea.KeyMsg:
		return m, m.handleKey(msg)
	case tea.MouseMsg:
		return m, m.handleMouse(msg)
	case userCmdDoneMsg:
		return m, m.userCmdDone(msg)
	}
	if m.screen == scrMain {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *Model) handleKey(k tea.KeyMsg) tea.Cmd {
	switch m.screen {
	case scrAccess:
		switch k.String() {
		case "y", "Y", "enter":
			if err := config.Trust(m.opt.WS.Root); err != nil {
				m.addItem(item{kind: itError, text: "could not remember folder access: " + err.Error()})
			}
			m.opt.Trusted = true
			if m.opt.Config.Model == "" || !m.modelInstalled(m.opt.Config.Model) {
				m.screen = scrModel
				return nil
			}
			if m.opt.Resume != nil {
				m.screen = scrResume
				return nil
			}
			m.screen = scrMain
			m.layout()
			return m.startSession(nil)
		case "n", "N", "q", "esc", "ctrl+c":
			return tea.Quit
		}
		return nil

	case scrModel:
		n := len(m.opt.Models)
		switch k.String() {
		case "up", "k":
			m.pickIdx = (m.pickIdx - 1 + n) % n
		case "down", "j":
			m.pickIdx = (m.pickIdx + 1) % n
		case "enter":
			return m.selectModel(m.opt.Models[m.pickIdx].Name)
		case "esc":
			if m.ag != nil {
				m.screen = scrMain
			}
		case "ctrl+c", "q":
			if m.ag == nil {
				return tea.Quit
			}
			m.screen = scrMain
		}
		return nil

	case scrResume:
		switch k.String() {
		case "r", "R", "enter":
			st := m.opt.Resume
			m.opt.Resume = nil
			m.screen = scrMain
			m.layout()
			return m.startSession(st)
		case "n", "N":
			m.opt.Resume = nil
			m.screen = scrMain
			m.layout()
			return m.startSession(nil)
		case "ctrl+c", "q", "esc":
			return tea.Quit
		}
		return nil
	}

	// ---- main screen ----
	key := k.String()
	if key == "f2" {
		m.selectText = !m.selectText
		if m.selectText {
			return tea.DisableMouse
		}
		return tea.EnableMouseCellMotion
	}

	if key != "ctrl+c" {
		m.quitArmed = false
	}

	if m.showHelp {
		m.showHelp = false
		return nil
	}

	if m.suggest != nil && key != "ctrl+c" {
		return m.suggestKey(k)
	}

	if m.question != nil && key != "ctrl+c" {
		cmd, _ := m.questionKey(k)
		return cmd
	}

	if m.approval != nil {
		var d agent.Decision
		switch key {
		case "y", "Y", "enter":
			d = agent.Allow
		case "a", "A":
			d = agent.AllowAlways
		case "n", "N", "esc":
			d = agent.Deny
		case "ctrl+c":
			m.interrupt()
			return nil
		default:
			var cmd tea.Cmd
			m.approvalView, cmd = m.approvalView.Update(k)
			return cmd
		}
		m.approval.Reply <- d
		m.approval = nil
		m.setState(stThinking)
		m.layout()
		return nil
	}

	if m.diffOpen {
		switch key {
		case "esc", "q", "ctrl+d":
			m.diffOpen = false
		case "left", "h", "p":
			if m.diffIdx > 0 {
				m.openDiff(m.diffIdx - 1)
			}
		case "right", "l", "n":
			if m.diffIdx < len(m.fileChanges)-1 {
				m.openDiff(m.diffIdx + 1)
			}
		case "ctrl+c":
			m.diffOpen = false
		default:
			var cmd tea.Cmd
			m.diffView, cmd = m.diffView.Update(k)
			return cmd
		}
		return nil
	}

	// Completion menu keys take precedence over history and submit.
	if sugg := m.suggestions(); len(sugg) > 0 {
		m.menuIdx = min(m.menuIdx, len(sugg)-1)
		switch key {
		case "tab":
			m.complete(sugg[m.menuIdx])
			m.layout()
			return nil
		case "up":
			m.menuIdx = (m.menuIdx - 1 + len(sugg)) % len(sugg)
			return nil
		case "down":
			m.menuIdx = (m.menuIdx + 1) % len(sugg)
			return nil
		case "enter":
			s := sugg[m.menuIdx]
			m.complete(s)
			if strings.HasPrefix(s.text, "/") {
				return m.submit()
			}
			m.layout()
			return nil
		}
	}

	switch key {
	case "ctrl+c":
		if m.running {
			m.interrupt()
			return nil
		}
		if m.input.Value() != "" {
			m.input.Reset()
			return nil
		}
		if m.quitArmed {
			return tea.Quit
		}
		m.quitArmed = true
		return nil
	case "esc":
		if len(m.suggestions()) > 0 {
			m.menuOff = true
			m.layout()
			return nil
		}
		if m.question != nil {
			m.question.Reply <- ""
			m.addItem(item{kind: itInfo, text: "skipped"})
			m.question = nil
			m.setState(stThinking)
			m.layout()
		} else if m.running {
			m.interrupt()
		} else if m.focusSide || m.focusChat {
			m.setFocus(focusInput)
		}
		return nil
	case "f1":
		m.showHelp = true
		return nil
	case "ctrl+b":
		m.showSide = !m.showSide
		if !m.showSide && m.focusSide {
			m.setFocus(focusInput)
		}
		m.layout()
		return nil
	case "tab":
		// input -> transcript -> changed files -> input
		switch {
		case m.focusChat && m.showSide && m.sideWidth() > 0 && len(m.fileChanges) > 0:
			m.setFocus(focusSidePanel)
		case m.focusChat || m.focusSide:
			m.setFocus(focusInput)
		case len(m.items) > 0:
			m.setFocus(focusTranscript)
		}
		return nil
	case "ctrl+d":
		i := len(m.fileChanges) - 1
		if m.focusSide {
			i = m.sideIdx
		}
		m.openDiff(i)
		return nil
	case "ctrl+o":
		m.verbose = !m.verbose
		m.refreshChat()
		return nil
	case "ctrl+t":
		m.showThinking = !m.showThinking
		m.refreshChat()
		return nil
	case "ctrl+g":
		if m.running && m.st == stRunning && m.ag != nil {
			m.ag.Detach()
			m.status = "moving to the background"
		}
		return nil
	case "ctrl+z":
		m.undoLast()
		return nil
	case "ctrl+l":
		m.items = nil
		m.refreshChat()
		return nil
	case "pgup", "shift+up":
		m.chat.HalfPageUp()
		return nil
	case "pgdown", "shift+down":
		m.chat.HalfPageDown()
		return nil
	case "home", "ctrl+home":
		if key == "ctrl+home" || m.focusSide || m.focusChat || m.input.Value() == "" {
			m.chat.GotoTop()
			return nil
		}
	case "end", "ctrl+end":
		if key == "ctrl+end" || m.focusSide || m.focusChat || m.input.Value() == "" || !m.chat.AtBottom() {
			m.chat.GotoBottom()
			return nil
		}
	}

	if m.focusChat {
		switch key {
		case "up", "k":
			m.moveSel(-1)
		case "down", "j":
			m.moveSel(1)
		case "enter", " ", "space", "right", "left", "l", "h":
			if m.chatSel >= 0 && m.chatSel < len(m.items) && expandable(m.items[m.chatSel]) {
				m.items[m.chatSel].expanded = !m.items[m.chatSel].expanded
				m.refreshChat()
				m.scrollToSel()
			}
		}
		return nil
	}

	if m.focusSide {
		switch key {
		case "up", "k":
			if m.sideIdx > 0 {
				m.sideIdx--
			}
		case "down", "j":
			if m.sideIdx < len(m.fileChanges)-1 {
				m.sideIdx++
			}
		case "enter", "d":
			m.openDiff(m.sideIdx)
		case "u":
			m.undoLast()
		}
		return nil
	}

	switch key {
	case "enter":
		return m.submit()
	case "?":
		if m.input.Value() == "" {
			m.showHelp = true
			return nil
		}
	case "up":
		if m.input.Line() == 0 && len(m.history) > 0 {
			if m.histIdx == -1 {
				m.histIdx = len(m.history)
			}
			if m.histIdx > 0 {
				m.histIdx--
				m.input.SetValue(m.history[m.histIdx])
			}
			return nil
		}
	case "down":
		if m.histIdx >= 0 && m.input.Line() == m.input.LineCount()-1 {
			m.histIdx++
			if m.histIdx >= len(m.history) {
				m.histIdx = -1
				m.input.Reset()
			} else {
				m.input.SetValue(m.history[m.histIdx])
			}
			return nil
		}
	}
	before := m.input.Value()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(k)
	if m.input.Value() != before {
		// A new word re-opens a dismissed menu; the menu's height can
		// change the layout.
		if w, _ := completionWord(m.input.Value()); w == "" || strings.HasSuffix(before, " ") {
			m.menuOff = false
		}
		m.menuIdx = 0
		m.layout()
	}
	return cmd
}

type focusArea int

const (
	focusInput focusArea = iota
	focusTranscript
	focusSidePanel
)

// setFocus moves keyboard focus between the input, the transcript and
// the changed-files panel.
func (m *Model) setFocus(f focusArea) {
	m.focusChat, m.focusSide = f == focusTranscript, f == focusSidePanel
	if f == focusInput {
		m.input.Focus()
	} else {
		m.input.Blur()
	}
	if f == focusTranscript && (m.chatSel < 0 || m.chatSel >= len(m.items) || !selectable(m.items[m.chatSel])) {
		m.chatSel = len(m.items)
		m.moveSel(-1) // the latest row
	}
	m.refreshChat()
}

func (m *Model) setFocusSide(on bool) {
	if on {
		m.setFocus(focusSidePanel)
	} else {
		m.setFocus(focusInput)
	}
}

// selectable rows are the ones a person may want to open.
func selectable(it item) bool { return expandable(it) }

// moveSel steps the transcript selection to the next selectable row.
func (m *Model) moveSel(d int) {
	for i := m.chatSel + d; i >= 0 && i < len(m.items); i += d {
		if selectable(m.items[i]) {
			m.chatSel = i
			break
		}
	}
	m.refreshChat()
	m.scrollToSel()
}

// scrollToSel keeps the selected row on screen.
func (m *Model) scrollToSel() {
	first, last := -1, -1
	for ln, idx := range m.lineMap {
		if idx == m.chatSel {
			if first < 0 {
				first = ln
			}
			last = ln
		}
	}
	if first < 0 {
		return
	}
	if first < m.chat.YOffset {
		m.chat.SetYOffset(first)
	} else if last >= m.chat.YOffset+m.chat.Height {
		m.chat.SetYOffset(max(first, last-m.chat.Height+1))
	}
}

// handleMouse: the wheel scrolls the transcript; a click on a row
// expands or collapses it; a click on a changed file opens its diff.
func (m *Model) handleMouse(e tea.MouseMsg) tea.Cmd {
	if m.selectText {
		return nil
	}
	if m.screen != scrMain || m.diffOpen {
		if m.diffOpen && (e.Button == tea.MouseButtonWheelUp || e.Button == tea.MouseButtonWheelDown) {
			var cmd tea.Cmd
			m.diffView, cmd = m.diffView.Update(e)
			return cmd
		}
		return nil
	}
	switch e.Button {
	case tea.MouseButtonWheelUp, tea.MouseButtonWheelDown:
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(e)
		return cmd
	case tea.MouseButtonLeft:
		if e.Action != tea.MouseActionPress {
			return nil
		}
	default:
		return nil
	}
	y := e.Y - 2 // header and rule
	if y < 0 || y >= m.chat.Height {
		return nil
	}
	if e.X >= m.chat.Width { // side panel
		if fi, ok := m.sideRows[y]; ok {
			m.sideIdx = fi
			m.openDiff(fi)
		}
		return nil
	}
	ln := m.chat.YOffset + y
	if ln >= len(m.lineMap) {
		return nil
	}
	idx := m.lineMap[ln]
	if idx < 0 || idx >= len(m.items) || !expandable(m.items[idx]) {
		return nil
	}
	m.items[idx].expanded = !m.items[idx].expanded
	m.chatSel = idx
	m.refreshChat()
	return nil
}

// layout recomputes component sizes for the current window.
func (m *Model) layout() {
	if m.width == 0 {
		return
	}
	m.input.SetWidth(m.width - 4) // rounded border and padding
	if m.approval != nil {
		m.approvalView.Width = m.width - 4
		m.approvalView.Height = min(countLines(m.approval.Detail), max(4, m.height/2-8))
	}
	if m.diffOpen {
		m.diffView.Width, m.diffView.Height = m.width, max(3, m.height-4)
	}
	h := max(3, m.bodyHeight())
	if m.chat.Width == 0 {
		m.chat = viewport.New(m.chatWidth(), h)
	}
	m.chat.Width, m.chat.Height = m.chatWidth(), h
	m.refreshChat()
}

func (m *Model) sideWidth() int {
	// The panel appears once there is something to show.
	if !m.showSide || m.width < 90 || (len(m.plan) == 0 && len(m.fileChanges) == 0 && len(m.jobs) == 0) {
		return 0
	}
	return min(42, m.width/3)
}

func (m *Model) chatWidth() int { return max(20, m.width-m.sideWidth()) }

// bodyHeight is what is left for the transcript after the header (two
// lines) and the bottom area, measured from its actual rendering.
func (m *Model) bodyHeight() int { return m.height - 2 - lipgloss.Height(m.viewBottom()) }
