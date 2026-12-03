// Package agent runs the tool-using loop against a local model.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/index"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/verify"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

const (
	maxToolOutput   = 8 * 1024 // bytes of tool output fed back to the model
	maxReadBytes    = 24 * 1024
	treeLimit       = 200
	commandTimeout  = 3 * time.Minute
	maxBadReplies   = 3
	compactFraction = 0.70 // compact history when prompt exceeds this share of num_ctx
	keepRecent      = 6    // most recent messages never compacted
	memoryFile      = "memory.md"
	memoryEntries   = 20
	maxReplyTokens  = 2048
	maxQuestions    = 3
	questionLookups = 5  // tool calls a question may make before it must answer
	stallWarn       = 8  // coder steps without a file change before a warning
	stallStop       = 14 // ... before the task is stopped
)

// Agent holds everything needed to run tasks in one project.
type Agent struct {
	Client ollama.Chatter // local Ollama, or a router that also reaches hosted models
	// Alternatives, if set, lists models to offer when the current one is
	// unavailable (rate limited, out of quota, down, or rejecting its key).
	Alternatives     func(current string) []Alternative
	ChooseSpecialist func(current string) Specialist
	WS               *workspace.Workspace
	Journal          *journal.Session
	Config           config.Config
	Model            string
	NumCtx           int
	Threads          int

	// session-scoped "always allow" grants
	allowEdits, allowDeletes, allowCommands bool

	specialist                 Specialist
	totalPrompt, totalResponse int
	changeCount                int               // file changes applied this session
	filesRead                  map[string]bool   // set while the explorer runs
	lastExplored               []string          // files read by the last explorer run
	plan                       []PlanItem        // coder's checklist for the current task
	asked                      map[string]bool   // questions asked this task
	task                       string            // current task text
	taskDiffs                  []string          // diffs applied during the current task
	taskFiles                  map[string]bool   // files changed during the current task
	lastRun                    string            // last command and its output, for the reviewer
	syntaxBad                  map[string]string // file -> its current syntax error
	preflightFailed            bool              // the project's tests failed before the task started
	check                      *verify.Checker
	retry                      bool            // the last step failed; sample more varied output
	ctx                        context.Context // current task's context
	runCount                   int             // commands run this session
	planChanges, planRuns      int             // changeCount/runCount when the plan was last saved
	unansweredQuestion         bool            // a material clarification received no answer
	noExplore                  bool            // the whole project is in the coder's first message
	readOnly                   bool            // the user said not to change files
	checks                     []string        // verification that actually ran this task, for the report
	jobs                       jobState        // background commands
	mode                       taskMode        // what kind of request the current task is
	userRuns                   []string        // commands the user ran with "!", for the next task
	taskRuns                   string          // the userRuns this task was given, for the checker and writer
	answerNow                  bool            // a question has used its lookups: only finish is offered
	readPaths                  []string        // files read in this task, for the checker
	userMu                     sync.Mutex      // guards userRuns (written by the interface)
	schemas                    map[string]json.RawMessage
	planRefused                map[string]bool // plan ticks refused once for lack of evidence
	idx                        *index.Index    // symbol index, loaded on the first task
	prevTask, prevSummary      string          // the last finished task, for follow-ups
	prevFiles                  []string        // files it changed
	taskCreated                map[string]bool // files created during the current task
	hygieneDone                bool            // hygiene checked once this task
}

// turn is a history message plus a short stub used when compacting.
type turn struct {
	msg  ollama.Message
	stub string // replacement content once compacted ("" = never compact)
}

// Run executes one task, emitting events until EvDone. resume holds prior
// conversation messages from an interrupted run of the same task.
func (a *Agent) Run(ctx context.Context, task string, resume []journal.Entry, events chan<- Event) {
	a.ctx = ctx
	a.refreshIndex(events)
	summary, err := a.run(ctx, task, resume, events)
	if a.idx != nil {
		config.EnsureGitignore(a.WS.Root)
		if serr := a.idx.Save(); serr != nil {
			events <- EvStatus{Text: "warning: could not save symbol index: " + serr.Error()}
		}
	}
	if err != nil {
		a.Journal.Append(journal.Entry{Type: journal.TypeAbort, Content: err.Error()})
	} else {
		a.Journal.Append(journal.Entry{Type: journal.TypeDone, Content: summary})
		a.remember(task, summary)
		a.prevTask, a.prevSummary, a.prevFiles = task, summary, sortedKeys(a.taskFiles)
	}
	events <- EvDone{Summary: summary, Err: err}
}

