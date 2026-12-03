package agent

// Tool execution: running the action the model chose, with approvals.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/RobertOdhiz/coder/internal/index"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/verify"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

// execute runs one tool, asking for approval where configured.
func (a *Agent) execute(ctx context.Context, r *role, act Action, events chan<- Event) (string, error) {
	if !r.allows(act.Tool) {
		return "", fmt.Errorf("tool %q is not available to the %s", act.Tool, r.name)
	}
	if a.readOnly && (act.Tool == ToolWrite || act.Tool == ToolEdit || act.Tool == ToolDelete) {
		return "", errors.New("the user asked you not to change any files; answer from what you found instead")
	}
	if !a.allowed(r, act.Tool) {
		return "", fmt.Errorf("%s is not needed for this request; answer with what you have", act.Tool)
	}
	need := func(field, val string) error {
		if strings.TrimSpace(val) == "" {
			return fmt.Errorf("%s requires %q", act.Tool, field)
		}
		return nil
	}
	switch act.Tool {
	case ToolExplore:
		if err := need("message", act.Message); err != nil {
			return "", err
		}
		return a.explore(ctx, act.Message, events)

	case ToolPlan:
		items := parsePlan(act.Content)
		if len(items) == 0 {
			return "", errors.New(`update_plan needs "content" with one "- [ ] step" per line`)
		}
		// A step can only be ticked with evidence: small models mark
		// work done that they never did.
		var unbacked []string
		for i, it := range items {
			if !it.Done || wasDone(a.plan, it.Text) {
				continue
			}
			if a.planRefused[it.Text] {
				continue // refused once already; the model insists the step needs no work
			}
			if (reChangeStep.MatchString(it.Text) && a.changeCount == a.planChanges) ||
				(!reChangeStep.MatchString(it.Text) && reRunStep.MatchString(it.Text) && a.runCount == a.planRuns) {
				a.planRefused[it.Text] = true
				items[i].Done = false
				unbacked = append(unbacked, it.Text)
			}
		}
		a.plan = items
		a.planChanges, a.planRuns = a.changeCount, a.runCount
		events <- EvPlan{Items: items}
		if len(unbacked) > 0 {
			return "plan saved, but these steps were left open", fmt.Errorf("not marked done because nothing was changed or run since your last plan update: %s. Do the step first (edit_file/write_file/run_command), then mark it. If a step is not needed, remove it from the plan", strings.Join(unbacked, "; "))
		}
		if open := openItems(items); len(open) > 0 {
			return fmt.Sprintf("plan saved (%d/%d done). Next: %s", len(items)-len(open), len(items), open[0]), nil
		}
		return "plan saved; all steps done. Verify, then finish.", nil

	case ToolAsk:
		if err := need("message", act.Message); err != nil {
			return "", err
		}
		q := strings.ToLower(strings.TrimRight(strings.Join(strings.Fields(act.Message), " "), "?.!"))
		if a.asked[q] {
			return "", errors.New("you already asked this question; use the answer you got or decide yourself")
		}
		if len(a.asked) >= maxQuestions {
			return "", errors.New("question limit reached; continue independent work and report any unresolved choice")
		}
		a.asked[q] = true
		reply := make(chan string, 1)
		events <- EvQuestion{Text: act.Message, Options: ParseOptions(act.Options), Multi: isYes(act.Multi), Reply: reply}
		select {
		case ans := <-reply:
			if strings.TrimSpace(ans) == "" {
				a.unansweredQuestion = true
				return "No answer was provided. Continue only work that does not depend on this decision. Report what remains unresolved.", nil
			}
			return "The user answered: " + ans, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}

	case ToolCheckJob:
		return a.checkJob(ctx, act.Message)

	case ToolSuggest:
		if err := need("command", act.Command); err != nil {
			return "", err
		}
		cmd := strings.TrimSpace(act.Command)
		if a.asked["$ "+cmd] {
			return "", errors.New("you already suggested this command; use the result you got or continue without it")
		}
		if len(a.asked) >= maxQuestions {
			return "", errors.New("question limit reached for this task; explain in not_done what the user needs to run")
		}
		a.asked["$ "+cmd] = true
		reply := make(chan SuggestResult, 1)
		events <- EvSuggest{Command: cmd, Why: act.Message, Reply: reply}
		select {
		case r := <-reply:
			if !r.Ran {
				return "The user chose not to run it. Continue without it if you can; otherwise finish and say in not_done what they need to run.", nil
			}
			a.runCount++
			a.lastRun = fmt.Sprintf("$ %s (run by the user)\nexit code %d\n%s", r.Command, r.Code, truncate(r.Output, 1500))
			return fmt.Sprintf("The user ran: %s\nexit code %d\n%s", r.Command, r.Code, truncate(strings.TrimSpace(r.Output), a.outputCap(6000))), nil
		case <-ctx.Done():
			return "", ctx.Err()
		}

	case ToolList:
		p := act.Path
		if p == "" {
			p = "."
		}
		return a.WS.Tree(p, treeLimit)

	case ToolRead:
		if err := need("path", act.Path); err != nil {
			return "", err
		}
		b, rel, err := a.WS.ReadFile(act.Path)
		if err != nil {
			return "", err
		}
		if a.filesRead != nil {
			a.filesRead[rel] = true
		}
		return truncate(workspace.Numbered(b), a.outputCap(maxReadBytes)), nil

	case ToolFind:
		if err := need("pattern", act.Pattern); err != nil {
			return "", err
		}
		if a.idx == nil {
			return "", errors.New("the symbol index is not available; use search")
		}
		syms := a.idx.Find(act.Pattern, 15)
		if len(syms) == 0 {
			return fmt.Sprintf("no symbol named like %q; try search for other text", act.Pattern), nil
		}
		return index.Format(syms), nil

	case ToolSearch:
		if err := need("pattern", act.Pattern); err != nil {
			return "", err
		}
		return a.WS.Search(act.Pattern, 60)

	case ToolWrite:
		if err := need("path", act.Path); err != nil {
			return "", err
		}
		content := act.Content
		if content == "" && act.Replace != "" {
			content = act.Replace // small models mix up the field names
		}
		if strings.TrimSpace(content) == "" {
			return "", errors.New(`write_file needs the full file text in "content"`)
		}
		if old := a.WS.Current(act.Path); old != nil {
			if l := placeholder(content); l != "" && !strings.Contains(string(old), l) {
				return "", fmt.Errorf("your content contains the placeholder %q; write_file replaces the WHOLE file, so that code would be lost. Send the complete file, or use edit_file for a partial change", l)
			}
			if lost := lostDefinitions(old, []byte(content)); len(lost) > 0 && !reRemovalTask.MatchString(a.task) {
				return "", fmt.Errorf("write_file replaces the WHOLE file, and your content would delete existing code the task did not ask to remove: %s. "+
					"Use edit_file to add or change only what is needed, or include that code unchanged", strings.Join(lost, ", "))
			}
		}
		return a.applyWrite(act.Path, []byte(content), events)

	case ToolEdit:
		if err := need("path", act.Path); err != nil {
			return "", err
		}
		var after []byte
		var rel, note string
		var err error
		// A numbered replace ("  2|     return a + b") already says which
		// lines it targets; small models often send only that.
		if strings.TrimSpace(act.Lines) == "" && act.Search == "" && act.Replace == "" && strings.TrimSpace(act.Content) != "" {
			// The whole new file in "content": that is a write_file.
			act.Tool = ToolWrite
			return a.execute(ctx, r, act, events)
		}
		if strings.TrimSpace(act.Lines) == "" && act.Search == "" {
			if start, end, text, ok := workspace.NumberedRange(act.Replace); ok {
				act.Lines, act.Replace, act.hasReplace = fmt.Sprintf("%d-%d", start, end), text, true
			} else {
				return "", errors.New(`edit_file needs "lines" (e.g. "2" or "4-7") or "search", plus "replace". Example: {"tool":"edit_file","path":"app.py","lines":"2","replace":"    return a + b"}`)
			}
		}
		if strings.TrimSpace(act.Lines) != "" {
			start, end, perr := parseLines(act.Lines)
			if perr != nil {
				return "", perr
			}
			if !act.hasReplace {
				return "", errors.New(`edit_file with "lines" also needs "replace" (the new text for those lines; "" deletes them)`)
			}
			if from, to, ok := redefinition(a.WS.Current(act.Path), start, end, act.Replace); ok {
				note = fmt.Sprintf("\nNOTE: your text redefines the existing definition at lines %d-%d, so it replaced that instead of lines %s (which would have left two copies).", from, to, act.Lines)
				start, end = from, to
			} else if start == end {
				if n, ok := offByOne(a.WS.Current(act.Path), start, act.Replace); ok {
					note = fmt.Sprintf("\nNOTE: applied to line %d instead of line %d, because your new text matches line %d and not line %d. Check the result above.", n, start, n, start)
					start, end = n, n
				}
			}
			if start == end {
				if line, ok := insertIntent(a.WS.Current(act.Path), start, act.Replace); ok {
					end = start - 1
					note = fmt.Sprintf("\nNOTE: treated as an insert before line %d, keeping %q, because replacing it with a new definition would have deleted it. If you really meant to delete it, edit that line separately.", start, oneLine(line, 60))
				}
			}
			if strings.HasSuffix(act.Path, ".py") {
				placed, how, ok := placePython(a.WS.Current(act.Path), start, act.Replace)
				if !ok {
					placed, how, ok = placePythonDef(a.WS.Current(act.Path), start, end, act.Replace)
				}
				if ok {
					note = "\nNOTE: " + how + "." // supersedes earlier notes
					_, rel, err = a.WS.Resolve(act.Path)
					if err != nil {
						return "", err
					}
					out, werr := a.applyWrite(rel, placed, events)
					if werr != nil {
						return out, werr
					}
					return out + note, nil
				}
			}
			after, rel, err = a.WS.ComputeLineEdit(act.Path, start, end, act.Replace)
		} else {
			after, rel, err = a.WS.ComputeEdit(act.Path, act.Search, act.Replace)
		}
		if err != nil {
			return "", err
		}
		out, err := a.applyWrite(rel, after, events)
		if err != nil {
			return out, err
		}
		return out + note, nil

	case ToolDelete:
		if err := need("path", act.Path); err != nil {
			return "", err
		}
		_, rel, err := a.WS.Resolve(act.Path)
		if err != nil {
			return "", err
		}
		before := a.WS.Current(rel)
		if before == nil {
			return "", fmt.Errorf("%s does not exist", rel)
		}
		if !a.Config.Approve.Deletes && !a.allowDeletes {
			diff, _, _ := Diff(rel, before, nil)
			if !a.ask(events, "delete", "Delete "+rel+"?", diff, &a.allowDeletes) {
				return "", errors.New("the user denied deleting " + rel)
			}
		}
		ch, err := a.WS.DeleteFile(rel)
		if err != nil {
			return "", err
		}
		a.record(ch, events)
		return "deleted " + rel, nil

	case ToolRun:
		if err := need("command", act.Command); err != nil {
			return "", err
		}
		if !a.commandAllowed(act.Command) {
			if !a.ask(events, "command", "Run command?", act.Command, &a.allowCommands) {
				return "", errors.New("the user denied running this command")
			}
		}
		events <- EvStatus{Text: "running " + firstLine(act.Command)}
		// Approved installs need the network, so they run outside the
		// sandbox; everything else is sandboxed and guarded.
		unsandboxed := isInstall(act.Command)
		rr := a.runCommand(ctx, act.Command, events, true, unsandboxed)
		if rr.err != nil {
			return rr.out, rr.err
		}
		if rr.backgrounded {
			return backgroundNote(rr.job), nil
		}
		a.runCount++
		a.lastRun = fmt.Sprintf("$ %s\nexit code %d\n%s", act.Command, rr.code, truncate(rr.out, 1500))
		res := describeRun(rr, !unsandboxed && !a.Config.NoSandbox)
		if f, ok := a.checker().ScriptRunsNoTests(act.Command); ok {
			res += "\nNOTE: " + f + " only defines test_ functions, so running it as a script executed no tests. Use a test runner (see HOW TO VERIFY)."
			a.lastRun += "\n(no tests were executed: the file only defines test functions)"
		}
		return res, nil
	}
	return "", fmt.Errorf("unknown tool %q", act.Tool)
}

