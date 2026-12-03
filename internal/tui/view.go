package tui

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/lipgloss"

	"github.com/RobertOdhiz/coder/internal/sysinfo"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

type spinner_tick = spinner.TickMsg

var readMem = sysinfo.ReadMemory

func (m *Model) View() string {
	if m.width == 0 {
		return ""
	}
	switch m.screen {
	case scrAccess:
		return m.card(m.viewAccess())
	case scrModel:
		return m.card(m.viewModels())
	case scrResume:
		return m.card(m.viewResume())
	}
	if m.diffOpen {
		return m.viewDiff()
	}
	bottom := m.viewBottom()
	h := max(3, m.height-2-lipgloss.Height(bottom))
	var body string
	switch {
	case m.showHelp:
		body = lipgloss.Place(m.width, h, lipgloss.Center, lipgloss.Center, m.viewHelp())
	case m.sideWidth() > 0:
		body = lipgloss.JoinHorizontal(lipgloss.Top, m.chat.View(), m.viewSide(m.sideWidth(), h))
	default:
		body = m.chat.View()
	}
	return lipgloss.JoinVertical(lipgloss.Left, m.viewHeader(), body, bottom)
}

// card centres a setup screen in a rounded box.
func (m *Model) card(s string) string {
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).
		Padding(1, 3).Width(min(84, m.width-4)).Render(s)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
}

func prettyPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func rule(w int) string { return sFaint.Render(strings.Repeat("─", max(0, w))) }

// pad fills s with spaces to width w (ANSI-aware).
func pad(s string, w int) string { return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s))) }

// spread puts left and right on one line of width w.
func spread(left, right string, w int) string {
	return left + strings.Repeat(" ", max(1, w-lipgloss.Width(left)-lipgloss.Width(right))) + right
}

// ---- header -----------------------------------------------------------

func (m *Model) viewHeader() string {
	info := m.opt.Config.Model
	if m.budget.NumCtx > 0 {
		info += " · " + ctxfmt(m.budget.NumCtx) + " ctx"
	}
	ver := versionLabel(m.opt.Version)
	pill := m.shownState().pill()
	room := m.width - lipgloss.Width(pill) - len(info) - len(ver) - 17
	left := " " + sAccentB.Render("◆ coder") + " " + sDim.Render(ver) + "  " + sText.Render(truncLeft(prettyPath(m.opt.WS.Root), room)) + "  " + sDim.Render(info)
	return spread(left, pill+" ", m.width) + "\n" + rule(m.width)
}

// shownState is the state for the header badge: "Typing" while the user
// writes and the assistant is idle.
func (m *Model) shownState() state {
	if !m.st.busy() && m.st != stWaiting && strings.TrimSpace(m.input.Value()) != "" {
		if m.shellMode() {
			return stShell
		}
		return stTyping
	}
	return m.st
}

// ---- bottom: live line, menu, input or prompt, shortcuts ---------------

func (m *Model) viewBottom() string {
	var parts []string
	parts = append(parts, m.viewLive())
	if sugg := m.suggestions(); len(sugg) > 0 {
		parts = append(parts, m.viewMenu(sugg))
	}
	switch {
	case m.approval != nil:
		parts = append(parts, m.viewApproval())
	case m.suggest != nil:
		parts = append(parts, m.viewSuggest())
	case m.question != nil:
		parts = append(parts, m.viewQuestion())
	default:
		m.applyInputStyle()
		parts = append(parts, m.box(m.input.View(), m.inputBorder()))
	}
	parts = append(parts, m.viewShortcuts())
	return strings.Join(parts, "\n")
}

func (m *Model) box(s string, c lipgloss.TerminalColor) string {
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(c).
		Padding(0, 1).Width(m.width - 2).Render(s)
}

func (m *Model) inputBorder() lipgloss.TerminalColor {
	switch {
	case m.shellMode():
		return cAmber
	case m.focusSide:
		return cFaint
	case m.st.busy():
		return stateInfo[m.st].color
	}
	return cAccent
}

