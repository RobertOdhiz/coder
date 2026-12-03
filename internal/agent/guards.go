package agent

// Guards against small-model failure modes: false claims, loops and plan ticks without evidence.

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/RobertOdhiz/coder/internal/journal"
)

// planFromHistory restores the latest checklist from a resumed conversation.
func planFromHistory(msgs []journal.Entry) []PlanItem {
	var plan []PlanItem
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		var act Action
		if json.Unmarshal([]byte(m.Content), &act) == nil && act.Tool == ToolPlan {
			if items := parsePlan(act.Content); len(items) > 0 {
				plan = items
			}
		}
	}
	return plan
}

var reNeedsChange = regexp.MustCompile(`(?i)\b(fix|add|rename|write|create|implement|change|update|remove|delete|refactor|replace|move|convert)\b`)

var reQuestion = regexp.MustCompile(`(?i)^(please\s+)?(explain|what|why|how|where|when|which|who|describe|show|list|tell|summari[sz]e|review|does|do|is|are|can|could|should)\b`)

// needsChange reports whether a task is a request to modify code rather
// than a question.
func needsChange(task string) bool {
	t := strings.TrimSpace(task)
	if strings.HasSuffix(t, "?") || reQuestion.MatchString(t) {
		return false
	}
	return reNeedsChange.MatchString(t)
}

// claimsChange reports whether a finish message asserts that work was done.
func claimsChange(msg string) bool {
	m := strings.ToLower(msg)
	for _, w := range []string{"fixed", "created", "added", "updated", "modified", "changed", "implemented", "wrote", "renamed", "removed", "deleted", "refactored"} {
		if strings.Contains(m, w) {
			return true
		}
	}
	return false
}

var (
	reEditTool = regexp.MustCompile(`"tool"\s*:\s*"edit_file"`)
	rePath     = regexp.MustCompile(`"path"\s*:\s*"((?:[^"\\]|\\.)*)"`)
)

// runaway inspects a reply while it streams and explains why it should be
// cut short, e.g. an edit "search" longer than the file it targets (the
// model is inventing code rather than copying it).
func (a *Agent) runaway(partial string) string {
	if len(partial) < 1500 || !reEditTool.MatchString(partial) {
		return ""
	}
	i := strings.Index(partial, `"search"`)
	if i < 0 {
		return ""
	}
	size := 0
	if m := rePath.FindStringSubmatch(partial); m != nil {
		size = len(a.WS.Current(m[1]))
	}
	if len(partial)-i > size+600 {
		return "your search text grew longer than the file itself, so you were inventing code. Use start_line/end_line with the numbered file view instead"
	}
	return ""
}

// cycle returns k (2 or 3) when the last 3k signatures are the same k
// actions repeated three times, else 0. Period 1 is handled by the
// consecutive-repeat guard.
func cycle(sigs []string) int {
	for k := 2; k <= 3; k++ {
		n := len(sigs)
		if n < 3*k {
			continue
		}
		ok := true
		for i := n - 2*k; i < n && ok; i++ {
			ok = sigs[i] == sigs[i-k]
		}
		if ok {
			return k
		}
	}
	return 0
}

var (
	reChangeStep = regexp.MustCompile(`(?i)\b(add|create|write|implement|fix|update|export|modify|change|rename|remove|delete|refactor|replace|move|define)\b`)
	reRunStep    = regexp.MustCompile(`(?i)\b(test|tests|run|verify|check|build)\b`)
)

func wasDone(plan []PlanItem, text string) bool {
	for _, p := range plan {
		if p.Text == text {
			return p.Done
		}
	}
	return false
}

var (
	reDefName     = regexp.MustCompile(`(?m)^\s*(?:export\s+)?(?:async\s+)?(?:def|class|function|func(?:\s*\([^)]*\))?)\s+([A-Za-z_$][\w$]*)`)
	reRemovalTask = regexp.MustCompile(`(?i)\b(remove|delete|drop|rewrite|replace|rename|refactor|clean ?up|simplify|merge|restructure)\b`)
)

// lostDefinitions lists functions and classes in before that are missing
// from after, i.e. what a whole-file rewrite would silently delete.
func lostDefinitions(before, after []byte) []string {
	now := map[string]bool{}
	for _, m := range reDefName.FindAllSubmatch(after, -1) {
		now[string(m[1])] = true
	}
	var lost []string
	seen := map[string]bool{}
	for _, m := range reDefName.FindAllSubmatch(before, -1) {
		n := string(m[1])
		if !now[n] && !seen[n] {
			seen[n] = true
			lost = append(lost, n)
		}
	}
	return lost
}

