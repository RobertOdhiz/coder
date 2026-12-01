package agent

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
)

// Tool names the model may choose.
const (
	ToolList     = "list_dir"
	ToolRead     = "read_file"
	ToolSearch   = "search"
	ToolWrite    = "write_file"
	ToolEdit     = "edit_file"
	ToolDelete   = "delete_file"
	ToolRun      = "run_command"
	ToolExplore  = "explore"
	ToolPlan     = "update_plan"
	ToolAsk      = "ask_user"
	ToolFinish   = "finish"
	ToolFind     = "find_symbol"
	ToolCheckJob = "check_job"
	ToolSuggest  = "suggest_command"
)

var toolDocs = map[string]string{
	ToolList:     `list_dir [path]: list files under a directory ("." for project root).`,
	ToolRead:     `read_file [path]: read a file.`,
	ToolSearch:   `search [pattern]: regex search across project files; returns file:line matches.`,
	ToolFind:     `find_symbol [pattern]: look up where a function, method, class or type is defined, by name or part of a name (e.g. "parse_age" or "Reverse"); returns file:line and the definition line. Faster and more exact than search.`,
	ToolWrite:    `write_file [path, content]: create a new file or fully replace a small file. content is the COMPLETE file.`,
	ToolEdit:     `edit_file [path, lines, replace]: replace the given lines of the numbered file view with replace. lines is "N" or "N-M" (e.g. "2" or "4-7"); "insert N" inserts before line N without removing anything; "append" adds to the end of the file. replace is plain code without line numbers. Example: {"thought":"fix sum","tool":"edit_file","path":"app.py","lines":"2","replace":"    return a + b"}. Prefer this over write_file for existing files.`,
	ToolDelete:   `delete_file [path]: delete a file.`,
	ToolRun:      `run_command [command]: run a shell command in the project root (build, test, lint). Non-interactive only. Commands run in a sandbox: no network, and they cannot change project code (use edit_file/write_file for that). A command still running after 30s continues in the background.`,
	ToolCheckJob: `check_job [message]: get the result of a background job (message = its number, e.g. "1"). Waits up to a minute; do other independent work first instead of calling it repeatedly.`,
	ToolPlan:     `update_plan [content]: set your checklist, one step per line as "- [ ] step" or "- [x] step" when done. Send the whole list each time.`,
	ToolAsk:      `ask_user [message, options, multi]: ask the user to decide something you cannot settle from the code: a choice between real alternatives with different outcomes. message = the question. options = one choice per line as "choice — why", your recommended choice FIRST (or "none" for an open question). multi = "yes" if several choices can be combined, else "no". The user can also type their own answer. Never ask about things you can find in the code.`,
	ToolSuggest:  `suggest_command [command, message]: ask the user to run a command themselves, in their own terminal, for what you cannot or should not do: anything needing sudo/admin rights, logging in, network access the sandbox blocks, installing system software. message = why it is needed. You receive the command's output if they run it. Use it only when truly needed.`,
	ToolExplore:  `explore [message]: ask the explorer agent a question about the codebase (e.g. "where is auth handled?"). It searches and reads files for you and returns a short report. Cheaper than reading many files yourself.`,
}

