package agent

import "github.com/RobertOdhiz/coder/internal/journal"

// Event is sent from the agent goroutine to the UI.
type Event interface{ isEvent() }

// EvStatus is a transient status line (e.g. "thinking", "running go test").
type EvStatus struct{ Text string }

// EvTokens reports streamed output tokens for the current step.
type EvTokens struct{ N int }

// EvThinking streams the model's reasoning for the current step while it
// is generated. Writing is true once the reasoning is complete and the
// model is producing the action itself (e.g. code for an edit).
type EvThinking struct {
	Role    string
	Text    string
	Writing bool
}

// EvStep is one completed model decision.
type EvStep struct {
	Role    string // "coder", "explorer", ...
	Step    int
	Action  Action
	Summary string // one-line human description, e.g. "edit main.go"
}

// EvToolResult is the outcome of executing a tool.
type EvToolResult struct {
	Role   string
	Tool   string
	Output string // possibly truncated
	Err    error
}

// EvChange reports a file change that was applied.
type EvChange struct{ Change journal.Change }

// EvApproval asks the user to allow an action. The UI must send exactly
// one Decision on Reply.
type EvApproval struct {
	Kind   string // "edit", "delete", "command"
	Title  string
	Detail string // diff or command text
	Reply  chan<- Decision
}

// EvModelChanged reports that the agent switched model mid-task because
// the previous one was unavailable. The switch lasts for this session.
type EvModelChanged struct {
	Model   string
	NumCtx  int
	Threads int
}

// EvPlan reports the coder's current checklist.
type EvPlan struct{ Items []PlanItem }

// EvQuestion asks the user something. The UI must send exactly one answer
// on Reply ("" means the user declined).
type EvQuestion struct {
	Text      string
	Options   []Option // choices to pick from; empty means a free-text answer
	Multi     bool     // several options may be chosen
	Automatic bool     // headless runs can choose the recommended option
	Reply     chan<- string
}

// EvSuggest asks the user to run a command themselves, in their own
// terminal: something the agent cannot or should not do (sudo, a login,
// network access the sandbox blocks). The UI must send one SuggestResult.
type EvSuggest struct {
	Command string
	Why     string
	Reply   chan<- SuggestResult
}

// SuggestResult reports what happened to a suggested command.
type SuggestResult struct {
	Ran     bool
	Command string // what the user actually ran (they may edit it)
	Code    int
	Output  string
}

// Option is one answer the agent suggests for a question.
type Option struct {
	Label       string
	Why         string // the agent's reason for this choice
	Recommended bool
}

// EvUsage reports token usage after each model call.
type EvUsage struct {
	PromptTokens, ResponseTokens int
	TotalPrompt, TotalResponse   int
	NumCtx                       int
}

// EvDone ends a task. Err is nil on success.
type EvDone struct {
	Summary string
	Err     error
}

func (EvStatus) isEvent()       {}
func (EvTokens) isEvent()       {}
func (EvThinking) isEvent()     {}
func (EvStep) isEvent()         {}
func (EvToolResult) isEvent()   {}
func (EvChange) isEvent()       {}
func (EvApproval) isEvent()     {}
func (EvUsage) isEvent()        {}
func (EvPlan) isEvent()         {}
func (EvQuestion) isEvent()     {}
func (EvModelChanged) isEvent() {}
func (EvSuggest) isEvent()      {}
func (EvDone) isEvent()         {}

// Decision answers an approval request.
type Decision int

const (
	Deny Decision = iota
	Allow
	AllowAlways // allow this kind of action for the rest of the session
)
