// Package tui is coder's interactive terminal interface.
package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/RobertOdhiz/coder/internal/agent"
	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/providers"
	"github.com/RobertOdhiz/coder/internal/sysinfo"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

// Options are supplied by main.
type Options struct {
	WS       *workspace.Workspace
	Client   *ollama.Client // local Ollama (memory, loaded models)
	LLM      ollama.Chatter // what the agent talks to; nil = Client
	IsRemote func(model string) bool
	// Alternatives lists models to offer when the current one is unavailable.
	Alternatives     func(current string) []agent.Alternative
	ChooseSpecialist func(current string) agent.Specialist
	Config           config.Config
	HasConfig        bool
	Models           []ollama.Model
	Trusted          bool
	Version          string
	// Resume is the state of the latest session if it has an unfinished task.
	Resume *journal.State
	// AutoApprove overrides config approvals (--yes).
	AutoApprove bool
}

type screen int

const (
	scrAccess screen = iota
	scrModel
	scrResume
	scrMain
)

const maxItems = 600 // chat items retained in memory

type itemKind int

const (
	itUser itemKind = iota
	itStep
	itResult
	itChange
	itAnswer
	itInfo
	itError
	itWarn
	itFooter
)

type item struct {
	kind   itemKind
	role   string
	text   string
	detail string // thought or tool output, shown in verbose mode
	isErr  bool
	change *journal.Change

	// for steps: the model's reasoning, what was done, and the outcome
	// shown on the same line
	thought    string
	tool, path string
	full       string    // the whole command, pattern or path, for the expanded view
	when       time.Time // for prompts from earlier sessions
	expanded   bool      // show everything for this row
	result     string
	resultBad  bool
}

// Messages.
type (
	agentEventMsg struct{ ev agent.Event }
	agentExitMsg  struct{}
	tickMsg       time.Time
)

// Model is the root Bubble Tea model.
type Model struct {
	opt        Options
	screen     screen
	prog       *tea.Program
	selectText bool

	width, height int

	// model picker
	pickIdx int

	// main
	chat      viewport.Model
	input     textarea.Model
	spin      spinner.Model
	items     []item
	changes   []journal.Change
	showSide  bool
	focusSide bool
	sideIdx   int
	verbose   bool
	showHelp  bool

	diffOpen bool
	diffIdx  int
	diffView viewport.Model

	approval     *agent.EvApproval
	approvalView viewport.Model
	question     *agent.EvQuestion
	plan         []agent.PlanItem
	q            questionUI // state of the open question

	suggest        *agent.EvSuggest // command the coder suggests the user run
	pendingSuggest *agent.EvSuggest // suggestion being edited in the input

	// running task
	ag        *agent.Agent
	sess      *journal.Session
	running   bool
	cancel    context.CancelFunc
	agentDone chan struct{}
	status    string
	stepTok   int
	usage     agent.EvUsage
	started   time.Time
	budget    sysinfo.Budget
	mem       sysinfo.Memory
	history   []string // submitted prompts for ↑/↓ recall
	histIdx   int
	quitArmed bool

	st           state  // what the assistant is doing
	live         string // reasoning streamed for the current step
	showThinking bool   // show each step's reasoning in the transcript

	fileChanges []fileChange // changes grouped by file, for the panel and diffs
	home        *homeInfo    // start screen details

	focusChat bool        // keyboard focus is on the transcript (tab)
	chatSel   int         // selected transcript item while focused
	lineMap   []int       // transcript line -> item index (-1: none)
	sideRows  map[int]int // side panel line -> changed file index

	jobs        []agent.JobInfo // background commands, refreshed on each tick
	jobsDone    map[int]bool    // finished jobs already announced
	taskChanges int             // file changes in the running/last task
	queue       []string        // messages typed while a task was running
	files       []string        // project files, for @ completion
	menuIdx     int             // selected completion
	menuOff     bool            // completion menu dismissed for the current word
}

