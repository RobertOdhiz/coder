package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/RobertOdhiz/coder/internal/index"
	"github.com/RobertOdhiz/coder/internal/sysinfo"
	"github.com/RobertOdhiz/coder/internal/verify"
)

// homeInfo is what the start screen shows about the project. It is
// gathered once per session (cheap: a file walk, a JSON read, two git
// calls with a short timeout).
type homeInfo struct {
	name      string
	langs     []string
	files     int
	symbols   int
	tests     string
	branch    string
	dirty     int
	isGit     bool
	loaded    bool
	paramSize string
	recent    []recentTask
	sample    string // a real source file to use in examples
}

type recentTask struct{ date, text string }

var langNames = map[string]string{
	".go": "Go", ".py": "Python", ".js": "JavaScript", ".jsx": "JavaScript", ".mjs": "JavaScript",
	".ts": "TypeScript", ".tsx": "TypeScript", ".rs": "Rust", ".java": "Java", ".kt": "Kotlin",
	".rb": "Ruby", ".php": "PHP", ".c": "C", ".h": "C", ".cpp": "C++", ".cs": "C#", ".swift": "Swift",
}

func (m *Model) gatherHome() {
	h := homeInfo{name: filepath.Base(m.opt.WS.Root), files: len(m.files)}
	count := map[string]int{}
	for _, f := range m.files {
		if l := langNames[strings.ToLower(filepath.Ext(f))]; l != "" {
			count[l]++
		}
	}
	for l := range count {
		h.langs = append(h.langs, l)
	}
	sort.Slice(h.langs, func(i, j int) bool { return count[h.langs[i]] > count[h.langs[j]] })
	if len(h.langs) > 3 {
		h.langs = h.langs[:3]
	}
	h.symbols = index.Load(m.opt.WS.Root).Len()
	// The largest non-test source file makes a realistic @ example.
	var best int64
	for _, f := range m.files {
		b := strings.ToLower(filepath.Base(f))
		if langNames[strings.ToLower(filepath.Ext(f))] == "" || strings.Contains(b, "test") || strings.HasPrefix(b, "__") {
			continue
		}
		if st, err := os.Stat(filepath.Join(m.opt.WS.Root, f)); err == nil && st.Size() > best {
			best, h.sample = st.Size(), f
		}
	}
	if cmds := (&verify.Checker{Root: m.opt.WS.Root}).Detect(m.files).Commands; len(cmds) > 0 {
		h.tests = cmds[len(cmds)-1]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// branch --show-current also works before the first commit.
	if out, err := exec.CommandContext(ctx, "git", "-C", m.opt.WS.Root, "branch", "--show-current").Output(); err == nil {
		h.isGit, h.branch = true, strings.TrimSpace(string(out))
		if h.branch == "" {
			h.branch = "detached"
		}
		if st, err := exec.CommandContext(ctx, "git", "-C", m.opt.WS.Root, "status", "--porcelain").Output(); err == nil {
			for _, l := range strings.Split(string(st), "\n") {
				if strings.TrimSpace(l) != "" {
					h.dirty++
				}
			}
		}
	}
	if ps, err := m.opt.Client.Loaded(ctx); err == nil {
		for _, p := range ps {
			h.loaded = h.loaded || p.Name == m.opt.Config.Model
		}
	}
	for _, md := range m.opt.Models {
		if md.Name == m.opt.Config.Model {
			h.paramSize = md.Details.ParameterSize
		}
	}
	if b, err := os.ReadFile(filepath.Join(m.opt.WS.Root, ".coder", "memory.md")); err == nil {
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		for i := len(lines) - 1; i >= 0 && len(h.recent) < 3; i-- {
			l := strings.TrimPrefix(lines[i], "- ")
			date, rest, ok := strings.Cut(l, ": ")
			if !ok || len(date) != 10 {
				continue
			}
			task, _, _ := strings.Cut(rest, " → ")
			h.recent = append(h.recent, recentTask{date: date[5:], text: task})
		}
	}
	m.home = &h
}

// homeCard renders one titled card of label/value rows.
func homeCard(title string, rows [][2]string, w, h int) string {
	var sb strings.Builder
	sb.WriteString(sSection.Render(title) + "\n")
	for _, r := range rows {
		if r[0] == "" {
			sb.WriteString(ansi.Truncate(r[1], w-4, "…") + "\n")
			continue
		}
		sb.WriteString(pad(sDim.Render(r[0]), 9) + ansi.Truncate(r[1], w-4-9, "…") + "\n")
	}
	// w is the card's full width: border (2) and padding (2) included.
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cFaint).
		Padding(0, 1).Width(w - 2).Height(h).Render(strings.TrimRight(sb.String(), "\n"))
}