var reReadOnly = regexp.MustCompile(`(?i)\b(don'?t|do not|never|without|no need to)\s+(change|changing|modify|modifying|edit|editing|touch|touching|write|writing|alter|altering|update|updating)\b|\bread[- ]only\b|\bno (code )?changes\b|^\s*(just|only)\s+(explain|answer|tell|describe|review|look|show)\b`)

// readOnlyTask reports whether the user asked for no file changes.
func readOnlyTask(task string) bool { return reReadOnly.MatchString(task) }

// report assembles the coder's final message from its structured finish:
// what it did (or the answer), what it could not do, what it was unsure
// about, and what should happen next. Empty sections are left out.
//
// checks are facts recorded by coder itself (tests that ran and passed,
// the reviewer's verdict), so the report never relies on the model's
// claims about verification.
func report(msg string, act Action, checks []string) string {
	var sb strings.Builder
	sb.WriteString(strings.TrimSpace(msg))
	if len(checks) > 0 {
		sb.WriteString("\n\n**Checked:** " + strings.Join(checks, ", "))
	}
	for _, s := range []struct{ label, text string }{
		{"Not done", act.NotDone},
		{"Unsure about", act.Unsure},
		{"Next", act.Next},
	} {
		if t := strings.TrimSpace(s.text); !emptyField(t) {
			sb.WriteString("\n\n**" + s.label + ":** " + t)
		}
	}
	return sb.String()
}

func emptyField(s string) bool {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(s), ".!")) {
	case "", "none", "n/a", "na", "nothing", "no", "-", "nil", "null", "none so far", "nothing else":
		return true
	}
	return false
}

var (
	// path:line, "line N", or a code block.
	reCitation = regexp.MustCompile("[\\w./-]+\\.\\w+:\\d+|\\blines? \\d+|```")
	reQuoted   = regexp.MustCompile("`([^`]+)`")
)

// isQuestion reports whether the task asks something rather than asking
// for a change.
func isQuestion(task string) bool {
	t := strings.TrimSpace(task)
	return strings.Contains(t, "?") || reQuestion.MatchString(t) || readOnlyTask(t)
}

// cites reports whether an answer points at code: path:line, "line N" or
// a quoted snippet.
func cites(msg string) bool {
	if reCitation.MatchString(msg) {
		return true
	}
	// A quoted fragment counts only if it looks like code, not a name.
	for _, m := range reQuoted.FindAllStringSubmatch(msg, -1) {
		if strings.ContainsAny(m[1], " =()+*<>") {
			return true
		}
	}
	return false
}

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// taskMode says what kind of request a task is, which decides the tools
// and checks it gets.
type taskMode int

const (
	modeChange   taskMode = iota // change the code: every tool and check
	modeQuestion                 // a question about this project: read-only tools
	modeGeneral                  // a general question: answer directly, no tools
)

var (
	rePolite      = regexp.MustCompile(`(?i)^(?:(?:please\s+)?(?:can|could|would|will)\s+you\s+)?(?:please\s+)?`)
	reWh          = regexp.MustCompile(`(?i)^(what|why|how|where|when|which|who|whose|explain|describe|tell me|show|list|review|summari[sz]e|is|are|does|do|did|should|would|can i|could i|what's|whats|i (?:want|would like) to (?:know|understand))\b`)
	reChangeLead  = regexp.MustCompile(`(?i)^(?:(?:now|then|also|please|help me|i want you to)\s+)*(?:fix|add|rename|write|create|implement|change|update|remove|delete|refactor|replace|move|convert|run|execute)\b`)
	reProjectRef  = regexp.MustCompile(`(?i)\b(this|our|my|the) (project|code|codebase|repo|repository|app|application|module|package|file|folder|function|class|test|tests|service|api|script)s?\b|\bhere\b|\bin (this|the) (project|repo|code)|^(?:please\s+)?list (?:the )?(?:files|directories)\b`)
	reRunWords    = regexp.MustCompile(`(?i)\b(run|running|execute|test|tests|build|compile|benchmark|pass|passing|fail|failing)\b`)
	reFileishWord = regexp.MustCompile(`[\w-]+\.[a-z]{1,5}\b`)
)

// classify decides the mode of a task. A request to change something
// ("fix…", "can you add…?") is a change even when phrased as a question;
// a question that names nothing in the project is general.
func (a *Agent) classify(task string) taskMode {
	t := strings.TrimSpace(task)
	request := strings.TrimSpace(rePolite.ReplaceAllString(t, ""))
	if !readOnlyTask(t) {
		switch {
		case reChangeLead.MatchString(request):
			return modeChange
		case reWh.MatchString(request), strings.HasSuffix(t, "?"):
		default:
			return modeChange
		}
	}
	if a.refersToProject(t) {
		return modeQuestion
	}
	return modeGeneral
}

