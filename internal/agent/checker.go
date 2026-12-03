package agent

// The checker agent guards reading and answering:
//
//   - Before a read or list runs, it checks the request deterministically:
//     a path that does not exist gets the closest real paths, and a file
//     read before gets a reminder of what is in it plus files not yet
//     read, so a small model moves on instead of re-reading.
//   - After a question is answered, it checks the answer: cited files and
//     lines must exist, and a model pass compares the claims with the
//     files that were actually read.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

const checkerName = "checker"

// guardLookup checks a read_file or list_dir before it runs. It returns
// handled=true with the result to give the model instead of running it.
func (a *Agent) guardLookup(act Action, repeated bool, events chan<- Event) (out string, err error, handled bool) {
	if act.Tool != ToolRead && act.Tool != ToolList {
		return "", nil, false
	}
	p := strings.TrimSpace(act.Path)
	if p == "" {
		p = "."
	}
	abs, rel, rerr := a.WS.Resolve(p)
	if rerr != nil {
		return "", nil, false // the tool reports bad paths itself
	}
	if _, serr := os.Stat(abs); serr != nil {
		near := a.closestPaths(rel, 5)
		msg := rel + " does not exist"
		if len(near) > 0 {
			msg += ". Existing paths with a similar name: " + strings.Join(near, ", ")
		}
		msg += ". Use only paths from the PROJECT LAYOUT or a list_dir result."
		events <- EvStep{Role: checkerName, Action: act, Summary: "no such path: " + rel}
		return "", fmt.Errorf("%s", msg), true
	}
	if !repeated {
		return "", nil, false
	}
	var b strings.Builder
	verb := "read"
	if act.Tool == ToolList {
		verb = "listed"
	}
	fmt.Fprintf(&b, "You already %s %s earlier in this task and it has not changed; it was not %s again.", verb, rel, verb)
	if act.Tool == ToolRead && a.idx != nil {
		if syms := a.idx.InFile(rel); len(syms) > 0 {
			b.WriteString(" It defines:")
			for i, s := range syms {
				if i == 15 {
					b.WriteString("\n  …")
					break
				}
				fmt.Fprintf(&b, "\n  %s:%d %s %s", rel, s.Line, s.Kind, s.Name)
			}
		}
	}
	if unread := a.unreadNear(rel, 6); len(unread) > 0 {
		b.WriteString("\nFiles nearby you have not read: " + strings.Join(unread, ", ") + ".")
	}
	if a.mode != modeChange {
		// A question that re-reads is stuck: offer only finish, with the
		// code it needs in front of it.
		a.answerNow = true
		b.WriteString("\nAnswer now with finish; it is the only tool left.")
		if ev := a.evidence(act.Thought, a.outputCap(4000)); ev != "" {
			b.WriteString("\n\nTHE CODE YOU ALREADY READ (quote from these lines and cite them as path:line):\n" + ev)
		}
	} else {
		b.WriteString("\nRead something new, or answer with finish from what you have.")
	}
	events <- EvStep{Role: checkerName, Action: act, Summary: "already read " + rel}
	return b.String(), nil, true
}

// closestPaths ranks project files and directories by similarity to a
// missing path: same base name first, then shared name parts.
func (a *Agent) closestPaths(missing string, n int) []string {
	base := strings.ToLower(path.Base(missing))
	stem := strings.TrimSuffix(base, path.Ext(base))
	dir := path.Dir(missing)
	type cand struct {
		p     string
		score int
	}
	seen := map[string]bool{}
	var cs []cand
	add := func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		lp := strings.ToLower(p)
		s := 0
		switch {
		case strings.ToLower(path.Base(p)) == base:
			s = 100
		case strings.Contains(strings.ToLower(path.Base(p)), stem) && stem != "":
			s = 60
		case strings.Contains(lp, stem) && len(stem) > 2:
			s = 40
		}
		if path.Dir(p) == dir {
			s += 20
		}
		if s > 0 {
			cs = append(cs, cand{p, s})
		}
	}
	for _, f := range a.WS.Files(mapMaxFiles) {
		add(f)
		for d := path.Dir(f); d != "." && d != "/"; d = path.Dir(d) {
			add(d + "/")
		}
	}
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].score != cs[j].score {
			return cs[i].score > cs[j].score
		}
		return cs[i].p < cs[j].p
	})
	var out []string
	for i := 0; i < len(cs) && i < n; i++ {
		out = append(out, cs[i].p)
	}
	return out
}