// viewLive is the one-line activity indicator above the input: what the
// assistant is doing, its live reasoning, and progress counters.
func (m *Model) viewLive() string {
	scroll := m.scrollNote()
	if !m.st.busy() && m.st != stWaiting {
		if m.quitArmed {
			return " " + sYellow.Render("press ctrl+c again to quit")
		}
		return scroll
	}
	if scroll != "" && !m.focusChat {
		return scroll // while reading back, say how to return; the badge still shows the state
	}
	label := m.st.style().Bold(true).Render(stateInfo[m.st].label)
	detail := m.status
	if strings.HasSuffix(detail, "thinking") || strings.HasSuffix(detail, "checking") || detail == "starting" {
		detail = "" // the label already says it
	}
	if m.live != "" && (m.st == stThinking || m.st == stWriting || m.st == stExploring) {
		detail = m.live
	}
	var right []string
	if _, done, n := m.planProgress(); n > 0 {
		right = append(right, fmt.Sprintf("plan %d/%d", done, n))
	}
	if m.stepTok > 0 {
		right = append(right, fmt.Sprintf("%d tok", m.stepTok))
	}
	if len(m.queue) > 0 {
		right = append(right, fmt.Sprintf("%d queued", len(m.queue)))
	}
	right = append(right, time.Since(m.started).Round(time.Second).String())
	r := sDim.Render(strings.Join(right, " · ")) + " "
	icon := m.spin.View()
	if m.st == stWaiting {
		icon = m.st.style().Render("●") // nothing is running; it is your turn
	}
	left := " " + icon + " " + label
	room := m.width - lipgloss.Width(left) - lipgloss.Width(r) - 4
	if detail != "" && room > 10 {
		left += "  " + sThought.Render(truncRight(oneLineUI(detail, 400), room))
	}
	return spread(left, r, m.width)
}

// scrollNote tells the reader they are scrolled back in the
// conversation, how much is below, and how to get back.
func (m *Model) scrollNote() string {
	if m.chat.Height == 0 || m.chat.AtBottom() {
		return ""
	}
	below := m.chat.TotalLineCount() - (m.chat.YOffset + m.chat.Height)
	if below <= 0 {
		return ""
	}
	return " " + sAccentB.Render("↑ scrolled up") + sDim.Render(fmt.Sprintf(" · %d lines below · ", below)) +
		sKey.Render("end") + sDim.Render(" or ") + sKey.Render("pgdn") + sDim.Render(" to go back down · wheel or ") +
		sKey.Render("pgup") + sDim.Render(" to read further back")
}

type hint struct{ key, label string }

func (m *Model) hints() []hint {
	switch {
	case m.approval != nil:
		return []hint{{"y", "allow"}, {"a", "always"}, {"n", "deny"}, {"↑↓", "scroll"}}
	case m.suggest != nil:
		return []hint{{"enter", "run it in your terminal"}, {"e", "edit first"}, {"esc", "skip"}}
	case m.shellMode():
		return []hint{{"enter", "run in your terminal (outside the sandbox)"}, {"!", "output is shared with coder"}}
	case m.question != nil:
		return m.questionHints()
	case len(m.suggestions()) > 0:
		return []hint{{"tab", "complete"}, {"↑↓", "select"}, {"enter", "choose"}, {"esc", "close"}}
	case m.focusChat:
		return []hint{{"↑↓", "select step"}, {"enter", "expand / collapse"}, {"tab", "changed files"}, {"esc", "back to input"}}
	case m.focusSide:
		return []hint{{"↑↓", "select"}, {"enter", "diff"}, {"u", "undo"}, {"tab", "back"}}
	case m.st == stRunning:
		return []hint{{"ctrl+g", "run in background"}, {"esc", "stop"}, {"enter", "queue"}, {"ctrl+t", "thinking"}, {"?", "help"}}
	case m.st.busy():
		return []hint{{"esc", "stop"}, {"enter", "queue"}, {"ctrl+t", "thinking"}, {"ctrl+o", "details"}, {"ctrl+d", "diff"}, {"?", "help"}}
	}
	h := []hint{{"enter", "send"}, {"@", "file"}, {"/", "commands"}}
	if len(m.items) > 0 {
		h = append(h, hint{"tab", "browse steps"})
	}
	if len(m.fileChanges) > 0 {
		h = append(h, hint{"ctrl+d", "diff"}, hint{"ctrl+z", "undo"})
	}
	return append(h, hint{"ctrl+t", "thinking"}, hint{"ctrl+o", "details"}, hint{"?", "help"})
}

func (m *Model) toggleLabel(on bool, what string) string {
	if on {
		return "hide " + what
	}
	return "show " + what
}

func (m *Model) selectionHint() string {
	if m.selectText {
		return "restore mouse controls"
	}
	return "select text"
}

func (m *Model) viewShortcuts() string {
	// Shortcuts come first; counters only take whatever room is left.
	left := " "
	for _, h := range append([]hint{{"f2", m.selectionHint()}}, m.hints()...) {
		label := sDim.Render(h.label)
		if (h.key == "ctrl+t" && m.showThinking) || (h.key == "ctrl+o" && m.verbose) {
			label = sAccent.Render(h.label + " ✓") // toggled on
		}
		part := sKey.Render(h.key) + " " + label
		if lipgloss.Width(left)+lipgloss.Width(part)+4 > m.width {
			break
		}
		if left != " " {
			left += sFaint.Render(" · ")
		}
		left += part
	}
	var right []string
	if m.usage.NumCtx > 0 {
		right = append(right, fmt.Sprintf("%s/%s ctx", kfmt(m.usage.PromptTokens), ctxfmt(m.usage.NumCtx)))
	}
	if m.mem.Total > 0 {
		right = append(right, fmt.Sprintf("%.1fG free", sysinfo.GiB(m.mem.Available)))
	}
	for len(right) > 0 {
		r := sDim.Render(strings.Join(right, " · ")) + " "
		if lipgloss.Width(left)+lipgloss.Width(r)+2 <= m.width {
			return spread(left, r, m.width)
		}
		right = right[:len(right)-1]
	}
	return left
}