func (a *Agent) run(ctx context.Context, task string, resume []journal.Entry, events chan<- Event) (string, error) {
	tree, _ := a.WS.Tree(".", treeLimit)
	system := ollama.Message{Role: "system", Content: coderRole.systemPrompt(tree, a.loadMemory())}

	a.plan = nil
	a.asked = map[string]bool{}
	a.task, a.taskDiffs, a.taskFiles, a.lastRun = task, nil, map[string]bool{}, ""
	a.syntaxBad, a.preflightFailed = map[string]string{}, false
	a.planChanges, a.planRuns, a.noExplore = a.changeCount, a.runCount, false
	a.readOnly = readOnlyTask(task)
	a.mode = a.classify(task)
	a.specialist = Specialist{}
	if a.mode != modeGeneral && a.ChooseSpecialist != nil {
		a.specialist = a.ChooseSpecialist(a.Model)
	}
	a.answerNow = false
	a.unansweredQuestion = false
	a.readPaths, a.lastExplored = nil, nil
	a.checks = nil
	a.planRefused = map[string]bool{}
	a.taskCreated, a.hygieneDone = map[string]bool{}, false
	var hist []turn
	if len(resume) > 0 {
		a.plan = planFromHistory(resume)
		if len(a.plan) > 0 {
			events <- EvPlan{Items: a.plan}
		}
		for _, e := range resume {
			hist = append(hist, turn{msg: ollama.Message{Role: e.Role, Content: e.Content}, stub: "[earlier output omitted]"})
		}
		hist[0].stub = "" // never drop the task itself
		hist = append(hist, a.push(coderRole, ollama.Message{Role: "user", Content: "The session was interrupted. Files may already contain your earlier changes. Continue the task from where you left off."}, ""))
	} else {
		a.Journal.Append(journal.Entry{Type: journal.TypeTask, Content: task})
		first, err := a.briefing(ctx, task, events)
		if err != nil {
			return "", err
		}
		hist = append(hist, a.push(coderRole, ollama.Message{Role: "user", Content: first}, ""))
	}
	return a.loop(ctx, coderRole, system, hist, events)
}

