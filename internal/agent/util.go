package agent

// Small helpers for prompts, logging and text.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

// describe renders an action as a short human-readable line.
func describe(a Action) string {
	switch a.Tool {
	case ToolList:
		if a.Path == "" {
			return "list ."
		}
		return "list " + a.Path
	case ToolRead:
		return "read " + a.Path
	case ToolSearch:
		return "search " + oneLine(a.Pattern, 60)
	case ToolFind:
		return "find " + oneLine(a.Pattern, 60)
	case ToolCheckJob:
		return "wait job " + oneLine(a.Message, 10)
	case ToolWrite:
		return "write " + a.Path
	case ToolEdit:
		return "edit " + a.Path
	case ToolDelete:
		return "delete " + a.Path
	case ToolRun:
		return "run " + oneLine(a.Command, 80)
	case ToolExplore:
		return "explore: " + oneLine(a.Message, 70)
	case ToolPlan:
		return "plan"
	case ToolAsk:
		return "ask: " + oneLine(a.Message, 70)
	case ToolFinish:
		return "finish"
	}
	return a.Tool
}

// compactAction is the stub kept for an old assistant turn: the decision
// without bulky content.
func compactAction(a Action) string {
	if a.Tool == ToolWrite || a.Tool == ToolEdit {
		return fmt.Sprintf(`{"thought":%q,"tool":%q,"path":%q}`, oneLine(a.Thought, 120), a.Tool, a.Path)
	}
	return ""
}

// debugLog appends raw model replies to the session's debug.log when
// CODER_DEBUG is set, to diagnose model misbehaviour.
func (a *Agent) debugLog(role string, res ollama.ChatResult) {
	if os.Getenv("CODER_DEBUG") == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(a.Journal.Dir, "debug.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "=== %s %s prompt=%d reply=%d %s\n%s\n\n", time.Now().Format(time.TimeOnly), role,
		res.PromptTokens, res.ResponseTokens, res.TotalDuration.Round(time.Millisecond), res.Content)
}

// outputCap scales a byte limit to the context window so a single tool
// result never takes more than about a quarter of it.
func (a *Agent) outputCap(limit int) int {
	if a.NumCtx > 0 {
		return min(limit, a.NumCtx) // ~NumCtx bytes ≈ NumCtx/4 tokens
	}
	return limit
}

func without(tools []string, drop string) []string {
	var out []string
	for _, t := range tools {
		if t != drop {
			out = append(out, t)
		}
	}
	return out
}

// tools is the coder's tool set for the current task: what its mode
// needs (a general question gets only finish), minus explore when the
// coder already has every file, minus every file-changing tool when the
// user asked for no changes.
func (a *Agent) tools(r *role) []string {
	if r != coderRole {
		return r.tools
	}
	if a.answerNow {
		return []string{ToolFinish} // reading budget for a question is spent
	}
	tools := modeTools(a.mode, a.task, r.tools)
	if a.noExplore {
		tools = without(tools, ToolExplore)
	}
	if a.readOnly {
		for _, t := range []string{ToolWrite, ToolEdit, ToolDelete} {
			tools = without(tools, t)
		}
	}
	return tools
}

func (a *Agent) allowed(r *role, tool string) bool {
	for _, t := range a.tools(r) {
		if t == tool {
			return true
		}
	}
	return false
}

// schemaFor returns the output schema for r, limited to a.tools(r), so
// the model cannot pick a tool the task does not allow.
func (a *Agent) schemaFor(r *role) json.RawMessage {
	tools := a.tools(r)
	if len(tools) == len(r.tools) {
		return r.schema
	}
	key := strings.Join(tools, ",")
	if s, ok := a.schemas[key]; ok {
		return s
	}
	if a.schemas == nil {
		a.schemas = map[string]json.RawMessage{}
	}
	a.schemas[key] = schemaFor(tools, r.report...)
	return a.schemas[key]
}

// temperature is low for precise edits, raised after a failed step so the
// model does not resample the same mistake.
func (a *Agent) temperature() float64 {
	if a.retry {
		return 0.6
	}
	return 0.2
}

func estimateTokens(s string) int { return len(s)/4 + 4 }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n… [truncated %d bytes]", len(s)-cut)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > n {
		r := []rune(s)
		return string(r[:n-1]) + "…"
	}
	return s
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return oneLine(l, 60)
}

var reThought = regexp.MustCompile(`"thought"\s*:\s*"((?:[^"\\]|\\.)*)("?)`)

// shortenThought cuts the "thought" of an earlier reply to a few words.
func shortenThought(raw string) string {
	loc := reThought.FindStringSubmatchIndex(raw)
	if loc == nil || loc[5] == loc[4] || loc[3]-loc[2] <= 60 { // missing, unterminated or short
		return raw
	}
	t, _ := partialThought(raw)
	short, _ := json.Marshal(oneLine(t, 50))
	return raw[:loc[2]-1] + string(short) + raw[loc[3]+1:]
}

// partialThought extracts the "thought" field from a reply that is still
// streaming, and whether it is complete (the model has moved on).
func partialThought(partial string) (string, bool) {
	m := reThought.FindStringSubmatch(partial)
	if m == nil {
		return "", false
	}
	t := strings.NewReplacer(`\n`, " ", `\"`, `"`, `\\`, `\`, `\t`, " ").Replace(m[1])
	return strings.TrimSpace(t), m[2] == `"`
}

// jsonObject returns the first complete JSON object in s (for replies such
// as "```json\n{...}\n```" or "Here is my action: {...}"), or "".
func jsonObject(s string) string {
	for i := strings.IndexByte(s, '{'); i >= 0; {
		dec := json.NewDecoder(strings.NewReader(s[i:]))
		var v map[string]json.RawMessage
		if dec.Decode(&v) == nil {
			return strings.TrimSpace(s[i : i+int(dec.InputOffset())])
		}
		j := strings.IndexByte(s[i+1:], '{')
		if j < 0 {
			break
		}
		i += 1 + j
	}
	return ""
}