// ---- transcript -------------------------------------------------------

// refreshChat re-renders the transcript, keeping the scroll pinned to the
// bottom if the user was already there.
func (m *Model) refreshChat() {
	if m.chat.Width == 0 {
		return
	}
	atBottom := m.chat.AtBottom() || m.chat.TotalLineCount() <= m.chat.Height
	w := m.chat.Width - 2
	var sb strings.Builder
	m.lineMap = m.lineMap[:0]
	add := func(s string, idx int) {
		sb.WriteString(s)
		for n := strings.Count(s, "\n"); n > 0; n-- {
			m.lineMap = append(m.lineMap, idx)
		}
	}
	if !m.hasUserItems() {
		add(m.viewHome(w), -1)
	} else {
		add(m.viewBanner(w), -1)
	}
	for i, it := range m.items {
		if r := m.renderItem(i, it, w); r != "" {
			add(r+"\n", i)
		}
	}
	m.chat.SetContent(sb.String())
	if atBottom {
		m.chat.GotoBottom()
	}
}

// viewBanner heads the transcript once a conversation has started: coder's
// mark with its version, the model and the project folder.
func (m *Model) viewBanner(w int) string {
	info := m.opt.Config.Model
	if m.budget.NumCtx > 0 {
		info += " · " + ctxfmt(m.budget.NumCtx) + " context"
	}
	root := ""
	if m.opt.WS != nil {
		root = prettyPath(m.opt.WS.Root)
	}
	logo := []string{"▗▄▄▄▖", "▐◆ ◆▌", "▝▀▀▀▘"}
	text := []string{
		sAccentB.Render("coder") + " " + sDim.Render(versionLabel(m.opt.Version)),
		sText.Render(truncRight(info, max(10, w-12))),
		sDim.Render(truncLeft(root, max(10, w-12))),
	}
	var sb strings.Builder
	sb.WriteString("\n")
	for i := range logo {
		sb.WriteString(" " + sAccent.Render(logo[i]) + "   " + text[i] + "\n")
	}
	return sb.String()
}

// versionLabel shows release versions as "v1.2.3" and dev builds as-is.
func versionLabel(v string) string {
	if v == "" {
		return "dev"
	}
	if v[0] >= '0' && v[0] <= '9' {
		return "v" + v
	}
	return v
}

func (m *Model) hasUserItems() bool {
	for _, it := range m.items {
		if it.kind == itUser {
			return true
		}
	}
	return false
}

func (m *Model) welcome() string {
	info := m.opt.Config.Model
	if m.budget.NumCtx > 0 {
		info += fmt.Sprintf(" · %s context · %d threads", ctxfmt(m.budget.NumCtx), m.budget.NumThread)
	}
	var sb strings.Builder
	sb.WriteString("\n  " + sAccentB.Render("◆ coder") + " " + sDim.Render(m.opt.Version) + "\n")
	sb.WriteString("  " + sDim.Render(info) + "\n\n")
	sb.WriteString("  " + sText.Render("Describe a change or ask about the code. For example:") + "\n")
	for _, ex := range []string{"the total in cart.py ignores quantity, fix it", "add input validation to @shop/users.py", "where is the discount applied?"} {
		sb.WriteString("    " + sAccent.Render("›") + " " + sDim.Render(ex) + "\n")
	}
	sb.WriteString("\n")
	for _, h := range [][2]string{{"@", "point at a file"}, {"/", "commands"}, {"ctrl+z", "undo any change"}, {"?", "all shortcuts"}} {
		sb.WriteString("  " + pad(sKey.Render(h[0]), 8) + sDim.Render(h[1]) + "\n")
	}
	return sb.String() + "\n"
}

const (
	colIcon = 5  // "›▸ ✓ "
	colRole = 10 // "explorer  "
	colVerb = 8  // "search  "
	colBody = colIcon + colRole + colVerb
)

// expandable reports whether a row has more to show than its summary.
func expandable(it item) bool {
	switch it.kind {
	case itStep:
		return strings.TrimSpace(it.detail) != "" || it.change != nil || strings.TrimSpace(it.thought) != "" || it.full != ""
	case itResult:
		return strings.TrimSpace(it.detail) != ""
	}
	return false
}