// New builds the model and picks the first screen.
func New(opt Options) *Model {
	ta := textarea.New()
	ta.Placeholder = "Describe a change, ask a question, @ a file…"
	ta.SetPromptFunc(2, func(line int) string {
		if line == 0 {
			return "› "
		}
		return "  "
	})
	ta.ShowLineNumbers = false
	ta.CharLimit = 8000
	ta.SetHeight(2)
	ta.FocusedStyle.Base = sPlain
	ta.BlurredStyle.Base = sPlain
	ta.FocusedStyle.CursorLine = sText
	ta.FocusedStyle.Text = sText
	ta.FocusedStyle.Prompt = sAccentB
	ta.FocusedStyle.Placeholder = sDim
	ta.Cursor.Style = sAccent
	ta.BlurredStyle.Prompt = sDim
	ta.BlurredStyle.Placeholder = sDim
	ta.KeyMap.InsertNewline.SetKeys("alt+enter", "ctrl+j")
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	sp.Style = sAccent

	m := &Model{opt: opt, input: ta, spin: sp, showSide: true, histIdx: -1}
	m.pickIdx = defaultPick(opt.Models, opt.Config.Model)
	m.mem, _ = sysinfo.ReadMemory()
	switch {
	case !opt.Trusted:
		m.screen = scrAccess
	case opt.Config.Model == "" || !m.modelInstalled(opt.Config.Model):
		m.screen = scrModel
	case opt.Resume != nil:
		m.screen = scrResume
	default:
		m.screen = scrMain
	}
	return m
}

// SetProgram gives the model a handle for sending async messages.
func (m *Model) SetProgram(p *tea.Program) { m.prog = p }

// Shutdown cancels any running task and waits briefly for it to journal
// its final state. Call after the program exits.
func (m *Model) Shutdown() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.ag != nil {
		m.ag.StopJobs()
	}
	if m.agentDone != nil {
		select {
		case <-m.agentDone:
		case <-time.After(3 * time.Second):
		}
	}
	if m.sess != nil {
		m.sess.Close()
	}
}

func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{textarea.Blink, m.spin.Tick, tick()}
	if m.screen == scrMain {
		cmds = append(cmds, m.startSession(nil))
	}
	return tea.Batch(cmds...)
}