// loop is the generic step loop shared by all roles.
func (a *Agent) loop(ctx context.Context, r *role, system ollama.Message, hist []turn, events chan<- Event) (string, error) {
	bad := 0
	var lastSig string
	repeats := 0
	seen := map[string]bool{} // read-only calls already answered, reset on any change
	failStreak := map[string]int{}
	applied := map[string]int{} // identical edits applied this task
	var recent []string         // action signatures, for cycle detection
	cycles := 0
	lastChange, stall := a.changeCount, 0
	changesAtStart := a.changeCount
	noChangeRejects := 0
	citedRejected := false
	rejectedAnswer := "" // the answer the evidence check sent back
	answerChecked := false
	jobsReminded := false
	testedAt, verifiedAt := -1, -1 // workspace revisions accepted by tests and review
	lookups := 0                   // tool calls made while answering a question
	planRejected := false
	reviews := 0
	gateRejects := 0
	maxSteps := r.maxSteps
	if maxSteps <= 0 {
		maxSteps = a.Config.MaxSteps
	}
	if maxSteps <= 0 {
		maxSteps = 40
	}
	for step := 1; step <= maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return "", errors.New("interrupted")
		}
		status := r.name + " thinking"
		if r == explorerRole {
			if model := a.specialistModel(a.Config.ExplorerModel); model != "" {
				status += " with " + model
			}
		}
		events <- EvStatus{Text: status}
		act, raw, err := a.decide(ctx, r, system, hist, events)
		if err != nil {
			if ctx.Err() != nil {
				return "", errors.New("interrupted")
			}
			var pe *parseError
			if errors.As(err, &pe) && bad < maxBadReplies {
				bad++
				a.retry = true
				hist = append(hist, a.push(r, ollama.Message{Role: "assistant", Content: raw}, "[invalid reply omitted]"))
				hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "ERROR: " + pe.Error() + ". Reply with one valid JSON action."}, "[error omitted]"))
				continue
			}
			return "", err
		}
		bad = 0
		hist = append(hist, a.push(r, ollama.Message{Role: "assistant", Content: raw}, compactAction(act)))
		events <- EvStep{Role: r.name, Step: step, Action: act, Summary: describe(act)}

		if act.Tool == ToolFinish {
			msg := strings.TrimSpace(act.Message)
			if msg == "" {
				msg = act.Thought
			}
			// Small models sometimes "finish" claiming work they never did.
			if r.name == coderRole.name && noChangeRejects < 2 && a.changeCount == changesAtStart && a.mode == modeChange && !a.readOnly && !a.unansweredQuestion && (claimsChange(msg) || reNeedsChange.MatchString(a.task)) {
				noChangeRejects++
				why := "the task asks for a code change"
				if claimsChange(msg) {
					why = "your message says you changed something"
				}
				hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "ERROR: no file has been changed yet, but " + why + ". " +
					"Make the change now: edit_file with \"lines\" from the numbered file contents, or write_file for a new file. If truly no change is needed, finish and explain why."}, ""))
				continue
			}
			if r.name == coderRole.name && !planRejected {
				if open := openItems(a.plan); len(open) > 0 {
					planRejected = true
					hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "ERROR: your plan still has open steps: " + strings.Join(open, "; ") +
						". Complete them, or call update_plan to mark them done or remove them if they are no longer needed, then finish."}, ""))
					continue
				}
			}
			// Deterministic checks first: they are cheap and never wrong
			// about a syntax error or a failing test.
			// Nothing changed since everything last passed: don't re-run.
			verified := verifiedAt == a.changeCount
			if r.name == coderRole.name && testedAt != a.changeCount && (a.changeCount > changesAtStart || a.preflightFailed) && gateRejects < maxGateRejects {
				if bad := a.syntaxGate(); bad != "" {
					gateRejects++
					events <- EvStep{Role: "tester", Action: Action{Tool: ToolFinish}, Summary: "syntax error: " + oneLine(bad, 70)}
					hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "TESTER: syntax errors remain: " + bad +
						"\nRe-read the file, fix them, then finish."}, ""))
					continue
				}
				if !a.hygieneDone {
					a.hygieneDone = true // once: the coder may have good reasons
					if probs := a.hygieneGate(); len(probs) > 0 {
						gateRejects++
						events <- EvStep{Role: "tester", Action: Action{Tool: ToolFinish}, Summary: "hygiene: " + oneLine(probs[0], 70)}
						hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "TESTER: project hygiene problems:\n- " + strings.Join(probs, "\n- ") +
							"\nFix them (delete_file / edit_file), or if one is really needed, say why in your finish message."}, ""))
						continue
					}
				}
				if left := a.renameGate(); left != "" {
					gateRejects++
					events <- EvStep{Role: "tester", Action: Action{Tool: ToolFinish}, Summary: "rename incomplete"}
					hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "TESTER: the rename is not complete. " + left + "\nFix each remaining occurrence, then finish."}, ""))
					continue
				}
				if fail := a.testGate(ctx, events); fail != "" {
					gateRejects++
					planRejected = false
					hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "TESTER: the project's checks fail, so the task is not done:\n" + fail +
						"\nFind the cause (read the failing file and line), fix it, then finish. If a failure is unrelated to your task and was already there, say so in your finish message."}, ""))
					continue
				}
				if ctx.Err() != nil {
					return "", errors.New("interrupted")
				}
				testedAt = a.changeCount
			}
			// The reviewer checks real evidence (diffs, current files, last
			// command output), not the coder's own claims.
			if r.name == coderRole.name && !verified && a.changeCount > changesAtStart && reviews < maxReviews && !a.Config.NoReview {
				reviews++
				rv, rerr := a.review(ctx, msg, events)
				if ctx.Err() != nil {
					return "", errors.New("interrupted")
				}
				if rerr != nil && a.specialistModel(a.Config.ReviewModel) != "" {
					events <- EvStep{Role: "reviewer", Action: Action{Tool: ToolFinish}, Summary: "could not review with " + a.specialistModel(a.Config.ReviewModel) + ": " + oneLine(rerr.Error(), 120)}
				}
				if rerr == nil && rv.Complete {
					a.checks = append(a.checks, "reviewer approved")
					verifiedAt = a.changeCount
				}
				if rerr == nil && !rv.Complete {
					planRejected = false
					hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "REVIEWER REJECTED your work: " + rv.Problems +
						"\nFix these problems (re-read files first if line numbers may have changed), verify, then finish."}, ""))
					continue
				}
			}
			// Answers to questions must come from the code, with evidence.
			if r.name == coderRole.name && !citedRejected && a.changeCount == changesAtStart && a.mode == modeQuestion && !a.answerNow && !cites(msg) {
				citedRejected = true
				rejectedAnswer = msg
				hint := "Read the file first if needed, then finish again with the full report."
				if len(a.readPaths) > 0 {
					hint = "Finish again with the full report."
				}
				hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: a.withEvidence("Your answer has no evidence. Answer the question specifically from the code: "+
					"explain how it works, quote the key line in backticks and cite where it is, for example: `return a + b` (calc.py:2). "+hint, msg)}, ""))
				continue
			}
			// The checker compares the answer with the code that was read.
			if r.name == coderRole.name && !answerChecked && a.mode == modeQuestion && a.changeCount == changesAtStart && !a.Config.NoReview {
				answerChecked = true
				if probs := a.checkAnswer(ctx, msg, events); probs != "" {
					if ctx.Err() != nil {
						return "", errors.New("interrupted")
					}
					rejectedAnswer = msg
					// Two more lookups to fix it, then answer.
					a.answerNow = false
					lookups = questionLookups - 2
					hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: a.withEvidence("CHECKER: your answer has problems:\n- "+probs+
						"\nFix them: use the code below, or look up something you have NOT read yet (at most 2 more lookups, using only real paths), then finish again with the corrected full answer.", msg)}, ""))
					continue
				}
			}
			if r.name == coderRole.name && !jobsReminded {
				if running := a.runningJobs(); len(running) > 0 {
					jobsReminded = true
					var names []string
					for _, b := range running {
						names = append(names, fmt.Sprintf("job %d (%s, %s)", b.job.ID, b.job.Command, b.job.Status()))
					}
					hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "Still running in the background: " + strings.Join(names, "; ") +
						". If your answer depends on it, call check_job to wait for it. Otherwise finish, and say in not_done that it is still running."}, ""))
					continue
				}
			}

			if r.name == coderRole.name {
				// A retry that only says what it would do next is worse
				// than the answer it replaces.
				if rejectedAnswer != "" && reIntentOnly.MatchString(msg) {
					msg = rejectedAnswer
				}
				if a.mode != modeChange {
					act.Next = "" // a question's answer ends with its own offer
					// Small models often pad these with a copy of the answer.
					act.NotDone = dropEcho(act.NotDone, msg)
					act.Unsure = dropEcho(act.Unsure, msg)
					msg = a.present(ctx, msg, events)
				}
				return report(msg, act, dedupe(a.checks)), nil
			}
			return msg, nil
		}

		sig := act.Tool + "\x00" + act.Path + "\x00" + act.Search + "\x00" + act.Command + "\x00" + act.Pattern + "\x00" + act.Content + "\x00" + act.Message + "\x00" + act.Lines + "\x00" + act.Replace
		if sig == lastSig {
			repeats++
		} else {
			lastSig, repeats = sig, 0
		}

		readOnly := act.Tool == ToolRead || act.Tool == ToolSearch || act.Tool == ToolList || act.Tool == ToolFind
		var out string
		var terr error
		if act.Tool == ToolEdit || act.Tool == ToolWrite {
			applied[sig]++
		}
		// Stall: many steps with no file change means the model is stuck
		// reading and re-running instead of acting.
		if a.changeCount != lastChange {
			lastChange, stall = a.changeCount, 0
		} else if r.name == coderRole.name && a.changeCount > changesAtStart {
			stall++
		}
		if stall == stallWarn {
			msg := fmt.Sprintf("WARNING: %d steps without changing any file. Reading and re-running will not help. ", stallWarn)
			if a.lastRun != "" {
				msg += "Look at the last command output:\n" + truncate(a.lastRun, 800) + "\n"
			}
			msg += "If a test you wrote fails, check its expected value by hand: the test may be wrong, not the code. Make one concrete edit now, or finish and explain what is blocking you."
			hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: msg}, ""))
			continue
		}
		if stall >= stallStop {
			return "", fmt.Errorf("%s made no progress for %d steps; stopped. Changes so far are kept (ctrl+z to undo)", r.name, stallStop)
		}
		// Questions get a small reading budget. Without it a small model
		// (especially with a full context) re-reads the same files instead
		// of answering.
		if r.name == coderRole.name && a.mode != modeChange && !a.answerNow {
			lookups++
			if lookups > questionLookups {
				a.answerNow = true
				hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "You have looked at enough. Answer the question now with finish, from what you have already read; say what you could not check, if anything."}, ""))
				continue
			}
		}
		recent = append(recent, sig)
		if k := cycle(recent); k > 1 {
			cycles++
			if cycles > 2 {
				return "", fmt.Errorf("%s kept going in circles; stopped. Try rephrasing the task or a larger model", r.name)
			}
			recent = recent[:0]
			hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: fmt.Sprintf("WARNING: your last %d actions repeated the same %d steps three times without progress. Stop and think: "+
				"read the latest error or test output, decide whether the CODE or the TEST's expected value is wrong (tests can be wrong too), fix that one thing, or finish and explain what is blocking you.", 3*k, k)}, ""))
			continue
		}
		if applied[sig] > 2 && repeats < 2 {
			terr = fmt.Errorf("you already applied this exact %s twice and it did not solve the problem; it was not applied again. Read the file to see its current state and try a different change", act.Tool)
		} else if repeats >= 2 && act.Tool != ToolPlan {
			// Third identical call in a row: the result will not change.
			if repeats >= 4 {
				return "", fmt.Errorf("%s kept repeating the same %s; stopped. Try rephrasing the task or a larger model", r.name, act.Tool)
			}
			terr = fmt.Errorf("you just made this exact %s call %d times in a row; it was not run again. Do something different", act.Tool, repeats+1)
		} else if gout, gerr, ok := a.guardLookup(act, seen[sig], events); ok {
			out, terr = gout, gerr
		} else if readOnly && seen[sig] {
			out = "You already have this result in an earlier message and nothing has changed since. Do not repeat it; use what you have"
			if r.name == explorerRole.name {
				out += " and finish with your report now."
			} else {
				out += "."
			}
		} else {
			before := a.changeCount
			out, terr = a.execute(ctx, r, act, events)
			if a.changeCount != before {
				seen = map[string]bool{}
			}
			if readOnly && terr == nil {
				seen[sig] = true
				if act.Tool == ToolRead {
					a.noteRead(act.Path)
				}
			}
		}
		if ctx.Err() != nil {
			return "", errors.New("interrupted")
		}
		events <- EvToolResult{Role: r.name, Tool: act.Tool, Output: out, Err: terr}
		result := out
		if terr != nil {
			result = "ERROR: " + terr.Error()
			if out != "" {
				result += "\n" + out
			}
		}
		if repeats >= 2 {
			result += "\nNOTE: you have repeated the same action several times. Try a different approach or finish."
		}
		a.retry = terr != nil
		// Hard stop: the same failing call over and over wastes CPU for nothing.
		if terr != nil {
			failStreak[sig]++
			if failStreak[sig] >= 3 {
				return "", fmt.Errorf("%s is stuck repeating a failing %s; stopped. Try rephrasing the task or a larger model", r.name, act.Tool)
			}
		}
		if r.name == coderRole.name {
			for f, msg := range a.syntaxBad {
				if f != act.Path {
					result += "\nREMINDER: " + f + " still has a syntax error (" + msg + "). Fix it first."
				}
			}
		}
		if step == maxSteps-1 {
			result += "\nNOTE: one step left. Use finish now."
		}
		result = truncate(result, a.outputCap(maxToolOutput))
		hist = append(hist, a.push(r, ollama.Message{Role: "user", Content: "RESULT of " + act.Tool + ":\n" + result},
			fmt.Sprintf("[result of %s %s omitted to save space]", act.Tool, act.Path)))
	}
	return "", fmt.Errorf("%s stopped after %d steps without finishing (raise max_steps in .coder/config.toml)", r.name, maxSteps)
}