func (a *Agent) applyWrite(path string, after []byte, events chan<- Event) (string, error) {
	_, rel, err := a.WS.Resolve(path)
	if err != nil {
		return "", err
	}
	before := a.WS.Current(rel)
	note := ""
	if strings.HasSuffix(rel, ".go") {
		// Misplaced imports and formatting have one right answer; fix them
		// instead of letting a small model fumble. Reformat the whole file
		// only if it was gofmt-clean, to keep diffs small.
		if fixed, ok := verify.FixGo(after); ok && (before == nil || verify.Gofmted(before) || !verify.Parses(after)) {
			after = fixed
			note = "\nNOTE: imports and formatting were fixed automatically (gofmt)."
		}
	}
	if !a.Config.Approve.Edits && !a.allowEdits {
		diff, _, _ := Diff(rel, before, after)
		verb := "Edit "
		if before == nil {
			verb = "Create "
		}
		if !a.ask(events, "edit", verb+rel+"?", diff, &a.allowEdits) {
			return "", errors.New("the user denied changing " + rel)
		}
	}
	ch, err := a.WS.WriteFile(rel, after)
	if err != nil {
		return "", err
	}
	jc := a.record(ch, events)
	return fmt.Sprintf("%s %s (+%d -%d)", pastTense[ch.Op], rel, jc.Added, jc.Removed) + note + a.afterWrite(rel, before, after), nil
}