func tick() tea.Cmd {
	return tea.Tick(5*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// defaultPick selects the configured model, else the first code model.
func defaultPick(models []ollama.Model, current string) int {
	for i, md := range models {
		if md.Name == current {
			return i
		}
	}
	for i, md := range models {
		if strings.Contains(strings.ToLower(md.Name), "coder") {
			return i
		}
	}
	return 0
}

func (m *Model) modelInstalled(name string) bool {
	for _, md := range m.opt.Models {
		if md.Name == name {
			return true
		}
	}
	return false
}

// remote reports whether a model is hosted by a provider.
func (m *Model) remote(name string) bool { return m.opt.IsRemote != nil && m.opt.IsRemote(name) }

func (m *Model) modelSize(name string) uint64 {
	for _, md := range m.opt.Models {
		if md.Name == name {
			return md.Size
		}
	}
	return 0
}

// startSession opens (or resumes) the journal and prepares the agent.
func (m *Model) startSession(resume *journal.State) tea.Cmd {
	var err error
	if resume != nil {
		m.sess, err = journal.Reopen(resume.Dir)
		m.changes = append([]journal.Change(nil), resume.Changes...)
		defer m.rebuildFiles()
	} else {
		m.loadHistory() // before Create, so the new empty session is not read
		m.sess, err = journal.Create(m.opt.WS.Root)
	}
	if err != nil {
		m.addItem(item{kind: itError, text: "could not open session journal: " + err.Error()})
		return nil
	}
	m.planBudget()
	cfg := m.opt.Config
	if m.opt.AutoApprove {
		cfg.Approve = config.Approvals{Edits: true, Deletes: true, Commands: true}
	}
	var llm ollama.Chatter = m.opt.Client
	if m.opt.LLM != nil {
		llm = m.opt.LLM
	}
	m.ag = &agent.Agent{
		Alternatives: m.opt.Alternatives, ChooseSpecialist: m.opt.ChooseSpecialist,
		Client: llm, WS: m.opt.WS, Journal: m.sess, Config: cfg,
		Model: cfg.Model, NumCtx: m.budget.NumCtx, Threads: m.budget.NumThread,
	}
	m.files = m.opt.WS.Files(5000)
	if m.budget.Warning != "" {
		m.addItem(item{kind: itWarn, text: m.budget.Warning})
	}
	m.gatherHome()
	m.refreshChat() // the start screen shows the budget
	if resume != nil {
		m.addItem(item{kind: itUser, text: resume.Task})
		m.addItem(item{kind: itInfo, text: "resuming"})
		return m.runTask(resume.Task, resume.Messages)
	}
	return nil
}

func (m *Model) planBudget() {
	m.mem, _ = sysinfo.ReadMemory()
	loaded := false
	if ps, err := m.opt.Client.Loaded(context.Background()); err == nil {
		for _, p := range ps {
			if p.Name == m.opt.Config.Model {
				loaded = true
			}
		}
	}
	m.budget = sysinfo.Plan(m.mem, m.modelSize(m.opt.Config.Model), sysinfo.CPUs(), loaded)
	if m.remote(m.opt.Config.Model) {
		// Hosted: the model runs elsewhere, so local memory does not limit it.
		m.budget = sysinfo.Budget{NumCtx: providers.RemoteNumCtx, NumThread: sysinfo.CPUs()}
	}
	if m.opt.Config.NumCtx > 0 {
		m.budget.NumCtx = m.opt.Config.NumCtx
	}
}

// runTask starts the agent in a goroutine. Events are forwarded to the UI
// via prog.Send; a dedicated forwarder keeps draining after the UI exits
// so the agent can never block, and denies approvals nobody can answer.
func (m *Model) runTask(task string, resume []journal.Entry) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.running = true
	m.started = time.Now()
	m.status = "starting"
	m.live = ""
	m.setState(stStarting)
	// Free memory changes as other apps come and go: size the context for
	// this task from what is free now.
	if m.ag != nil {
		m.planBudget()
		m.ag.NumCtx, m.ag.Threads = m.budget.NumCtx, m.budget.NumThread
	}
	m.stepTok = 0
	m.taskChanges = 0
	if resume == nil {
		m.plan = nil
	}
	events := make(chan agent.Event, 64)
	done := make(chan struct{})
	m.agentDone = done
	ag, prog := m.ag, m.prog
	go func() {
		defer close(done)
		go ag.Run(ctx, task, resume, events)
		for ev := range events {
			if ap, ok := ev.(agent.EvApproval); ok && ctx.Err() != nil {
				ap.Reply <- agent.Deny
				continue
			}
			if prog != nil {
				prog.Send(agentEventMsg{ev})
			}
			if _, ok := ev.(agent.EvDone); ok {
				return
			}
		}
	}()
	return m.spin.Tick
}

func (m *Model) interrupt() {
	if !m.running || m.cancel == nil {
		return
	}
	m.cancel()
	if len(m.queue) > 0 {
		m.addItem(item{kind: itInfo, text: fmt.Sprintf("dropped %d queued %s", len(m.queue), plural(len(m.queue), "message", "messages"))})
		m.queue = nil
	}
	if m.approval != nil {
		m.approval.Reply <- agent.Deny
		m.approval = nil
	}
	if m.question != nil {
		m.question.Reply <- ""
		m.question = nil
	}
	m.suggest, m.pendingSuggest = nil, nil // the agent stops waiting via its context
	m.status = "stopping"
	m.live = ""
	m.layout()
}

func (m *Model) addItem(it item) {
	m.items = append(m.items, it)
	if len(m.items) > maxItems {
		m.items = append([]item(nil), m.items[len(m.items)-maxItems:]...)
	}
	m.refreshChat()
}

func (m *Model) handleAgent(ev agent.Event) tea.Cmd {
	switch e := ev.(type) {
	case agent.EvStatus:
		m.status = e.Text
		m.stepTok = 0
		m.live = ""
		switch {
		case strings.HasPrefix(e.Text, "explorer"):
			m.setState(stExploring)
		case strings.HasPrefix(e.Text, "coder thinking"):
			m.setState(stThinking)
		case strings.HasPrefix(e.Text, "tester"):
			m.setState(stTesting)
		case strings.HasPrefix(e.Text, "reviewer"):
			m.setState(stReviewing)
		case strings.HasPrefix(e.Text, "running"):
			m.setState(stRunning)
		}
	case agent.EvThinking:
		m.live = e.Text
		switch {
		case e.Role == "explorer":
			m.setState(stExploring)
		case e.Writing:
			m.setState(stWriting)
		default:
			m.setState(stThinking)
		}
	case agent.EvTokens:
		m.stepTok = e.N
	case agent.EvUsage:
		m.usage = e
	case agent.EvStep:
		if e.Action.Tool == agent.ToolFinish {
			switch e.Role {
			case "explorer":
				m.addItem(item{kind: itStep, role: e.Role, text: "brief " + firstLine(e.Action.Message), thought: e.Action.Thought, detail: e.Action.Message, result: "ready"})
			case "reviewer":
				res, bad := "approved", false
				if e.Summary != "approved" {
					res, bad = "changes requested", true
				}
				m.addItem(item{kind: itStep, role: e.Role, text: "review " + strings.TrimPrefix(strings.TrimPrefix(e.Summary, "approved"), "rejected "), detail: e.Action.Message, result: res, resultBad: bad})
			case "tester":
				m.addItem(item{kind: itStep, role: e.Role, text: "check " + e.Summary, result: "rejected", resultBad: true})
			}
			return nil
		}
		m.live = ""
		if e.Role == "tester" && e.Action.Tool == agent.ToolRun {
			// "go test ./... passed" -> run go test ./...  passed
			res, bad := "passed", false
			for _, sfx := range []string{" fails before any change", " could not run", " failed", " passed"} {
				if strings.HasSuffix(e.Summary, sfx) {
					res, bad = strings.TrimPrefix(sfx, " "), sfx != " passed"
				}
			}
			m.addItem(item{kind: itStep, role: e.Role, text: "run " + e.Action.Command, full: e.Action.Command, tool: "tester-run", result: res, resultBad: bad})
			return nil
		}
		it := item{kind: itStep, role: e.Role, text: e.Summary, thought: e.Action.Thought, tool: e.Action.Tool, path: e.Action.Path}
		switch e.Action.Tool {
		case agent.ToolRun:
			it.full = e.Action.Command
		case agent.ToolSearch, agent.ToolFind:
			it.full = e.Action.Pattern
		case agent.ToolExplore, agent.ToolAsk:
			it.full = e.Action.Message
		case agent.ToolPlan:
			it.detail = e.Action.Content
		default:
			it.full = e.Action.Path
		}
		m.addItem(it)
	case agent.EvToolResult:
		if e.Role == "tester" { // a failed check's output belongs to its row
			for i := len(m.items) - 1; i >= 0; i-- {
				if m.items[i].role == "tester" && m.items[i].kind == itStep {
					m.items[i].detail = e.Output
					m.refreshChat()
					return nil
				}
			}
		}
		// Show the outcome on the step's own line when possible.
		if st := m.lastStep(e.Role, e.Tool, ""); st != nil {
			st.detail = strings.Trim(st.detail+"\n"+e.Output, "\n")
			switch {
			case e.Err != nil:
				st.result, st.resultBad = firstLine(e.Err.Error()), true
			case e.Tool == agent.ToolRun:
				st.result, st.resultBad = exitSummary(e.Output)
			case e.Tool == agent.ToolExplore:
				st.result = "answered"
			}
			m.refreshChat()
			return nil
		}
		if e.Err != nil {
			m.addItem(item{kind: itResult, role: e.Role, text: e.Err.Error(), detail: e.Output, isErr: true})
		} else if e.Tool == agent.ToolRun {
			m.addItem(item{kind: itResult, role: e.Role, text: firstLine(e.Output), detail: e.Output})
		}
	case agent.EvChange:
		c := e.Change
		m.changes = append(m.changes, c)
		m.rebuildFiles()
		for i, f := range m.fileChanges {
			if f.Path == c.Path {
				m.sideIdx = i
			}
		}
		m.taskChanges++
		if st := m.lastStep("", "", c.Path); st != nil && st.change == nil {
			st.change = &c
			m.layout()
			return nil
		}
		m.addItem(item{kind: itChange, change: &c})
		m.layout()
	case agent.EvApproval:
		m.setState(stWaiting)
		m.approval = &e
		m.approvalView = viewport.New(0, 0)
		m.approvalView.SetContent(colorLines(e.Detail, colorDiffOrCmd(e.Kind)))
		m.layout()
	case agent.EvPlan:
		m.plan = e.Items
		m.layout() // the side panel may appear
	case agent.EvSuggest:
		m.openSuggest(&e)
		m.addItem(item{kind: itInfo, text: "coder suggests you run: " + e.Command})
	case agent.EvModelChanged:
		// Lasts for this session; the saved project model is unchanged.
		m.opt.Config.Model = e.Model
		m.budget.NumCtx, m.budget.NumThread = e.NumCtx, e.Threads
		m.addItem(item{kind: itWarn, text: fmt.Sprintf("switched to %s for this session (use /model to change)", e.Model)})
	case agent.EvQuestion:
		m.setState(stWaiting)
		m.openQuestion(&e)
		m.addItem(item{kind: itInfo, text: "question: " + e.Text})
		m.layout()
	case agent.EvDone:
		m.running = false
		m.cancel = nil
		m.approval = nil
		m.question = nil
		m.status = ""
		m.files = m.opt.WS.Files(5000)
		outcome := "done"
		m.live = ""
		m.setState(stDone)
		if e.Err != nil {
			if e.Err.Error() == "interrupted" {
				outcome = "stopped"
				m.setState(stStopped)
			} else {
				outcome = "failed"
				m.setState(stFailed)
				m.addItem(item{kind: itError, text: e.Err.Error()})
			}
		} else {
			m.addItem(item{kind: itAnswer, text: e.Summary})
		}
		foot := fmt.Sprintf("%s in %s", outcome, time.Since(m.started).Round(time.Second))
		if m.taskChanges > 0 {
			foot += fmt.Sprintf(" · %d %s · ctrl+d diff · ctrl+z undo", m.taskChanges, plural(m.taskChanges, "change", "changes"))
		}
		m.addItem(item{kind: itFooter, text: foot})
		m.layout()
		if len(m.queue) > 0 && m.ag != nil {
			next := m.queue[0]
			m.queue = m.queue[1:]
			m.addItem(item{kind: itUser, text: next})
			return m.runTask(next, nil)
		}
	}
	return nil
}

// watchJobs refreshes background job statuses and announces jobs that
// finished, including after their task ended.
func (m *Model) watchJobs() {
	if m.ag == nil {
		return
	}
	jobs := m.ag.Jobs()
	if m.jobsDone == nil {
		m.jobsDone = map[int]bool{}
	}
	changed := len(jobs) != len(m.jobs)
	for _, j := range jobs {
		if j.Running || m.jobsDone[j.ID] {
			continue
		}
		m.jobsDone[j.ID] = true
		changed = true
		kind := itInfo
		text := fmt.Sprintf("background job %d finished: %s · %s", j.ID, j.Status, j.Command)
		if j.Failed {
			kind = itWarn
		}
		if len(j.Restored) > 0 {
			text += " · restored " + strings.Join(j.Restored, ", ")
		}
		m.items = append(m.items, item{kind: kind, text: text})
	}
	m.jobs = jobs
	if changed {
		m.layout()
	}
}

// loadHistory shows recent tasks from earlier sessions, so reopening
// coder continues the conversation.
func (m *Model) loadHistory() {
	turns := journal.History(m.opt.WS.Root, 10)
	if len(turns) == 0 {
		return
	}
	m.items = append(m.items, item{kind: itInfo, text: fmt.Sprintf("── earlier in this project (%d %s) ──", len(turns), plural(len(turns), "task", "tasks"))})
	for _, t := range turns {
		m.items = append(m.items, item{kind: itUser, text: t.Task, when: t.When})
		switch {
		case t.Stopped:
			m.items = append(m.items, item{kind: itInfo, text: "stopped: " + firstLine(t.Result)})
		case t.Result != "":
			m.items = append(m.items, item{kind: itAnswer, text: t.Result})
		}
	}
	m.items = append(m.items, item{kind: itInfo, text: "── now ──"})
}

// setState changes the assistant state shown in the header, live line,
// spinner and input border.
func (m *Model) setState(s state) {
	m.st = s
	m.spin.Style = s.style()
}

// lastStep returns the most recent step item of the current task that
// matches role and tool (or, with path set, a file change to path).
func (m *Model) lastStep(role, tool, path string) *item {
	for i := len(m.items) - 1; i >= 0; i-- {
		it := &m.items[i]
		if it.kind == itUser {
			return nil
		}
		if it.kind != itStep {
			continue
		}
		if path != "" {
			if it.path == path && (it.tool == agent.ToolEdit || it.tool == agent.ToolWrite || it.tool == agent.ToolDelete) {
				return it
			}
			continue
		}
		if it.role == role && it.tool == tool && it.result == "" {
			return it
		}
		return nil // results arrive right after their step
	}
	return nil
}

// exitSummary turns run_command output ("exit code N\n...") into "ok" or
// "exit N".
func exitSummary(out string) (string, bool) {
	var code int
	if _, err := fmt.Sscanf(out, "exit code %d", &code); err != nil {
		return "", false
	}
	if code == 0 {
		return "ok", false
	}
	return fmt.Sprintf("exit %d", code), true
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// undoLast reverts the most recent change of this session.
func (m *Model) undoLast() {
	if m.running {
		m.addItem(item{kind: itError, text: "cannot undo while a task is running (esc to interrupt)"})
		return
	}
	if len(m.changes) == 0 {
		m.addItem(item{kind: itInfo, text: "nothing to undo"})
		return
	}
	c := m.changes[len(m.changes)-1]
	wc, err := m.sess.LoadBefore(c)
	if err == nil {
		err = m.opt.WS.Revert(wc)
	}
	if err != nil {
		m.addItem(item{kind: itError, text: "undo failed: " + err.Error()})
		return
	}
	m.sess.Append(journal.Entry{Type: journal.TypeRevert, Seq: c.Seq})
	m.changes = m.changes[:len(m.changes)-1]
	m.rebuildFiles()
	m.addItem(item{kind: itInfo, text: fmt.Sprintf("undone: %s %s", c.Op, c.Path)})
}

func (m *Model) submit() tea.Cmd {
	text := strings.TrimSpace(m.input.Value())
	if text == "" {
		return nil
	}
	m.input.Reset()
	if m.question != nil {
		m.question.Reply <- text
		m.addItem(item{kind: itUser, text: text})
		m.question = nil
		m.layout()
		return nil
	}
	m.history = append(m.history, text)
	m.histIdx = -1
	if strings.HasPrefix(text, "!") {
		cmd := strings.TrimSpace(strings.TrimPrefix(text, "!"))
		if cmd == "" {
			return nil
		}
		s := m.pendingSuggest
		m.pendingSuggest = nil
		return m.runUserCommand(cmd, s)
	}
	if strings.HasPrefix(text, "/") {
		return m.command(text)
	}
	if m.running {
		m.queue = append(m.queue, text)
		m.addItem(item{kind: itInfo, text: "queued: " + oneLineUI(text, 80)})
		return nil
	}
	if m.ag == nil {
		m.addItem(item{kind: itError, text: "no active session"})
		return nil
	}
	m.addItem(item{kind: itUser, text: text})
	return m.runTask(text, nil)
}

func (m *Model) command(text string) tea.Cmd {
	cmd, _, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
	switch cmd {
	case "help", "?":
		m.showHelp = true
	case "quit", "exit", "q":
		return tea.Quit
	case "clear", "new":
		// Clear the conversation: the transcript and what the next task
		// would carry over from the previous one.
		if m.running {
			m.addItem(item{kind: itError, text: "finish or interrupt the current task first"})
			return nil
		}
		if m.ag != nil {
			m.ag.ForgetPrevious()
		}
		m.items, m.plan = nil, nil
		m.refreshChat()
		m.chat.GotoTop()
	case "undo":
		m.undoLast()
	case "diff":
		m.openDiff(len(m.fileChanges) - 1)
	case "changes":
		m.showSide = !m.showSide
		m.layout()
	case "verbose":
		m.verbose = !m.verbose
		m.refreshChat()
	case "model":
		if m.running {
			m.addItem(item{kind: itError, text: "finish or interrupt the current task first"})
			return nil
		}
		m.pickIdx = defaultPick(m.opt.Models, m.opt.Config.Model)
		m.screen = scrModel
	case "config":
		m.addItem(item{kind: itInfo, text: "config: " + config.Path(m.opt.WS.Root)})
	case "jobs":
		m.watchJobs()
		if len(m.jobs) == 0 {
			m.addItem(item{kind: itInfo, text: "no background jobs"})
			return nil
		}
		for _, j := range m.jobs {
			m.addItem(item{kind: itInfo, text: fmt.Sprintf("job %d  %s  ·  %s  ·  progress: %s", j.ID, j.Command, j.Status, prettyPath(j.InfoPath))})
		}
	case "memory":
		b, err := os.ReadFile(m.opt.WS.Root + "/.coder/memory.md")
		if err != nil {
			m.addItem(item{kind: itInfo, text: "no project memory yet"})
		} else {
			m.addItem(item{kind: itInfo, text: strings.TrimSpace(string(b))})
		}
	default:
		m.addItem(item{kind: itError, text: "unknown command /" + cmd + " — try /help"})
	}
	return nil
}

func (m *Model) openDiff(i int) {
	if i < 0 || i >= len(m.fileChanges) {
		m.addItem(item{kind: itInfo, text: "no changes yet"})
		return
	}
	m.diffIdx = i
	m.diffOpen = true
	m.diffView = viewport.New(m.width, max(3, m.height-4))
	m.diffView.SetContent(colorLines(m.fileChanges[i].Diff, colorDiff))
}

func (m *Model) selectModel(name string) tea.Cmd {
	m.opt.Config.Model = name
	if err := config.Save(m.opt.WS.Root, m.opt.Config); err != nil {
		m.addItem(item{kind: itError, text: "could not save config: " + err.Error()})
	}
	if m.ag != nil {
		m.planBudget()
		m.ag.Model, m.ag.NumCtx, m.ag.Threads = name, m.budget.NumCtx, m.budget.NumThread
		m.ag.Config.Model = name
		m.screen = scrMain
		m.addItem(item{kind: itInfo, text: fmt.Sprintf("model: %s, %s context", name, ctxfmt(m.budget.NumCtx))})
		return nil
	}
	if m.opt.Resume != nil {
		m.screen = scrResume
		return nil
	}
	m.screen = scrMain
	m.layout()
	return m.startSession(nil)
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(l) > 120 {
		l = l[:120] + "…"
	}
	return l
}

func oneLineUI(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func kfmt(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprint(n)
}

func ctxfmt(n int) string { return fmt.Sprintf("%dk", n/1024) }

// fileChange is the net change to one file this session: its original
// content (from the first edit's backup) against what is on disk now.
type fileChange struct {
	Path           string
	Op             workspace.Op
	Added, Removed int
	Diff           string
}

// rebuildFiles regroups the per-edit change list by file. Called after
// every change or undo, not on every render.
func (m *Model) rebuildFiles() {
	if m.opt.WS == nil {
		return
	}
	first := map[string]journal.Change{}
	var order []string
	for _, c := range m.changes {
		if _, ok := first[c.Path]; !ok {
			first[c.Path] = c
			order = append(order, c.Path)
		}
	}
	m.fileChanges = m.fileChanges[:0]
	for _, p := range order {
		var before []byte
		if m.sess != nil {
			if wc, err := m.sess.LoadBefore(first[p]); err == nil {
				before = wc.Before
			}
		}
		now := m.opt.WS.Current(p)
		if string(before) == string(now) {
			continue // changed and changed back
		}
		op := workspace.OpModify
		switch {
		case before == nil:
			op = workspace.OpCreate
		case now == nil:
			op = workspace.OpDelete
		}
		diff, add, rem := agent.Diff(p, before, now)
		m.fileChanges = append(m.fileChanges, fileChange{Path: p, Op: op, Added: add, Removed: rem, Diff: diff})
	}
	m.sideIdx = min(m.sideIdx, max(0, len(m.fileChanges)-1))
}