// push wraps a message as a history turn, journaling it when the role's
// conversation must survive a crash.
func (a *Agent) push(r *role, m ollama.Message, stub string) turn {
	if r.journal {
		a.Journal.Append(journal.Entry{Type: journal.TypeMessage, Role: m.Role, Content: m.Content})
	}
	return turn{msg: m, stub: stub}
}

type parseError struct{ msg string }

func (e *parseError) Error() string { return e.msg }

// decide asks the model for the next action, compacting history first if
// the prompt is getting close to the context limit.
func (a *Agent) decide(ctx context.Context, r *role, system ollama.Message, hist []turn, events chan<- Event) (Action, string, error) {
	msgs := make([]ollama.Message, 0, len(hist)+1)
	msgs = append(msgs, system)
	model := ""
	if r == explorerRole {
		model = a.specialistModel(a.Config.ExplorerModel)
	}
	budget := int(float64(a.specialistContext(model)) * compactFraction)
	// Estimate ~4 chars/token; compact oldest compactable turns until under budget.
	est := estimateTokens(system.Content)
	for _, t := range hist {
		est += estimateTokens(t.msg.Content)
	}
	compacted := make([]bool, len(hist))
	// First spare the most recent turns; if that is not enough, compact
	// everything but the latest exchange. Overflowing num_ctx is worse:
	// Ollama would silently cut the start of the prompt (the system prompt).
	for _, keep := range []int{keepRecent, 2} {
		for i := 0; est > budget && i < len(hist)-keep; i++ {
			if hist[i].stub != "" && !compacted[i] {
				est -= estimateTokens(hist[i].msg.Content) - estimateTokens(hist[i].stub)
				compacted[i] = true
			}
		}
	}
	for i, t := range hist {
		switch {
		case compacted[i]:
			msgs = append(msgs, ollama.Message{Role: t.msg.Role, Content: t.stub})
		case t.msg.Role == "assistant":
			// Small models copy their previous reply word for word; only a
			// short form of earlier reasoning is shown back to them.
			msgs = append(msgs, ollama.Message{Role: "assistant", Content: shortenThought(t.msg.Content)})
		default:
			msgs = append(msgs, t.msg)
		}
	}

	// Pin the plan at the END of the prompt: it keeps the model on track
	// without changing the prompt prefix, so Ollama's KV cache stays valid.
	if r.name == coderRole.name && len(a.plan) > 0 {
		msgs = append(msgs, ollama.Message{Role: "user", Content: "CURRENT PLAN (update with update_plan as you go):\n" + formatPlan(a.plan)})
	}

	tokens := 0
	reqCtx, stop := context.WithCancel(ctx)
	defer stop()
	var stream strings.Builder
	runaway := ""
	res, err := a.chatWithModel(reqCtx, model, ollama.ChatRequest{
		Model:     a.Model,
		Messages:  msgs,
		Format:    a.schemaFor(r),
		KeepAlive: a.Config.KeepAlive,
		Options: ollama.Options{NumCtx: a.NumCtx, NumThread: a.Threads, Temperature: a.temperature(),
			// Cap each reply: a stuck model emitting endless whitespace or
			// repetition must not burn minutes of CPU on one step.
			NumPredict: maxReplyTokens},
	}, func(tok string) {
		stream.WriteString(tok)
		if tokens%32 == 0 && runaway == "" {
			if why := a.runaway(stream.String()); why != "" {
				runaway = why
				stop()
			}
		}
		tokens++
		if tokens%8 == 0 {
			th, writing := partialThought(stream.String())
			select {
			case events <- EvTokens{N: tokens}:
			default: // never block generation on a slow UI
			}
			if th != "" {
				select {
				case events <- EvThinking{Role: r.name, Text: th, Writing: writing}:
				default:
				}
			}
		}
	}, events)
	a.debugLog(r.name, res)
	if runaway != "" && ctx.Err() == nil {
		return Action{}, truncate(res.Content, 1500), &parseError{runaway}
	}
	if err != nil {
		return Action{}, res.Content, err
	}
	a.totalPrompt += res.PromptTokens
	a.totalResponse += res.ResponseTokens
	events <- EvUsage{PromptTokens: res.PromptTokens, ResponseTokens: res.ResponseTokens,
		TotalPrompt: a.totalPrompt, TotalResponse: a.totalResponse, NumCtx: a.NumCtx}

	var act Action
	raw := strings.TrimSpace(res.Content)
	if json.Unmarshal([]byte(raw), &act) != nil {
		// Hosted models are not grammar-constrained: accept the object
		// from a reply wrapped in a code fence or a sentence.
		if obj := jsonObject(raw); obj != "" {
			raw = obj
		}
	}
	if err := json.Unmarshal([]byte(raw), &act); err != nil {
		if res.ResponseTokens >= maxReplyTokens {
			return act, truncate(raw, 2000), &parseError{"reply was too long and got cut off. Keep replies short; for big files write them in smaller parts with edit_file"}
		}
		return act, truncate(raw, 2000), &parseError{"reply was not valid JSON: " + err.Error()}
	}
	act.Tool = strings.TrimSpace(act.Tool)
	var present map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &present) == nil {
		_, act.hasReplace = present["replace"]
	}
	if !r.allows(act.Tool) {
		return act, raw, &parseError{fmt.Sprintf("tool %q is not available to you", act.Tool)}
	}
	return act, raw, nil
}
