package agent

// Guards against small-model failure modes: false claims, loops and plan ticks without evidence.

import (
	"encoding/json"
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