// unreadNear lists files in the same directory (then its parent) that
// have not been read in this task.
func (a *Agent) unreadNear(rel string, n int) []string {
	read := map[string]bool{}
	for _, p := range a.readPaths {
		read[p] = true
	}
	dir := path.Dir(rel)
	var same, other []string
	for _, f := range a.WS.Files(mapMaxFiles) {
		if read[f] || f == rel || strings.HasSuffix(f, "_test.go") {
			continue
		}
		switch {
		case path.Dir(f) == dir:
			same = append(same, f)
		case path.Dir(path.Dir(f)) == path.Dir(dir) || path.Dir(f) == path.Dir(dir):
			other = append(other, f)
		}
	}
	out := append(same, other...)
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// noteRead remembers a file read in this task, for the checker.
func (a *Agent) noteRead(p string) {
	_, rel, err := a.WS.Resolve(p)
	if err != nil {
		return
	}
	for _, r := range a.readPaths {
		if r == rel {
			return
		}
	}
	a.readPaths = append(a.readPaths, rel)
}

// ---- answer check -------------------------------------------------------

var reCited = regexp.MustCompile("(?:`|\\(|\\s|^)((?:[\\w.-]+/)*[\\w.-]+\\.[A-Za-z0-9]{1,5})(?::(\\d+))?")

// citationProblems finds cited files that do not exist and line numbers
// past the end of their file.
func (a *Agent) citationProblems(answer string) []string {
	var probs []string
	seen := map[string]bool{}
	for _, m := range reCited.FindAllStringSubmatch(answer, -1) {
		p, line := m[1], m[2]
		if seen[m[0]] || !strings.Contains(p, "/") && line == "" {
			continue // a bare word like "e.g." or "main.go" without a line is too ambiguous
		}
		seen[m[0]] = true
		data, rel, err := a.WS.ReadFile(p)
		if err != nil {
			if near := a.closestPaths(p, 1); len(near) > 0 && line == "" && strings.HasSuffix(near[0], "/"+path.Base(p)) {
				probs = append(probs, fmt.Sprintf("%s does not exist (did you mean %s?)", p, near[0]))
			} else {
				probs = append(probs, p+" does not exist")
			}
			continue
		}
		if n, _ := strconv.Atoi(line); n > 0 {
			if lines := strings.Count(string(data), "\n") + 1; n > lines {
				probs = append(probs, fmt.Sprintf("%s:%d is past the end of the file (%d lines)", rel, n, lines))
			}
		}
	}
	return probs
}

var checkSchema = json.RawMessage(`{"type":"object","properties":{"answers_question":{"type":"boolean"},"unsupported":{"type":"string"},"ok":{"type":"boolean"}},"required":["answers_question","unsupported","ok"]}`)

const checkPrompt = `You check an answer to a question about a code project. Compare the ANSWER with the EVIDENCE (the project layout and the files that were read). Do not use outside knowledge about what the project might contain.

Reply with JSON:
- "answers_question": true if the answer actually answers the QUESTION (not just "I will look at X").
- "unsupported": the specific claims that the EVIDENCE contradicts or does not show (wrong file, wrong function, invented feature), or "" if none. Be brief and specific.
- "ok": true if it answers the question and nothing important is unsupported.
Minor wording or style issues are fine; only flag what is wrong or missing.`

type answerCheck struct {
	AnswersQuestion bool   `json:"answers_question"`
	Unsupported     string `json:"unsupported"`
	OK              bool   `json:"ok"`
}

// checkAnswer returns what is wrong with an answer to a question, or ""
// if it holds up. A checker failure never blocks the answer.
func (a *Agent) checkAnswer(ctx context.Context, answer string, events chan<- Event) string {
	model := a.specialistModel(a.Config.ReviewModel)
	status := "checker verifying the answer"
	if model != "" {
		status += " with " + model
	}
	events <- EvStatus{Text: status}
	var probs []string
	probs = append(probs, a.citationProblems(answer)...)

	var sb strings.Builder
	fmt.Fprintf(&sb, "QUESTION:\n%s\n\nANSWER:\n%s\n\nEVIDENCE\n", a.task, answer)
	if m := a.projectMap(); m != "" {
		sb.WriteString("PROJECT LAYOUT:\n" + m + "\n")
	}
	if a.taskRuns != "" {
		sb.WriteString("COMMAND OUTPUT THE USER SHARED:\n" + headTail(a.taskRuns, 4000) + "\n")
	}
	if files := a.attachFiles(mergeFiles(a.lastExplored, a.readPaths)); files != "" {
		sb.WriteString("FILES READ:" + files)
	} else {
		sb.WriteString("FILES READ: (none)\n")
	}
	res, err := a.chatWithModel(ctx, model, ollama.ChatRequest{
		Model: a.Model,
		Messages: []ollama.Message{
			{Role: "system", Content: checkPrompt},
			{Role: "user", Content: truncate(sb.String(), min(a.outputCap(24*1024), max(1, a.specialistContext(model)))*2)},
		},
		Format:    checkSchema,
		KeepAlive: a.Config.KeepAlive,
		Options:   ollama.Options{NumCtx: a.NumCtx, NumThread: a.Threads, Temperature: 0, NumPredict: 300},
	}, nil, events)
	a.debugLog(checkerName, res)
	if err == nil {
		a.totalPrompt += res.PromptTokens
		a.totalResponse += res.ResponseTokens
		var c answerCheck
		if json.Unmarshal([]byte(res.Content), &c) == nil {
			if !c.AnswersQuestion {
				probs = append(probs, "it does not answer the question yet")
			}
			if u := strings.TrimSpace(c.Unsupported); u != "" && !c.OK && !reNone.MatchString(u) {
				probs = append(probs, "not supported by the code that was read: "+u)
			}
		}
	}
	summary := "answer checked"
	if err != nil {
		summary = "model check unavailable"
	}
	if len(probs) > 0 {
		summary = "answer has problems: " + oneLine(probs[0], 70)
	}
	events <- EvStep{Role: checkerName, Action: Action{Tool: ToolFinish, Message: strings.Join(probs, "\n")}, Summary: summary}
	return strings.Join(probs, "\n- ")
}

var reNone = regexp.MustCompile(`(?i)^\s*(none|n/a|nothing|no)\.?\s*$`)

// dropEcho returns "" when field mostly repeats answer (or says nothing),
// so a question's report does not restate the answer three times.
func dropEcho(field, answer string) string {
	f := strings.TrimSpace(field)
	if f == "" || reNone.MatchString(f) {
		return ""
	}
	words := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') }) {
			if len(w) > 3 {
				m[w] = true
			}
		}
		return m
	}
	fw, aw := words(f), words(answer)
	if len(fw) == 0 {
		return ""
	}
	shared := 0
	for w := range fw {
		if aw[w] {
			shared++
		}
	}
	if float64(shared)/float64(len(fw)) >= 0.6 {
		return ""
	}
	return f
}