// viewHome is the start screen: what coder knows about the project and
// model, recent work, and how to begin.
func (m *Model) viewHome(w int) string {
	h := m.home
	if h == nil {
		return m.welcome()
	}
	var out []string

	// Title.
	out = append(out, "", "  "+sAccentB.Render("◆ coder")+"  "+sDim.Render(m.opt.Version+" · a local coding agent that checks its own work"), "")

	// Cards.
	langs := strings.Join(h.langs, ", ")
	if langs == "" {
		langs = sDim.Render("no source files yet")
	}
	proj := [][2]string{{"name", sBold.Render(h.name)}, {"stack", sText.Render(langs)},
		{"files", sText.Render(fmt.Sprintf("%d", h.files)) + sDim.Render(fmt.Sprintf(" · %d symbols indexed", h.symbols))}}
	if h.tests != "" {
		proj = append(proj, [2]string{"tests", sCyan.Render(h.tests)})
	} else {
		proj = append(proj, [2]string{"tests", sDim.Render("none detected")})
	}
	if h.isGit {
		state := sGreen.Render("clean")
		if h.dirty > 0 {
			state = sYellow.Render(fmt.Sprintf("%d uncommitted", h.dirty))
		}
		proj = append(proj, [2]string{"git", sText.Render(h.branch) + sDim.Render(" · ") + state})
	} else {
		proj = append(proj, [2]string{"git", sYellow.Render("not a repository") + sDim.Render(" (undo still works)")})
	}

	status := sDim.Render("loads on first task")
	if h.loaded {
		status = sGreen.Render("loaded")
	}
	ctxs := "auto"
	if m.budget.NumCtx > 0 {
		ctxs = ctxfmt(m.budget.NumCtx)
	}
	model := [][2]string{{"model", sBold.Render(m.opt.Config.Model)},
		{"size", sText.Render(orDash(h.paramSize)) + sDim.Render(" parameters")},
		{"context", sText.Render(ctxs) + sDim.Render(fmt.Sprintf(" · %d threads", m.budget.NumThread))},
		{"memory", sText.Render(fmt.Sprintf("%.1f GB free", sysinfo.GiB(m.mem.Available))) + sDim.Render(fmt.Sprintf(" of %.0f", sysinfo.GiB(m.mem.Total)))},
		{"status", status}}
	if m.remote(m.opt.Config.Model) {
		prov, _, _ := strings.Cut(m.opt.Config.Model, "/")
		model = [][2]string{{"model", sBold.Render(m.opt.Config.Model)},
			{"runs on", sBlue.Render(prov) + sDim.Render(" (hosted)")},
			{"context", sText.Render(ctxs)},
			{"privacy", sYellow.Render("prompts and files read go to " + prov)},
			{"status", sGreen.Render("ready")}}
	}

	var recent [][2]string
	if len(h.recent) == 0 {
		recent = append(recent, [2]string{"", sDim.Render("No tasks yet in this project.")}, [2]string{"", sDim.Render("Finished tasks are noted here")},
			[2]string{"", sDim.Render("and given to later sessions.")})
	}
	for _, r := range h.recent {
		recent = append(recent, [2]string{"", sDim.Render(r.date+"  ") + sText.Render(oneLineUI(r.text, 200))})
	}

	gap := 2
	if cw := (w - 2 - 2*gap) / 3; cw >= 30 {
		rows := max(len(proj), len(model), len(recent)) + 1 // + title
		cards := lipgloss.JoinHorizontal(lipgloss.Top,
			homeCard("PROJECT", proj, cw, rows), strings.Repeat(" ", gap),
			homeCard("MODEL", model, cw, rows), strings.Repeat(" ", gap),
			homeCard("RECENT WORK", recent, cw, rows))
		out = append(out, indentBlock(cards, "  "))
	} else {
		cw := min(w-4, 72)
		out = append(out, indentBlock(homeCard("PROJECT", proj, cw, 0), "  "), indentBlock(homeCard("MODEL", model, cw, 0), "  "))
	}

	// Getting started.
	out = append(out, "", "  "+sSection.Render("TRY"))
	ex := []string{"explain how this project is structured"}
	if h.sample != "" {
		ex = append(ex, "explain what @"+h.sample+" does", "add input validation to @"+h.sample)
	}
	if h.tests != "" {
		ex = append(ex, "the tests fail, find the bug and fix it")
	} else {
		ex = append(ex, "add tests for the main module")
	}
	if len(ex) > 3 {
		ex = append(ex[:1], ex[2:]...) // keep three
	}
	if h.files == 0 {
		ex = []string{"create a small CLI in Go that counts words in a file", "set up a Python project with a test", "write a README for this folder"}
	}
	for _, e := range ex {
		out = append(out, "    "+sAccent.Render("›")+" "+sText.Render(e))
	}
	out = append(out, "", "  "+sSection.Render("KEYS"))
	keys := [][2]string{{"@", "point at a file"}, {"/", "commands"}, {"ctrl+t", "show thinking"}, {"ctrl+z", "undo"}, {"?", "everything else"}}
	var row []string
	for _, k := range keys {
		row = append(row, sKey.Render(k[0])+" "+sDim.Render(k[1]))
	}
	out = append(out, "    "+strings.Join(row, sFaint.Render("   ·   ")), "")
	return strings.Join(out, "\n")
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
