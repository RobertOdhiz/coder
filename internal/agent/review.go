package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

const maxReviews = 2 // reviewer rounds per task before accepting the coder's finish

var reviewSchema = json.RawMessage(`{"type":"object","properties":{"problems":{"type":"string"},"complete":{"type":"boolean"}},"required":["problems","complete"]}`)

const reviewPrompt = `You are a strict code reviewer. A coding agent says it finished a task. Check its claims against the evidence below; do not trust its summary.

Answer with JSON: "problems" lists concrete issues (empty string if none), "complete" is true only if:
- every part of the TASK is done in the CURRENT FILES (not just claimed),
- the code is correct, with no obvious bugs or security problems (hard-coded secrets, injection, unsafe file/shell use),
- every input or edge case the TASK mentions is handled; mentally run the code on a few such inputs (e.g. empty, None/null, negative, wrong type, out of range),
- any claim that tests or builds passed is backed by the LAST COMMAND output (a test file run directly as a script that only defines test functions proves nothing).
Be brief and specific, e.g. "calc.py line 2 still subtracts".`

type review struct {
	Problems string `json:"problems"`
	Complete bool   `json:"complete"`
}

// review asks the reviewer role whether the task is really done.
func (a *Agent) review(ctx context.Context, summary string, events chan<- Event) (review, error) {
	model := a.specialistModel(a.Config.ReviewModel)
	status := "reviewer checking"
	if model != "" {
		status += " with " + model
	}
	events <- EvStatus{Text: status}
	var sb strings.Builder
	fmt.Fprintf(&sb, "TASK:\n%s\n\nCODER'S SUMMARY:\n%s\n", a.task, summary)
	if len(a.plan) > 0 {
		sb.WriteString("\nCODER'S PLAN:\n" + formatPlan(a.plan))
	}
	sb.WriteString("\nCHANGES (unified diffs):\n")
	if len(a.taskDiffs) == 0 {
		sb.WriteString("(no files were changed)\n")
	}
	for _, d := range a.taskDiffs {
		sb.WriteString(truncate(d, 3000) + "\n")
	}
	files := map[string]bool{}
	for _, f := range a.lastExplored {
		files[f] = true
	}
	for f := range a.taskFiles {
		files[f] = true
	}
	var list []string
	for f := range files {
		list = append(list, f)
	}
	sort.Strings(list)
	if cur := a.attachFiles(list); cur != "" {
		sb.WriteString("\nCURRENT FILES:" + cur)
	}
	if a.lastRun != "" {
		sb.WriteString("\nLAST COMMAND:\n" + a.lastRun + "\n")
	} else {
		sb.WriteString("\nLAST COMMAND: (none was run)\n")
	}

	res, err := a.chatWithModel(ctx, model, ollama.ChatRequest{
		Model: a.Model,
		Messages: []ollama.Message{
			{Role: "system", Content: reviewPrompt},
			{Role: "user", Content: truncate(sb.String(), min(a.outputCap(24*1024), max(1, a.specialistContext(model)))*2)},
		},
		Format:    reviewSchema,
		KeepAlive: a.Config.KeepAlive,
		Options:   ollama.Options{NumCtx: a.NumCtx, NumThread: a.Threads, Temperature: 0, NumPredict: 400},
	}, nil, events)
	a.debugLog("reviewer", res)
	if err != nil {
		return review{Complete: true}, err
	}
	a.totalPrompt += res.PromptTokens
	a.totalResponse += res.ResponseTokens
	var rv review
	if err := json.Unmarshal([]byte(res.Content), &rv); err != nil {
		return review{Complete: true}, err // never block the user on a reviewer glitch
	}
	rv.Problems = strings.TrimSpace(rv.Problems)
	if !rv.Complete && rv.Problems == "" {
		rv.Complete = true
	}
	events <- EvStep{Role: "reviewer", Action: Action{Tool: ToolFinish, Message: rv.Problems}, Summary: verdict(rv)}
	return rv, nil
}

func verdict(rv review) string {
	if rv.Complete {
		return "approved"
	}
	return "rejected " + oneLine(rv.Problems, 80)
}