// lead is the two-character margin of a row: the selection marker and
// the expand/collapse chevron.
func (m *Model) lead(i int, it item) string {
	sel := " "
	if m.focusChat && i == m.chatSel {
		sel = sAccentB.Render("›")
	}
	chev := " "
	if expandable(it) {
		chev = sDim.Render("▸")
		if it.expanded || m.verbose {
			chev = sAccent.Render("▾")
		}
	}
	return sel + chev + " "
}

func (m *Model) renderItem(i int, it item, w int) string {
	switch it.kind {
	case itUser:
		bar := sAccent.Render("▌ ")
		text := lipgloss.NewStyle().Bold(true).Foreground(cText).Width(w - 3).Render(it.text)
		out := "\n " + bar + strings.ReplaceAll(text, "\n", "\n "+bar)
		if !it.when.IsZero() {
			out += "\n " + bar + sDim.Render(it.when.Format("Mon 2 Jan 15:04"))
		}
		return out + "\n"
	case itStep:
		return m.renderStep(i, it, w)
	case itResult:
		icon, st := sDim.Render("•"), sDim
		if it.isErr {
			icon, st = sRed.Render("✗"), sRed
		}
		line := m.lead(i, it) + icon + " " + pad("", colRole+colVerb-1) + st.Render(truncRight(firstLine(it.text), w-colBody))
		if (m.verbose || it.expanded) && strings.TrimSpace(it.detail) != "" {
			line += "\n" + m.gutter(clipLines(wrapText(it.detail, w-colBody-2), 12), &sDim, w)
		}
		return line
	case itChange:
		c := it.change
		return m.stepLine(m.lead(i, it), sGreen.Render("✓"), "", opWord(c.Op), c.Path, changeStats(c.Added, c.Removed), w)
	case itAnswer:
		body := renderMarkdown(it.text, w-4)
		return "\n " + sAccent.Render("◆") + "  " + strings.ReplaceAll(body, "\n", "\n    ")
	case itFooter:
		icon, st := sGreen.Render("✓"), sDim
		switch {
		case strings.HasPrefix(it.text, "failed"):
			icon, st = sRed.Render("✗"), sRed
		case strings.HasPrefix(it.text, "stopped"):
			icon = sDim.Render("■")
		}
		return "\n " + icon + " " + st.Render(truncRight(it.text, w-4))
	case itInfo:
		return "   " + sDim.Width(w-3).Render(it.text)
	case itWarn:
		return " " + sYellow.Render("▲ ") + strings.ReplaceAll(sYellow.Width(w-3).Render(it.text), "\n", "\n   ")
	case itError:
		return " " + sRed.Render("✗ ") + strings.ReplaceAll(sRed.Width(w-3).Render(it.text), "\n", "\n   ")
	}
	return it.text
}

func (m *Model) renderStep(i int, it item, w int) string {
	verb, rest, _ := strings.Cut(it.text, " ")
	verb = strings.TrimSuffix(verb, ":")
	icon := sDim.Render("•")
	var right string
	switch {
	case it.change != nil:
		icon, right = sGreen.Render("✓"), changeStats(it.change.Added, it.change.Removed)
	case it.resultBad:
		icon, right = sRed.Render("✗"), sRed.Render(truncRight(it.result, max(12, w/3)))
	case it.result != "":
		icon, right = sGreen.Render("✓"), sDim.Render(it.result)
	}
	out := m.stepLine(m.lead(i, it), icon, it.role, verb, rest, right, w)
	open := it.expanded || m.verbose
	if (m.showThinking || it.expanded) && strings.TrimSpace(it.thought) != "" {
		th := lipgloss.NewStyle().Width(w - colBody).Render(it.thought)
		out += "\n" + indentBlock(sThought.Render(th), strings.Repeat(" ", colBody))
	}
	if !open {
		return out
	}
	if it.expanded {
		return out + "\n" + m.expandedBody(it, w)
	}
	// ctrl+o: a compact preview of every row
	if it.change != nil && it.change.Diff != "" {
		out += "\n" + m.gutter(diffPreview(strings.ReplaceAll(it.change.Diff, "\t", "    "), 14), nil, w)
	} else if strings.TrimSpace(it.detail) != "" {
		out += "\n" + m.gutter(clipLines(renderStepOutput(it, w-colBody-2), 12), nil, w)
	}
	return out
}