// ---- evidence -----------------------------------------------------------

// evidence returns numbered excerpts from the files read in this task,
// around the definitions the answer or the task names (or the start of the
// file if none match). It is put back in front of a model whose answer was
// rejected, so it can quote instead of reading the same file again.
func (a *Agent) evidence(answer string, limit int) string {
	text := answer + " " + a.task
	var b strings.Builder
	for _, rel := range a.readPaths {
		src := a.WS.Current(rel)
		if src == nil {
			continue
		}
		lines := strings.Split(strings.TrimSuffix(string(src), "\n"), "\n")
		var spans [][2]int
		if a.idx != nil {
			for _, s := range a.idx.InFile(rel) {
				if len(s.Name) > 2 && strings.Contains(text, s.Name) {
					spans = append(spans, [2]int{max(1, s.Line-2), min(len(lines), s.Line+30)})
				}
			}
		}
		if len(spans) == 0 {
			if len(b.String()) > 0 {
				continue // only the first file falls back to its start
			}
			spans = [][2]int{{1, min(len(lines), 40)}}
		}
		last := 0
		for _, sp := range spans {
			if sp[0] <= last {
				sp[0] = last + 1
			}
			if sp[0] > sp[1] {
				continue
			}
			fmt.Fprintf(&b, "%s lines %d-%d:\n", rel, sp[0], sp[1])
			for i := sp[0]; i <= sp[1]; i++ {
				fmt.Fprintf(&b, "%4d| %s\n", i, lines[i-1])
			}
			last = sp[1]
			if b.Len() > limit {
				return truncate(b.String(), limit)
			}
		}
	}
	return b.String()
}

// withEvidence appends the evidence to a rejection message, telling the
// model to quote from it rather than read again.
func (a *Agent) withEvidence(msg, answer string) string {
	ev := a.evidence(answer, a.outputCap(4000))
	if ev == "" {
		return msg
	}
	return msg + "\n\nTHE CODE YOU ALREADY READ (quote from these lines and cite them as path:line; do not read these files again):\n" + ev
}
