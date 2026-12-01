package tui

import "github.com/charmbracelet/lipgloss"

// Palette. Adaptive colours keep contrast on light and dark terminals;
// lipgloss falls back to the nearest ANSI colour on limited terminals.
var (
	cAccent = lipgloss.AdaptiveColor{Light: "#0E7C72", Dark: "#2DD4BF"}
	cText   = lipgloss.AdaptiveColor{Light: "#1F2328", Dark: "#E6EDF3"}
	cMuted  = lipgloss.AdaptiveColor{Light: "#656D76", Dark: "#8B949E"}
	cFaint  = lipgloss.AdaptiveColor{Light: "#D0D7DE", Dark: "#30363D"}
	cBlue   = lipgloss.AdaptiveColor{Light: "#0969DA", Dark: "#58A6FF"}
	cViolet = lipgloss.AdaptiveColor{Light: "#8250DF", Dark: "#BC8CFF"}
	cCyan   = lipgloss.AdaptiveColor{Light: "#1B7C83", Dark: "#56D4DD"}
	cAmber  = lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#E3B341"}
	cOrange = lipgloss.AdaptiveColor{Light: "#BC4C00", Dark: "#F0883E"}
	cGreen  = lipgloss.AdaptiveColor{Light: "#1A7F37", Dark: "#3FB950"}
	cRed    = lipgloss.AdaptiveColor{Light: "#CF222E", Dark: "#F85149"}
	cPink   = lipgloss.AdaptiveColor{Light: "#BF3989", Dark: "#DB61A2"}
	cSelBg  = lipgloss.AdaptiveColor{Light: "#CCF2EE", Dark: "#16403C"}
	cAddBg  = lipgloss.AdaptiveColor{Light: "#E6FFEC", Dark: "#12261E"}
	cDelBg  = lipgloss.AdaptiveColor{Light: "#FFEBE9", Dark: "#2D1517"}
	cOnPill = lipgloss.AdaptiveColor{Light: "#FFFFFF", Dark: "#0D1117"}

	sPlain   = lipgloss.NewStyle()
	sText    = lipgloss.NewStyle().Foreground(cText)
	sBold    = lipgloss.NewStyle().Bold(true).Foreground(cText)
	sDim     = lipgloss.NewStyle().Foreground(cMuted)
	sFaint   = lipgloss.NewStyle().Foreground(cFaint)
	sAccent  = lipgloss.NewStyle().Foreground(cAccent)
	sAccentB = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
	sBlue    = lipgloss.NewStyle().Foreground(cBlue)
	sCyan    = lipgloss.NewStyle().Foreground(cCyan)
	sGreen   = lipgloss.NewStyle().Foreground(cGreen)
	sRed     = lipgloss.NewStyle().Foreground(cRed)
	sYellow  = lipgloss.NewStyle().Foreground(cAmber)
	sOrange  = lipgloss.NewStyle().Foreground(cOrange)
	sThought = lipgloss.NewStyle().Foreground(cMuted).Italic(true)
	sSel     = lipgloss.NewStyle().Background(cSelBg).Foreground(cText).Bold(true)
	sSelMark = lipgloss.NewStyle().Background(cSelBg).Foreground(cAccent).Bold(true)
	sKey     = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
	sTitle   = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
	sSection = lipgloss.NewStyle().Foreground(cMuted).Bold(true)
)

// roleColor gives each agent a stable colour in the transcript.
func roleColor(role string) lipgloss.AdaptiveColor {
	switch role {
	case "explorer":
		return cBlue
	case "tester":
		return cAmber
	case "reviewer", "checker":
		return cPink
	case "writer":
		return cViolet
	case "you":
		return cAmber
	}
	return cAccent
}

// state is what the assistant is doing right now; each has a colour and
// a label used by the header badge, the spinner and the input border.
type state int

const (
	stIdle state = iota
	stTyping
	stShell // the user is typing a "!" command
	stStarting
	stExploring
	stThinking
	stWriting
	stRunning
	stTesting
	stReviewing
	stWaiting
	stDone
	stFailed
	stStopped
)

var stateInfo = map[state]struct {
	label string
	color lipgloss.AdaptiveColor
}{
	stIdle:      {"Ready", cAccent},
	stShell:     {"Shell", cAmber},
	stTyping:    {"Typing", cAccent},
	stStarting:  {"Starting", cMuted},
	stExploring: {"Exploring", cBlue},
	stThinking:  {"Thinking", cViolet},
	stWriting:   {"Writing", cCyan},
	stRunning:   {"Running", cAmber},
	stTesting:   {"Testing", cAmber},
	stReviewing: {"Reviewing", cPink},
	stWaiting:   {"Needs you", cOrange},
	stDone:      {"Done", cGreen},
	stFailed:    {"Failed", cRed},
	stStopped:   {"Stopped", cMuted},
}

func (s state) busy() bool { return s >= stStarting && s <= stReviewing }

// pill renders a state as a coloured badge.
func (s state) pill() string {
	in := stateInfo[s]
	return lipgloss.NewStyle().Background(in.color).Foreground(cOnPill).Bold(true).Padding(0, 1).Render(in.label)
}

func (s state) style() lipgloss.Style { return lipgloss.NewStyle().Foreground(stateInfo[s].color) }

// colorDiff colours one unified-diff line for the full-screen diff view,
// with tinted backgrounds for added and removed lines.
func colorDiff(line string) string {
	switch {
	case len(line) >= 3 && (line[:3] == "+++" || line[:3] == "---"):
		return sBold.Render(line)
	case len(line) >= 2 && line[:2] == "@@":
		return sCyan.Render(line)
	case len(line) >= 1 && line[0] == '+':
		return lipgloss.NewStyle().Foreground(cGreen).Background(cAddBg).Render(line)
	case len(line) >= 1 && line[0] == '-':
		return lipgloss.NewStyle().Foreground(cRed).Background(cDelBg).Render(line)
	}
	return sText.Render(line)
}