// Action is the single JSON object the model returns each step. A flat
// shape (no nested args) is markedly more reliable for small models.
type Action struct {
	Thought string `json:"thought"`
	Tool    string `json:"tool"`
	Path    string `json:"path,omitempty"`
	Content string `json:"content,omitempty"`
	Search  string `json:"search,omitempty"`
	Replace string `json:"replace,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	Command string `json:"command,omitempty"`
	Message string `json:"message,omitempty"`
	Lines   string `json:"lines,omitempty"`
	Options string `json:"options,omitempty"` // ask_user: one choice per line, "choice — why"
	Multi   string `json:"multi,omitempty"`   // ask_user: "yes" if several may be chosen

	// The coder's final report, beyond Message (what was done or the answer).
	NotDone string `json:"not_done,omitempty"`
	Unsure  string `json:"unsure,omitempty"`
	Next    string `json:"next,omitempty"`

	hasReplace bool // "replace" was present in the reply (even if empty)
}

// toolFields lists the fields each tool requires, in the order the model
// should write them.
var toolFields = map[string][]string{
	ToolList:     {"path"},
	ToolRead:     {"path"},
	ToolSearch:   {"pattern"},
	ToolFind:     {"pattern"},
	ToolWrite:    {"path", "content"},
	ToolEdit:     {"path", "lines", "replace"},
	ToolDelete:   {"path"},
	ToolRun:      {"command"},
	ToolPlan:     {"content"},
	ToolAsk:      {"message", "options", "multi"},
	ToolSuggest:  {"command", "message"},
	ToolExplore:  {"message"},
	ToolFinish:   {"message"},
	ToolCheckJob: {"message"},
}

// schemaFor constrains model output via Ollama's `format` field: one
// branch per tool the role may use, each with that tool's fields required.
// The grammar then makes a forbidden tool or a missing field (such as an
// edit without "lines") impossible to generate.
// finishFields, if given, replaces the finish tool's fields (the coder's
// structured final report).
func schemaFor(tools []string, finishFields ...string) json.RawMessage {
	var sb strings.Builder
	sb.WriteString(`{"anyOf":[`)
	for i, t := range tools {
		if i > 0 {
			sb.WriteByte(',')
		}
		fields := toolFields[t]
		if t == ToolFinish && len(finishFields) > 0 {
			fields = finishFields
		}
		tb, _ := json.Marshal(t)
		// Built by hand: property order matters to the grammar and
		// json.Marshal would sort the keys.
		sb.WriteString(`{"type":"object","properties":{"thought":{"type":"string"},"tool":{"const":` + string(tb) + `}`)
		for _, f := range fields {
			sb.WriteString(`,"` + f + `":{"type":"string"}`)
		}
		req, _ := json.Marshal(append([]string{"thought", "tool"}, fields...))
		sb.WriteString(`},"required":` + string(req) + `}`)
	}
	sb.WriteString(`]}`)
	return json.RawMessage(sb.String())
}

// role is one specialised agent: its instructions, allowed tools and
// step budget. All roles share the single loaded model.
type role struct {
	name     string
	intro    string
	rules    string
	finish   string   // how to use the finish tool, after "- finish "
	report   []string // finish fields, if not just "message"
	tools    []string
	maxSteps int
	journal  bool // persist conversation for crash resume
	schema   json.RawMessage
}

func (r *role) allows(tool string) bool {
	for _, t := range r.tools {
		if t == tool {
			return true
		}
	}
	return false
}

func newRole(r role) *role {
	r.schema = schemaFor(r.tools, r.report...)
	return &r
}

var coderRole = newRole(role{
	name:  "coder",
	intro: "You are coder, an expert software engineer working inside the user's project folder.",
	rules: `- For any task with more than one step, first call update_plan. Mark each step [x] as soon as it is done. Do not finish with open steps.
- Do only what was asked. No unrelated refactors, features or files.
- Edit using line numbers ("lines") from CURRENT FILE CONTENTS or the latest read_file result. Line numbers shift after an edit: re-read before editing the same file again.
- Follow the project's conventions and the standard layout for its language/framework.
- Tests go in separate test files following the language convention (x_test.go, test_x.py, x.test.js), never inside source files.
- After each edit the result shows the edited lines and a syntax check. If they are wrong, fix them immediately.
- Verify your work with the commands in HOW TO VERIFY, and fix what you broke. A tester runs them when you finish and rejects failures.
- Security: validate input; never hard-code secrets (use env vars/config); use parameterized queries; avoid shell/SQL/path injection; safe defaults; least privilege.
- Data: store data in the proper place (database, config, files) with migrations/transactions where relevant; never delete or overwrite user data without asking.
- Errors: handle them explicitly; no silent failures.
- Docs: comment non-obvious logic and public APIs; keep existing README/docs accurate when behaviour changes. Do NOT create new .md files unless asked (a README for a brand-new project is fine).
- Never install packages or tools (pip, npm, brew, apt...) or edit dependency files (package.json, go.mod, requirements.txt, Cargo.toml) unless the task needs it; use what is already available.
- Only write tests when the task asks for them or the project already has tests. Otherwise check your change with a quick command.
- Use ask_user rarely: only for a decision that changes the outcome and that neither the task nor the code settles (e.g. which storage to use, whether to delete user data, adding a new dependency or service, a security-sensitive choice). Give options with your recommendation first. Never ask about something you can find in the code or reasonably decide yourself; decide, and mention the assumption in "unsure".
- Follow the user's instructions exactly. If they say not to change files, only read, search and answer. If they ask for a change, make it.
- When the request is a question, investigate with find_symbol/search/read_file, then answer it in finish.message from what you found: explain how it works, quote the key line(s) and say where they are, e.g. "return a + b" (calc.py:2). Do not change files to answer a question.
- Your finish report must be honest: never claim something was done or tested unless a result above shows it.`,
	finish: `[message, not_done, unsure, next]: end the task with a report for the user.
  message = what you did and why, or for a question the answer based on what you found, quoting the key code and where it is (e.g. calc.py:2).
  not_done = anything you could not do, and why.
  unsure = anything you were unsure or confused about, or had to assume.
  next = what should happen next, and at least one concrete suggestion (never "none").
  Write "none" for not_done or unsure when there is nothing to say.`,
	report:  []string{"message", "not_done", "unsure", "next"},
	tools:   []string{ToolPlan, ToolExplore, ToolFind, ToolList, ToolRead, ToolSearch, ToolWrite, ToolEdit, ToolDelete, ToolRun, ToolCheckJob, ToolAsk, ToolSuggest, ToolFinish},
	journal: true,
})

var explorerRole = newRole(role{
	name:  "explorer",
	intro: "You are the explorer, a fast read-only research agent. Another agent will use your report to do a coding task, so find exactly what it needs and nothing more.",
	rules: `- Use find_symbol to locate definitions by name, search for other text, then read only the files that matter.
- Be efficient: usually 2-6 tool calls are enough. Do not read every file.
- If the project is empty or has nothing relevant, finish immediately and say so.
- You cannot change files.`,
	finish:   `[message]: end your work. message = a concise report (under 250 words): relevant file paths, the key functions/types and where they are, short verbatim snippets of lines likely to be edited, and conventions observed (language, framework, test setup, layout).`,
	tools:    []string{ToolFind, ToolSearch, ToolRead, ToolList, ToolFinish},
	maxSteps: 8,
})

const promptTemplate = `%s
You act by choosing exactly ONE tool per reply, as a JSON object. You will receive the tool's result, then choose the next tool.

TOOLS (fields to fill in brackets):
%s
- finish %s

RULES:
- Always fill "thought" with one or two short sentences of reasoning.
- Paths are relative to the project root. Never touch .git or .coder.
- If a tool returns an error, adjust; do not repeat the same failing call.
%s

ENVIRONMENT: %s/%s
PROJECT FILES:
%s%s`

func (r *role) systemPrompt(tree, memory string) string {
	var tools strings.Builder
	for _, t := range r.tools {
		if d, ok := toolDocs[t]; ok {
			tools.WriteString("- " + d + "\n")
		}
	}
	mem := ""
	if strings.TrimSpace(memory) != "" {
		mem = "\nPROJECT MEMORY (notes from earlier sessions):\n" + memory
	}
	return fmt.Sprintf(promptTemplate, r.intro, strings.TrimRight(tools.String(), "\n"), r.finish,
		r.rules, runtime.GOOS, runtime.GOARCH, tree, mem)
}