// expandedBody is everything behind a row: the full command and its
// complete output, the whole diff of an edit, a search's results.
func (m *Model) expandedBody(it item, w int) string {
	inner := w - colBody - 2
	var parts []string
	switch it.tool {
	case "run_command", "tester-run":
		parts = append(parts, sCyan.Render(wrapText("$ "+it.full, inner)))
	case "search", "find_symbol":
		parts = append(parts, sCyan.Render(wrapText("pattern: "+it.full, inner)))
	case "explore", "ask_user":
		parts = append(parts, sCyan.Render(wrapText(it.full, inner)))
	}
	const maxLines = 400
	switch {
	case it.change != nil && it.change.Diff != "":
		parts = append(parts, colorLines(clipLines(strings.ReplaceAll(it.change.Diff, "\t", "    "), maxLines), colorDiffLine))
	case strings.TrimSpace(it.detail) != "":
		parts = append(parts, clipLines(renderStepOutput(it, inner), maxLines))
	case len(parts) == 0:
		parts = append(parts, sDim.Render("(no output)"))
	}
	return m.gutter(strings.Join(parts, "\n"), nil, w)
}

// colorDiffLine colours a diff line for the transcript (no backgrounds,
// which would clash with the gutter).
func colorDiffLine(l string) string {
	switch {
	case strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---"):
		return sDim.Render(l)
	case strings.HasPrefix(l, "@@"):
		return sCyan.Render(l)
	case strings.HasPrefix(l, "+"):
		return sGreen.Render(l)
	case strings.HasPrefix(l, "-"):
		return sRed.Render(l)
	}
	return sText.Render(l)
}

// stepLine lays out one aligned transcript row:
// icon · role · verb · target ........................ result
func (m *Model) stepLine(lead, icon, role, verb, target, right string, w int) string {
	roleCell := pad("", colRole)
	if role != "" {
		roleCell = pad(lipgloss.NewStyle().Foreground(roleColor(role)).Render(role), colRole)
	}
	left := lead + icon + " " + roleCell + pad(sDim.Render(verb), colVerb)
	room := w - lipgloss.Width(left) - lipgloss.Width(right) - 2
	left += sText.Render(truncRight(target, max(8, room)))
	if right == "" {
		return left
	}
	return spread(left, right, w)
}

// gutter indents a block under a step with a faint rule on the left,
// cutting lines at the transcript's edge.
func (m *Model) gutter(s string, st *lipgloss.Style, w int) string {
	prefix := strings.Repeat(" ", colBody-2) + sFaint.Render("│ ")
	cut := lipgloss.NewStyle().MaxWidth(w - colBody)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if st != nil {
			l = st.Render(l)
		}
		lines[i] = prefix + cut.Render(l)
	}
	return strings.Join(lines, "\n")
}

func indentBlock(s, prefix string) string {
	return prefix + strings.ReplaceAll(s, "\n", "\n"+prefix)
}

func changeStats(add, rem int) string {
	return sGreen.Render(fmt.Sprintf("+%d", add)) + " " + sRed.Render(fmt.Sprintf("−%d", rem))
}

func opWord(op workspace.Op) string {
	return map[workspace.Op]string{workspace.OpCreate: "create", workspace.OpModify: "edit", workspace.OpDelete: "delete"}[op]
}

// diffPreview keeps only changed lines and hunk headers, so an edit shows
// what changed rather than whole files.
func diffPreview(diff string, n int) string {
	var out []string
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") || l == "" {
			continue
		}
		switch l[0] {
		case '+':
			out = append(out, sGreen.Render(l))
		case '-':
			out = append(out, sRed.Render(l))
		case '@':
			out = append(out, sCyan.Render(l))
		default:
			continue
		}
		if len(out) == n {
			out = append(out, sDim.Render("… ctrl+d for the full diff"))
			break
		}
	}
	return strings.Join(out, "\n")
}

var (
	reInlineCode = regexp.MustCompile("`([^`]+)`")
	reBoldMD     = regexp.MustCompile(`\*\*([^*]+)\*\*`)
)

// renderReport handles the small subset of markdown used in report
// sections (and is the fallback if glamour fails): code fences, inline
// code, bold, headings and lists.
func renderReport(text string, w int) string {
	var out []string
	inCode := false
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			out = append(out, sCyan.Render("  "+truncRight(strings.ReplaceAll(l, "\t", "    "), w-2)))
			continue
		}
		if strings.HasPrefix(t, "#") {
			out = append(out, sBold.Render(strings.TrimSpace(strings.TrimLeft(t, "#"))))
			continue
		}
		// The coder's report sections get their own colours.
		if lbl, rest, ok := reportLabel(t); ok {
			body := lipgloss.NewStyle().Width(w - lipgloss.Width(lbl) - 1).Render(rest)
			lines := strings.Split(body, "\n")
			out = append(out, lbl+" "+styleSpans(strings.TrimRight(lines[0], " ")))
			for _, l := range lines[1:] {
				out = append(out, strings.Repeat(" ", lipgloss.Width(lbl)+1)+styleSpans(strings.TrimRight(l, " ")))
			}
			continue
		}
		// Wrap the plain text first, then style each line's spans:
		// wrapping already-styled text loses colour resets.
		for _, wl := range strings.Split(lipgloss.NewStyle().Width(w).Render(l), "\n") {
			out = append(out, styleSpans(strings.TrimRight(wl, " ")))
		}
	}
	return strings.Join(out, "\n")
}

