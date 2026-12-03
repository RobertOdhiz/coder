package agent

// The coder's first message: task, relevant files and symbols, and how to verify.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/RobertOdhiz/coder/internal/index"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

// briefing builds the coder's first message: the task, the code it needs
// (the whole project when it is small, otherwise the explorer's brief and
// the files it read), how to verify, and the current test failure for
// bug-fix tasks.
func (a *Agent) briefing(ctx context.Context, task string, events chan<- Event) (string, error) {
	first := ""
	if a.prevTask != "" {
		// Follow-ups ("now add tests for it") need the previous task.
		first = "PREVIOUS TASK (this session): " + oneLine(a.prevTask, 300) + "\nITS RESULT: " + oneLine(a.prevSummary, 400)
		if len(a.prevFiles) > 0 {
			first += "\nFILES IT CHANGED: " + strings.Join(a.prevFiles, ", ")
		}
		first += "\n\n"
	}
	a.userMu.Lock()
	a.taskRuns = ""
	if len(a.userRuns) > 0 {
		a.taskRuns = strings.Join(a.userRuns, "\n")
		first += "COMMANDS THE USER RAN THEMSELVES (with their output):\n" + a.taskRuns + "\n\n"
		a.userRuns = nil
	}
	a.userMu.Unlock()
	first += "TASK: " + task
	if a.readOnly {
		first += "\n\nINSTRUCTION: the user asked you NOT to change any files. Only read and search, then answer in finish."
	}
	mentioned := a.mentions(task)
	switch a.mode {
	case modeGeneral:
		a.noExplore = true
		return first + "\n\nThis is a general question; it does not need this project's code. Answer it directly with finish now. If the question itself has materially different interpretations, ask a focused follow-up in your response.\n\n" + answerStyle, nil
	case modeQuestion:
		// A question about the code: give what is cheap and relevant, and
		// let the coder look up the rest itself. No explorer pass and no
		// test run.
		a.noExplore = true
		if small := a.smallProject(); small != nil {
			a.lastExplored = small
			if files := a.attachFiles(small); files != "" {
				first += "\n\nPROJECT FILES (the whole project; numbered, between <<<FILE and >>>END):" + files
			}
		} else {
			a.lastExplored = mentioned
			if files := a.attachFiles(mentioned); files != "" {
				first += "\n\nFILES THE USER POINTED TO (numbered; between <<<FILE and >>>END):" + files
			}
			if m := a.projectMap(); m != "" {
				first += "\n\nPROJECT LAYOUT (every directory, what it is for, and its files; these are the only paths that exist):\n" + m
			}
			if a.idx != nil {
				if syms := a.idx.Relevant(task, 10); len(syms) > 0 {
					first += "\n\nDEFINITIONS NAMED IN THE QUESTION (from the symbol index):\n" + index.Format(syms)
				}
			}
		}
		first += "\n\nThis is a question about the project. Answer it with as few tool calls as possible (at most 5): if the layout or code above already answers it, finish right away. Otherwise use find_symbol/read_file for only what you still need. If the question has materially different interpretations that the evidence cannot settle, use ask_user to clarify. Do not change files.\n\n" + answerStyle
		return first, nil
	}
	if small := a.smallProject(); small != nil {
		// Everything fits: an explorer pass would only cost time and add
		// a second-hand summary the coder might trust over the code.
		a.lastExplored = small
		a.noExplore = true
		if files := a.attachFiles(small); files != "" {
			first += "\n\nPROJECT FILES (the whole project; numbered, between <<<FILE and >>>END; no changes have been made yet):" + files
		}
	} else if files := a.attachFiles(mentioned); files != "" {
		a.lastExplored = mentioned
		first += "\n\nFILES THE USER POINTED TO (numbered; between <<<FILE and >>>END):" + files
	} else if reRunTask.MatchString(task) {
		// "run X": nothing to research first.
		a.noExplore = true
	} else if len(a.WS.Files(1)) > 0 {
		// Symbols named in the task tell both agents where to look first.
		hint := ""
		if a.idx != nil {
			if syms := a.idx.Relevant(task, 10); len(syms) > 0 {
				hint = "\n\nDEFINITIONS NAMED IN THE TASK (from the symbol index):\n" + index.Format(syms)
				first += hint
			}
		}
		// Scout the codebase first so the coder starts with a focused
		// brief instead of spending its own context on exploration.
		brief, err := a.explore(ctx, task+hint, events)
		if ctx.Err() != nil {
			return "", errors.New("interrupted")
		}
		a.lastExplored = mergeFiles(a.lastExplored, mentioned)
		if err == nil && brief != "" {
			first += "\n\nEXPLORER NOTES (a read-only agent's description of the code as it is NOW; no changes have been made yet, that is your job):\n" + brief
		}
		if files := a.attachFiles(a.lastExplored); files != "" {
			first += "\n\nCURRENT FILE CONTENTS (numbered; between <<<FILE and >>>END):" + files
		}
	}
	p := a.profile()
	if len(p.Commands) > 0 || len(p.Hints) > 0 {
		first += "\n\nHOW TO VERIFY:"
		if len(p.Commands) > 0 {
			// Backticks, not prose: a sentence's full stop after "./..."
			// gets copied into the command as "./....".
			first += "\n- Build/test commands (run each separately): `" + strings.Join(p.Commands, "`, `") + "`\n- They run automatically when you finish; the task is only accepted if they pass."
		}
		for _, h := range p.Hints {
			first += "\n- " + h
		}
	}
	if out := a.preflight(ctx, task, events); out != "" {
		first += "\n\nCURRENT TEST OUTPUT (before any change):\n" + out
	}
	if ctx.Err() != nil {
		return "", errors.New("interrupted")
	}
	return first, nil
}

