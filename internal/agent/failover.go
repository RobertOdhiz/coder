package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

// Alternative is a model the user may switch to when the current one is
// unavailable (rate limited, out of quota, down, or rejecting its key).
type Alternative struct {
	Model   string
	Local   bool // an Ollama model on this computer
	NumCtx  int
	Threads int
}

const (
	defaultWait  = 30 * time.Second
	maxWait      = 5 * time.Minute
	maxFailovers = 6 // questions per model call before giving up
)

// Specialist is an automatically selected model and its runtime budget.
type Specialist struct {
	Model   string
	NumCtx  int
	Threads int
}

func (a *Agent) specialistModel(configured string) string {
	switch configured {
	case "main":
		return ""
	case "":
		if a.specialist.Model != a.Model {
			return a.specialist.Model
		}
		return ""
	default:
		return configured
	}
}

func (a *Agent) specialistContext(model string) int {
	if model != "" && model == a.specialist.Model && a.specialist.NumCtx > 0 {
		return min(a.NumCtx, a.specialist.NumCtx)
	}
	return a.NumCtx
}

// chatWithModel uses a configured specialist without changing the main
// model or sending this role's evidence to a fallback provider.
func (a *Agent) chatWithModel(ctx context.Context, model string, req ollama.ChatRequest, onToken func(string), events chan<- Event) (ollama.ChatResult, error) {
	if model == "" {
		return a.chat(ctx, req, onToken, events)
	}
	req.Model = model
	req.Options.NumCtx = a.specialistContext(model)
	if model == a.specialist.Model && a.specialist.Threads > 0 {
		req.Options.NumThread = a.specialist.Threads
	}
	return a.Client.Chat(ctx, req, onToken)
}

// chat runs one model call. If the model is unavailable it asks the user
// whether to wait, switch to another provider or fall back to a local
// model, and tries again. Headless runs take the recommended choice.
func (a *Agent) chat(ctx context.Context, req ollama.ChatRequest, onToken func(string), events chan<- Event) (ollama.ChatResult, error) {
	failed := make(map[string]bool)
	for tries := 0; ; tries++ {
		req.Model = a.Model
		req.Options.NumCtx, req.Options.NumThread = a.NumCtx, a.Threads
		res, err := a.Client.Chat(ctx, req, onToken)
		var ue *ollama.UnavailableError
		if err == nil || ctx.Err() != nil || !errors.As(err, &ue) || tries >= maxFailovers {
			return res, err
		}
		failed[a.Model] = true
		if !a.failover(ctx, ue, failed, events) {
			return res, err
		}
	}
}

// failover asks what to do about an unavailable model and does it. It
// reports false if the user declined or there is nothing to offer.
func (a *Agent) failover(ctx context.Context, ue *ollama.UnavailableError, failed map[string]bool, events chan<- Event) bool {
	wait := ue.RetryAfter
	if wait <= 0 {
		wait = defaultWait
	}
	wait = min(wait, maxWait)
	canWait := ue.Reason == ollama.RateLimited || ue.Reason == ollama.Down

	var alts []Alternative
	if a.Alternatives != nil {
		for _, alt := range a.Alternatives(a.Model) {
			if !failed[alt.Model] {
				alts = append(alts, alt)
			}
		}
	}
	if !canWait && len(alts) == 0 {
		return false
	}

	type choice struct {
		opt Option
		alt *Alternative // nil: wait
	}
	var choices []choice
	if canWait {
		why := "keeps the same model; coder tries again after the wait"
		choices = append(choices, choice{opt: Option{Label: fmt.Sprintf("Wait %s and try %s again", fmtWait(wait), a.Model), Why: why,
			Recommended: ue.Reason == ollama.RateLimited && wait <= time.Minute || len(alts) == 0}})
	}
	for i := range alts {
		alt := &alts[i]
		o := Option{Label: "Switch to " + alt.Model, Why: "a hosted model from another provider you connected"}
		if alt.Local {
			o = Option{Label: "Use the local model " + alt.Model, Why: "runs on this computer: free and private, but slower"}
		}
		choices = append(choices, choice{opt: o, alt: alt})
	}
	if !choices[0].opt.Recommended {
		i := 0
		if choices[0].alt == nil {
			i = 1
		}
		choices[i].opt.Recommended = true
	}

	provider := ue.Provider
	if provider == "ollama" {
		provider = "Ollama"
	}
	text := fmt.Sprintf("%s is %s, so %s cannot answer right now (%s). What should coder do?",
		provider, ue.Reason, a.Model, oneLine(ue.Error(), 160))
	if ue.Reason == ollama.BadKey {
		text += " To fix the key, run: coder add " + ue.Provider
	}
	opts := make([]Option, len(choices))
	for i, c := range choices {
		opts[i] = c.opt
	}
	reply := make(chan string, 1)
	select {
	case events <- EvQuestion{Text: text, Options: opts, Reply: reply, Automatic: true}:
	case <-ctx.Done():
		return false
	}
	var ans string
	select {
	case ans = <-reply:
	case <-ctx.Done():
		return false
	}
	ans = strings.TrimSpace(strings.TrimPrefix(ans, "I choose:"))
	if first, _, ok := strings.Cut(ans, ";"); ok {
		ans = strings.TrimSpace(first)
	}
	for _, c := range choices {
		if ans != c.opt.Label {
			continue
		}
		if c.alt == nil {
			events <- EvStatus{Text: fmt.Sprintf("waiting %s for %s", fmtWait(wait), provider)}
			t := time.NewTimer(wait)
			defer t.Stop()
			select {
			case <-t.C:
				return true
			case <-ctx.Done():
				return false
			}
		}
		a.Model, a.Config.Model = c.alt.Model, c.alt.Model
		if a.ChooseSpecialist != nil {
			a.specialist = a.ChooseSpecialist(a.Model)
		}
		if c.alt.NumCtx > 0 {
			a.NumCtx = c.alt.NumCtx
		}
		if c.alt.Threads > 0 {
			a.Threads = c.alt.Threads
		}
		events <- EvModelChanged{Model: a.Model, NumCtx: a.NumCtx, Threads: a.Threads}
		return true
	}
	return false
}

func fmtWait(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", max(1, int((d+time.Second-1)/time.Second)))
	}
	return strings.TrimSuffix(d.Round(time.Second).String(), "0s")
}