// refersToProject reports whether a question is about this project's
// code: it @mentions a file, names a file or a symbol that exists here,
// or says "this code", "our app" and the like.
func (a *Agent) refersToProject(t string) bool {
	if len(a.mentions(t)) > 0 || reProjectRef.MatchString(t) {
		return true
	}
	if a.idx != nil && len(a.idx.Relevant(t, 1)) > 0 {
		return true
	}
	// Words that are part of a name in this project ("discount" in
	// apply_discount, "pricing" in pricing.py) mean the question is about it.
	parts := a.nameParts()
	for _, w := range reIdentWord.FindAllString(strings.ToLower(t), -1) {
		if len(w) >= 4 && !commonWords[w] && parts[w] {
			return true
		}
	}
	names := map[string]bool{}
	for _, f := range a.WS.Files(5000) {
		names[strings.ToLower(f)] = true
		names[strings.ToLower(filepath.Base(f))] = true
	}
	for _, w := range reFileishWord.FindAllString(strings.ToLower(t), -1) {
		if names[w] {
			return true
		}
	}
	return false
}

// modeTools is the tool set for a mode.
func modeTools(m taskMode, task string, all []string) []string {
	switch m {
	case modeGeneral:
		return []string{ToolFinish}
	case modeQuestion:
		tools := []string{ToolFind, ToolSearch, ToolRead, ToolList, ToolAsk}
		if reRunWords.MatchString(task) {
			tools = append(tools, ToolRun, ToolCheckJob)
		}
		return append(tools, ToolFinish)
	}
	return all
}

var (
	reIdentWord = regexp.MustCompile(`[a-z][a-z0-9]+`)
	reCamel     = regexp.MustCompile(`[A-Z]?[a-z0-9]+|[A-Z]+(?:[A-Z][a-z]|$)`)
)

// commonWords are too generic to tie a question to this project.
var commonWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`what when where which that this with from into does have will would could should
		there their about difference between explain work works working used using code file files function functions
		class method main test tests type types value values string list error errors return returns make data`) {
		commonWords[w] = true
	}
}

// nameParts splits every symbol and file name in the project into its
// lower-case words (snake_case, camelCase, file stems).
func (a *Agent) nameParts() map[string]bool {
	parts := map[string]bool{}
	add := func(name string) {
		for _, piece := range strings.FieldsFunc(name, func(r rune) bool { return r == '_' || r == '-' || r == '.' || r == '/' }) {
			for _, w := range reCamel.FindAllString(piece, -1) {
				parts[strings.ToLower(w)] = true
			}
		}
	}
	for _, f := range a.WS.Files(5000) {
		add(strings.TrimSuffix(f, filepath.Ext(f)))
	}
	if a.idx != nil {
		for _, s := range a.idx.All() {
			add(s)
		}
	}
	return parts
}

var (
	reOptLead = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)]|[a-z][.)])\s*`)
	reOptSep  = regexp.MustCompile(`\s+(?:—|–|-{1,2})\s+|:\s+`)
	reRecTag  = regexp.MustCompile(`(?i)\s*[(\[]\s*recommended\s*[)\]]\s*`)
)

// ParseOptions reads ask_user options, one per line as "choice — why".
// The first option is the recommended one unless another is marked
// "(recommended)". Filler such as "None" or "Other" is dropped; "none"
// alone means an open question.
func ParseOptions(s string) []Option {
	var out []Option
	rec := -1
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(reOptLead.ReplaceAllString(l, ""))
		if l == "" || emptyField(l) {
			continue
		}
		if reRecTag.MatchString(l) {
			rec = len(out)
			l = strings.TrimSpace(reRecTag.ReplaceAllString(l, " "))
		}
		label, why := l, ""
		if loc := reOptSep.FindStringIndex(l); loc != nil && loc[0] > 0 {
			label, why = strings.TrimSpace(l[:loc[0]]), strings.TrimSpace(l[loc[1]:])
		}
		if label == "" || fillerOption(label) {
			continue // "None", "Other": the user can always type an answer
		}
		out = append(out, Option{Label: label, Why: why})
		if len(out) == 6 {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	if rec < 0 || rec >= len(out) {
		rec = 0
	}
	out[rec].Recommended = true
	return out
}

func fillerOption(label string) bool {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(label), ".!")) {
	case "none", "other", "no preference", "something else", "n/a", "not sure", "i don't know", "skip", "neither":
		return true
	}
	return false
}

func isYes(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "yes", "y", "true", "multi", "multiple":
		return true
	}
	return false
}