// NoteUserCommand records a command the user ran themselves ("!cmd" in
// the interface) so the next task knows about it and its output.
func (a *Agent) NoteUserCommand(cmd string, code int, out string) {
	a.userMu.Lock()
	defer a.userMu.Unlock()
	a.userRuns = append(a.userRuns, fmt.Sprintf("$ %s\nexit code %d\n%s", cmd, code, headTail(strings.TrimSpace(out), 1500)))
	if len(a.userRuns) > 3 {
		a.userRuns = a.userRuns[len(a.userRuns)-3:]
	}
}

// ForgetPrevious drops the follow-up context, so the next task starts
// fresh.
func (a *Agent) ForgetPrevious() {
	a.prevTask, a.prevSummary, a.prevFiles = "", "", nil
	a.userMu.Lock()
	a.userRuns = nil
	a.userMu.Unlock()
}

// ReviewCommandTask is the task coder runs after the user runs a command
// with "!": the output is in the briefing, and coder says what it shows.
func ReviewCommandTask(cmd string, code int) string {
	// Worded as a question about this project, so it is answered
	// read-only (with access to the code) and nothing is changed unasked.
	return fmt.Sprintf("Explain what the output of the command I just ran in this project, `%s` (exit code %d), shows. "+
		"If it succeeded and nothing looks wrong, say so briefly and finish without looking anything up. "+
		"If something failed or looks wrong, say what the cause is (look at the code it points to) and how it could be solved, and offer to do it. Do not change files.", cmd, code)
}

// refreshIndex loads the symbol index on first use and re-parses files
// changed since the last task (including edits made outside coder).
func (a *Agent) refreshIndex(events chan<- Event) {
	if a.idx == nil {
		a.idx = index.Load(a.WS.Root)
	}
	files := a.WS.Files(20000)
	if len(files) > 500 {
		events <- EvStatus{Text: "indexing"}
	}
	a.idx.Update(files)
}