var reportLabels = map[string]lipgloss.Style{
	"Checked":      lipgloss.NewStyle().Foreground(cGreen).Bold(true),
	"Not done":     lipgloss.NewStyle().Foreground(cAmber).Bold(true),
	"Unsure about": lipgloss.NewStyle().Foreground(cOrange).Bold(true),
	"Next":         lipgloss.NewStyle().Foreground(cAccent).Bold(true),
}

// reportLabel splits "**Not done:** text" into a styled label and text.
func reportLabel(line string) (string, string, bool) {
	for name, st := range reportLabels {
		if p := "**" + name + ":**"; strings.HasPrefix(line, p) {
			return st.Render(name + ":"), strings.TrimSpace(line[len(p):]), true
		}
	}
	return "", "", false
}

// styleSpans renders `code` in cyan, **bold** in bold and the rest as text.
func styleSpans(l string) string {
	var sb strings.Builder
	for l != "" {
		ci := reInlineCode.FindStringSubmatchIndex(l)
		bi := reBoldMD.FindStringSubmatchIndex(l)
		m, st := ci, sCyan
		if ci == nil || (bi != nil && bi[0] < ci[0]) {
			m, st = bi, sBold
		}
		if m == nil {
			sb.WriteString(sText.Render(l))
			break
		}
		sb.WriteString(sText.Render(l[:m[0]]) + st.Render(l[m[2]:m[3]]))
		l = l[m[1]:]
	}
	return sb.String()
}