var pastTense = map[workspace.Op]string{workspace.OpCreate: "created", workspace.OpModify: "modified", workspace.OpDelete: "deleted"}

func (a *Agent) record(ch workspace.Change, events chan<- Event) journal.Change {
	diff, add, rem := Diff(ch.Path, ch.Before, ch.After)
	if a.idx != nil {
		a.idx.Touch(ch.Path)
	}
	a.changeCount++
	a.taskDiffs = append(a.taskDiffs, diff)
	if a.taskFiles != nil {
		a.taskFiles[ch.Path] = true
	}
	if a.taskCreated != nil {
		switch ch.Op {
		case workspace.OpCreate:
			a.taskCreated[ch.Path] = true
		case workspace.OpDelete:
			delete(a.taskCreated, ch.Path)
		}
	}
	a.noteWrite(ch.Path)
	jc, err := a.Journal.RecordChange(ch, add, rem, diff)
	if err != nil {
		events <- EvStatus{Text: "warning: could not journal change: " + err.Error()}
	}
	events <- EvChange{Change: jc}
	return jc
}

func (a *Agent) ask(events chan<- Event, kind, title, detail string, always *bool) bool {
	reply := make(chan Decision, 1)
	events <- EvApproval{Kind: kind, Title: title, Detail: detail, Reply: reply}
	var d Decision
	select {
	case d = <-reply:
	case <-a.ctx.Done():
		return false
	}
	switch d {
	case AllowAlways:
		*always = true
		return true
	case Allow:
		return true
	}
	return false
}

func (a *Agent) commandAllowed(cmd string) bool {
	if a.readOnly {
		return false // a command could change files; the user decides
	}
	if a.Config.Approve.Commands || a.allowCommands {
		return true
	}
	// Anything with shell chaining/redirection needs approval even if the
	// first word is allow-listed.
	if strings.ContainsAny(cmd, ";&|><`$\n") {
		return false
	}
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false
	}
	// Installing or publishing packages changes the system or the
	// dependency tree, so it always asks, even for allow-listed tools.
	if len(fields) > 1 && installVerbs[fields[1]] {
		return false
	}
	for _, c := range a.Config.AllowedCommands {
		if fields[0] == c {
			return true
		}
	}
	return false
}

var installVerbs = map[string]bool{"install": true, "i": true, "add": true, "get": true, "uninstall": true,
	"remove": true, "rm": true, "publish": true, "link": true, "update": true, "upgrade": true}
