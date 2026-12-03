package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

// The writer turns the coder's answer to a question into a formatted
// markdown answer. Small models answer inside a JSON string, where they
// rarely manage headings, lists or code blocks; asked for plain markdown
// in a separate pass, they do.

const writerName = "writer"

const writePrompt = `You rewrite a draft answer to a developer's question as a clear, well-formatted markdown answer for a terminal that renders markdown like a README.

Rules:
- Use ONLY facts from the DRAFT, the PROJECT LAYOUT, the CODE and the COMMAND OUTPUT. Never invent files, functions, flags or behaviour. Keep every correct fact and file:line reference from the draft.
- Start with a one or two sentence direct answer, then the details under "## " headings.
- Put file names, paths, functions, types, flags and commands in inline code (backticks).
- Use numbered steps for things the user has to do, bullets for lists, a table when comparing things.
- If the question is about structure or where things live, include a folder tree in a fenced text block, one line per folder or file with what it is for, using ├── and └──.
- Quote key code in a fenced block with its language and say where it is (path:line).
- End when the question is answered.
- Reply with the markdown answer only: no preamble, no remarks about the draft.`

var reFormatted = regexp.MustCompile("(?m)^(#{1,4} |```|\\s*[-*] |\\s*\\d+\\. )")

// wellFormatted reports whether an answer already has markdown structure.
func wellFormatted(msg string) bool {
	return len(reFormatted.FindAllString(msg, -1)) >= 3
}

// present returns msg rewritten as formatted markdown, or msg itself if
// it is already formatted or the rewrite fails or loses content.
func (a *Agent) present(ctx context.Context, msg string, events chan<- Event) string {
	if a.mode == modeGeneral || a.specialistModel(a.Config.ReviewModel) != "" || strings.TrimSpace(msg) == "" || wellFormatted(msg) {
		return msg
	}
	events <- EvStatus{Text: "writer formatting the answer"}
	var sb strings.Builder
	fmt.Fprintf(&sb, "QUESTION:\n%s\n\nDRAFT ANSWER:\n%s\n", a.task, msg)
	if a.taskRuns != "" {
		sb.WriteString("\nCOMMAND OUTPUT THE USER SHARED:\n" + headTail(a.taskRuns, 4000) + "\n")
	}
	if a.mode == modeQuestion {
		if m := a.projectMap(); m != "" {
			sb.WriteString("\nPROJECT LAYOUT:\n" + m + "\n")
		}
		if ev := a.evidence(msg, a.outputCap(6000)); ev != "" {
			sb.WriteString("\nCODE (numbered lines from files that were read):\n" + ev)
		}
	}
	res, err := a.chat(ctx, ollama.ChatRequest{
		Model: a.Model,
		Messages: []ollama.Message{
			{Role: "system", Content: writePrompt},
			{Role: "user", Content: truncate(sb.String(), a.outputCap(24*1024)*2)},
		},
		KeepAlive: a.Config.KeepAlive,
		Options:   ollama.Options{NumCtx: a.NumCtx, NumThread: a.Threads, Temperature: 0.2, NumPredict: maxReplyTokens},
	}, nil, events)
	a.debugLog(writerName, res)
	if err != nil {
		return msg
	}
	a.totalPrompt += res.PromptTokens
	a.totalResponse += res.ResponseTokens
	out := unwrapFence(strings.TrimSpace(res.Content))
	// A rewrite much shorter than the draft has dropped content.
	if len(out) < len(msg)/2 || reIntentOnly.MatchString(out) {
		return msg
	}
	events <- EvStep{Role: writerName, Action: Action{Tool: ToolFinish}, Summary: "formatted the answer"}
	return out
}

// unwrapFence removes a ```markdown fence wrapped around a whole reply.
func unwrapFence(s string) string {
	if !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") {
		return s
	}
	first, rest, ok := strings.Cut(s, "\n")
	if !ok || !(first == "```" || first == "```markdown" || first == "```md") {
		return s
	}
	return strings.TrimSpace(strings.TrimSuffix(rest, "```"))
}