// wrapText hard-wraps long lines of tool output for the details view.
func wrapText(s string, w int) string {
	if w < 20 {
		return s
	}
	var out []string
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		l = strings.ReplaceAll(l, "\t", "    ")
		for len([]rune(l)) > w {
			r := []rune(l)
			out = append(out, string(r[:w]))
			l = string(r[w:])
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// planProgress returns the first open plan step and the counts.
func (m *Model) planProgress() (string, int, int) {
	cur, done := "", 0
	for _, p := range m.plan {
		if p.Done {
			done++
		} else if cur == "" {
			cur = p.Text
		}
	}
	return cur, done, len(m.plan)
}

// ---- side panel -------------------------------------------------------

func opPlain(op workspace.Op) string {
	return map[workspace.Op]string{workspace.OpCreate: "A", workspace.OpModify: "M", workspace.OpDelete: "D"}[op]
}

func opLetter(op workspace.Op) string {
	switch op {
	case workspace.OpCreate:
		return sGreen.Render("A")
	case workspace.OpDelete:
		return sRed.Render("D")
	}
	return sYellow.Render("M")
}

// viewSide shows the plan and the changed files.
func (m *Model) viewSide(w, h int) string {
	inner := w - 3
	var lines []string
	m.sideRows = map[int]int{}
	if cur, done, n := m.planProgress(); n > 0 {
		lines = append(lines, spread(sSection.Render("PLAN"), sDim.Render(fmt.Sprintf("%d/%d", done, n)), inner), progressBar(done, n, inner))
		for _, p := range m.plan {
			switch {
			case p.Done:
				lines = append(lines, sGreen.Render("✓ ")+sDim.Render(truncRight(p.Text, inner-2)))
			case p.Text == cur:
				lines = append(lines, sAccent.Render("› ")+sBold.Render(truncRight(p.Text, inner-2)))
			default:
				lines = append(lines, sDim.Render("○ ")+sText.Render(truncRight(p.Text, inner-2)))
			}
		}
		lines = append(lines, "")
	}
	if len(m.jobs) > 0 {
		lines = append(lines, spread(sSection.Render("JOBS"), sDim.Render("ctrl+g backgrounds"), inner))
		for _, j := range m.jobs {
			icon := sYellow.Render("●")
			switch {
			case !j.Running && j.Failed:
				icon = sRed.Render("✗")
			case !j.Running:
				icon = sGreen.Render("✓")
			}
			status := sDim.Render(j.Status)
			name := truncRight(fmt.Sprintf("%d %s", j.ID, j.Command), inner-lipgloss.Width(status)-4)
			lines = append(lines, spread(icon+" "+sText.Render(name), status, inner))
		}
		lines = append(lines, "")
	}
	if len(m.fileChanges) > 0 {
		lines = append(lines, spread(sSection.Render("CHANGED FILES"), sDim.Render(fmt.Sprint(len(m.fileChanges))), inner))
		rows := max(1, h-len(lines)-1)
		start := 0
		if m.sideIdx >= rows {
			start = m.sideIdx - rows + 1
		}
		for i := start; i < len(m.fileChanges) && i < start+rows; i++ {
			c := m.fileChanges[i]
			m.sideRows[len(lines)] = i // for clicks
			stats := fmt.Sprintf("+%d −%d", c.Added, c.Removed)
			name := truncLeft(c.Path, inner-len(stats)-4)
			if m.focusSide && i == m.sideIdx {
				row := pad(opPlain(c.Op)+" "+name, inner-lipgloss.Width(stats)-2) + " " + stats
				lines = append(lines, sSelMark.Render("›")+sSel.Render(pad(row, inner-1)))
				continue
			}
			lines = append(lines, spread(opLetter(c.Op)+" "+sText.Render(name), changeStats(c.Added, c.Removed), inner))
		}
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	marker := sFaint.Render("│ ")
	if m.focusSide {
		marker = sAccent.Render("│ ")
	}
	for i := range lines {
		lines[i] = marker + lines[i]
	}
	return strings.Join(lines[:h], "\n")
}

func progressBar(done, n, w int) string {
	if n == 0 || w < 4 {
		return ""
	}
	fill := done * w / n
	return sAccent.Render(strings.Repeat("━", fill)) + sFaint.Render(strings.Repeat("━", w-fill))
}

func truncLeft(s string, n int) string {
	n = max(n, 4)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n+1:])
}

func truncRight(s string, n int) string {
	n = max(n, 4)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// ---- approval, diff, help ---------------------------------------------

func (m *Model) viewApproval() string {
	a := m.approval
	head := sOrange.Bold(true).Render(a.Title)
	buttons := button("y", "Allow", cGreen) + "  " + button("a", "Always allow "+a.Kind+"s", cAccent) + "  " + button("n", "Deny", cRed)
	return m.box(head+"\n"+m.approvalView.View()+"\n\n"+buttons, cOrange)
}

func button(key, label string, c lipgloss.TerminalColor) string {
	k := lipgloss.NewStyle().Background(c).Foreground(cOnPill).Bold(true).Padding(0, 1).Render(key)
	return k + " " + sText.Render(label)
}

func (m *Model) viewDiff() string {
	c := m.fileChanges[m.diffIdx]
	left := " " + opLetter(c.Op) + " " + sBold.Render(c.Path) + "  " + changeStats(c.Added, c.Removed)
	head := spread(left, sDim.Render(fmt.Sprintf("file %d of %d · all changes this session ", m.diffIdx+1, len(m.fileChanges))), m.width)
	foot := " " + sKey.Render("↑↓") + " " + sDim.Render("scroll") + sFaint.Render("  ·  ") +
		sKey.Render("←→") + " " + sDim.Render("previous/next file") + sFaint.Render("  ·  ") +
		sKey.Render("esc") + " " + sDim.Render("close") + sFaint.Render("  ·  ") +
		sKey.Render("f2") + " " + sDim.Render(m.selectionHint())
	return lipgloss.JoinVertical(lipgloss.Left, head, rule(m.width), m.diffView.View(), rule(m.width), foot)
}

func (m *Model) viewHelp() string {
	keys := [][2]string{
		{"enter", "send · while a task runs, queue it"},
		{"alt+enter", "new line"},
		{"@", "point at a file (tab completes)"},
		{"/", "commands"},
		{"!cmd", "run a command yourself; coder sees its output"},
		{"↑ ↓", "previous prompts"},
		{"esc", "stop the running task"},
		{"ctrl+t", "show or hide the agents' thinking"},
		{"ctrl+o", "show or hide details for every step"},
		{"click", "a step to expand it: full command, output, diff"},
		{"f2", "toggle terminal text selection"},
		{"tab", "browse steps (↑↓, enter expands), then changed files"},
		{"ctrl+b", "show or hide the side panel"},
		{"ctrl+d", "diff of the selected or last change"},
		{"ctrl+z", "undo the last change"},
		{"ctrl+g", "move a running command to the background"},
		{"pgup pgdn", "scroll"},
		{"ctrl+l", "clear"},
		{"ctrl+c ×2", "quit"},
	}
	var sb strings.Builder
	sb.WriteString(sTitle.Render("Keys") + "\n\n")
	for _, r := range keys {
		sb.WriteString(pad(sKey.Render(r[0]), 12) + sText.Render(r[1]) + "\n")
	}
	sb.WriteString("\n" + sTitle.Render("Commands") + "\n\n")
	for _, c := range commands {
		sb.WriteString(pad(sKey.Render(c.name), 12) + sText.Render(c.desc) + "\n")
	}
	sb.WriteString("\n" + sDim.Render("Press F2, then drag to select and copy with your terminal.") + "\n")
	sb.WriteString(sDim.Render("any key closes this"))
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).Padding(1, 3).Render(sb.String())
}

// ---- setup screens ----------------------------------------------------

func (m *Model) viewAccess() string {
	w := min(84, m.width-4) - 8
	return sTitle.Render("Allow coder to work in this folder?") + "\n\n" +
		sBold.Render(truncLeft(prettyPath(m.opt.WS.Root), w)) + "\n\n" +
		sDim.Width(w).Render("coder will read, create, change and delete files inside this folder, and nothing outside it. "+
			"Every change can be undone. Settings and history are kept in .coder/.") + "\n\n" +
		button("y", "Allow", cGreen) + "   " + button("n", "Quit", cRed)
}

func (m *Model) viewModels() string {
	w := min(84, m.width-4) - 8
	mem := m.mem
	var sb strings.Builder
	sb.WriteString(sTitle.Render("Choose a model for this project") + "\n")
	sb.WriteString(sDim.Render(fmt.Sprintf("%.1f GB memory, %.1f GB free, %d CPUs", sysinfo.GiB(mem.Total), sysinfo.GiB(mem.Available), sysinfo.CPUs())) + "\n\n")
	sb.WriteString(sSection.Render(pad("  MODEL", 44)+pad("SIZE", 10)+pad("PARAMS", 11)+"FIT") + "\n")
	// Hosted providers list many models: show a window around the cursor.
	rows := max(5, m.height-16)
	first := min(max(0, m.pickIdx-rows/2), max(0, len(m.opt.Models)-rows))
	last := min(len(m.opt.Models), first+rows)
	if first > 0 {
		sb.WriteString(sDim.Render(fmt.Sprintf("  ↑ %d more", first)) + "\n")
	}
	for i := first; i < last; i++ {
		md := m.opt.Models[i]
		var fit, size string
		var fitC lipgloss.AdaptiveColor
		if m.remote(md.Name) {
			fit, fitC, size = "hosted", cBlue, "—"
		} else {
			b := sysinfo.Plan(mem, md.Size, sysinfo.CPUs(), false)
			fit, fitC = "good", cGreen
			switch {
			case b.Warning != "":
				fit, fitC = "tight", cRed
			case b.NumCtx < 16384:
				fit, fitC = "ok", cAmber
			}
			size = fmt.Sprintf("%.1f GB", float64(md.Size)/1e9)
		}
		name := truncRight(md.Name, 40)
		if md.Name == m.opt.Config.Model {
			name += " ●"
		}
		cells := pad(name, 44) + pad(size, 10) + pad(truncRight(md.Details.ParameterSize, 10), 11)
		if i == m.pickIdx {
			row := sSelMark.Render("› ") + sSel.Render(cells) + lipgloss.NewStyle().Background(cSelBg).Foreground(fitC).Bold(true).Render(fit)
			sb.WriteString(row + sSel.Render(strings.Repeat(" ", max(0, w-lipgloss.Width(row)))) + "\n")
		} else {
			sb.WriteString("  " + sText.Render(cells) + lipgloss.NewStyle().Foreground(fitC).Render(fit) + "\n")
		}
	}
	if last < len(m.opt.Models) {
		sb.WriteString(sDim.Render(fmt.Sprintf("  ↓ %d more", len(m.opt.Models)-last)) + "\n")
	}
	if mem.Total > 0 && float64(mem.Available) < 0.3*float64(mem.Total) {
		sb.WriteString("\n" + sYellow.Render("▲ Free memory is low; closing other apps will speed up any model.") + "\n")
	}
	sb.WriteString("\n" + sDim.Render("Hosted models: connect a provider with ") + sKey.Render("coder add") + sDim.Render(" in a terminal.") + "\n")
	sb.WriteString("\n" + sKey.Render("↑↓") + " " + sDim.Render("move") + sFaint.Render("  ·  ") + sKey.Render("enter") + " " + sDim.Render("select") +
		sFaint.Render("  ·  ") + sKey.Render("esc") + " " + sDim.Render("back"))
	return sb.String()
}

func (m *Model) viewResume() string {
	st := m.opt.Resume
	return sTitle.Render("Resume the unfinished task?") + "\n\n" +
		sBold.Render(truncRight(st.Task, 200)) + "\n\n" +
		sDim.Render(fmt.Sprintf("%d file %s made so far are kept either way.", len(st.Changes), plural(len(st.Changes), "change", "changes"))) + "\n\n" +
		button("r", "Resume", cGreen) + "   " + button("n", "New session", cAccent) + "   " + button("q", "Quit", cRed)
}

func colorDiffOrCmd(kind string) func(string) string {
	if kind == "command" {
		return func(s string) string { return sBold.Render(s) }
	}
	return colorDiff
}

func colorLines(s string, f func(string) string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = f(strings.ReplaceAll(l, "\t", "    "))
	}
	return strings.Join(lines, "\n")
}

func clipLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n… %d more lines", len(lines)-n)
}

func countLines(s string) int { return strings.Count(strings.TrimRight(s, "\n"), "\n") + 1 }