// answerStyle tells the coder how to write an answer for a person.
const answerStyle = `HOW TO WRITE THE ANSWER (in finish.message, as markdown; it is shown rendered, like a README):
1. Start with a one or two sentence direct answer.
2. Then explain in detail, under "## " headings for each part. Use numbered steps for anything the user has to do and bullets for lists; a table where you compare things.
3. Put file names, paths, functions, types, flags and commands in inline code, e.g. ` + "`internal/update/update.go`" + `, ` + "`Verify`" + `.
4. When the answer is about structure, draw the folders as a tree in a fenced text block, one line per folder or file with what it is for:
` + "```text" + `
internal/
├── agent/     the tool-using loop
└── update/    release download and signature checks
` + "```" + `
5. Quote key code in fenced blocks with the language (` + "```go" + `) and say where it is, e.g. calc.py:2.
6. End when the question is answered.
Be thorough: cover every part of the question. Do not repeat yourself.`

var reRunTask = regexp.MustCompile(`(?i)^\s*(please\s+)?(run|execute|start)\b`)

var reMention = regexp.MustCompile(`(?:^|\s)@([^\s@,;:'"()]+)`)

// mentions returns the existing files referenced in text as @path.
func (a *Agent) mentions(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range reMention.FindAllStringSubmatch(text, -1) {
		p := strings.TrimRight(m[1], ".!?")
		_, rel, err := a.WS.Resolve(p)
		if err != nil || seen[rel] || a.WS.Current(rel) == nil {
			continue
		}
		seen[rel] = true
		out = append(out, rel)
	}
	return out
}

func mergeFiles(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range append(append([]string{}, a...), b...) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// smallProject returns all files when the whole project fits comfortably
// in the prompt, else nil.
func (a *Agent) smallProject() []string {
	const maxFiles = 12
	files := a.WS.Files(maxFiles + 1)
	if len(files) == 0 || len(files) > maxFiles {
		return nil
	}
	budget, total := a.outputCap(12*1024), 0
	var out []string
	for _, f := range files {
		b, _, err := a.WS.ReadFile(f)
		if err != nil {
			continue // binaries etc. are listed in the tree anyway
		}
		total += len(b) + len(b)/4 // numbering overhead
		if total > budget {
			return nil
		}
		out = append(out, f)
	}
	return out
}

// explore runs the read-only explorer role on a question and returns only
// its final report; everything it read is discarded afterwards.
func (a *Agent) explore(ctx context.Context, question string, events chan<- Event) (string, error) {
	tree, _ := a.WS.Tree(".", treeLimit)
	system := ollama.Message{Role: "system", Content: explorerRole.systemPrompt(tree, a.loadMemory())}
	hist := []turn{{msg: ollama.Message{Role: "user", Content: "The coding agent has been asked:\n\"" + question +
		"\"\nResearch the codebase so it can do this. Do not do it yourself; report what the code looks like now."}}}
	a.filesRead = map[string]bool{}
	exploreCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	report, err := a.loop(exploreCtx, explorerRole, system, hist, events)
	if ctx.Err() == nil && errors.Is(exploreCtx.Err(), context.DeadlineExceeded) {
		events <- EvStatus{Text: "explorer timed out; continuing with the available evidence"}
		report, err = "The explorer reached its time limit. Use the project tree and look up only what you still need.", nil
	}
	a.lastExplored = a.lastExplored[:0]
	for f := range a.filesRead {
		a.lastExplored = append(a.lastExplored, f)
	}
	sort.Strings(a.lastExplored)
	a.filesRead = nil
	if err == nil && len(a.lastExplored) > 0 {
		report += "\n(Files the explorer read: " + strings.Join(a.lastExplored, ", ") + ")"
	}
	return report, err
}

// attachFiles returns the current content of small files the explorer
// read, so the coder can copy exact lines for edit_file instead of
// guessing from a summary. Bounded to ~a quarter of the context window.
func (a *Agent) attachFiles(paths []string) string {
	const perFile = 6 * 1024
	budget := a.outputCap(16 * 1024)
	var sb strings.Builder
	for _, p := range paths {
		b, rel, err := a.WS.ReadFile(p)
		if err != nil || len(b) > perFile || sb.Len()+len(b) > budget {
			continue
		}
		fmt.Fprintf(&sb, "\n<<<FILE %s\n%s>>>END %s\n", rel, workspace.Numbered(b), rel)
	}
	return sb.String()
}
