package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/ollama"
)

// flaky fails the first n calls to some models as unavailable.
type flaky struct {
	mu     sync.Mutex
	fail   map[string]int
	reason string
	calls  []string
}

func (f *flaky) Chat(ctx context.Context, req ollama.ChatRequest, on func(string)) (ollama.ChatResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.Model)
	if f.fail[req.Model] != 0 {
		f.fail[req.Model]--
		prov, _, _ := strings.Cut(req.Model, "/")
		return ollama.ChatResult{}, &ollama.UnavailableError{Provider: prov, Reason: f.reason, RetryAfter: 10 * time.Millisecond, Err: errString("HTTP 429: slow down")}
	}
	if strings.Contains(req.Messages[0].Content, "You check an answer") {
		return ollama.ChatResult{Content: `{"answers_question":true,"unsupported":"","ok":true}`}, nil
	}
	return ollama.ChatResult{Content: "{\"thought\":\"d\",\"tool\":\"finish\",\"message\":\"Done: `x = 1` (a.py:1).\"}"}, nil
}

type errString string

func (e errString) Error() string { return string(e) }

// runFailover runs a question with client, answering any failover
// question with pick(options) and returning the questions asked.
func runFailover(t *testing.T, c *flaky, pick func([]Option) string) (EvDone, []EvQuestion, []EvModelChanged) {
	t.Helper()
	a, _ := newAgent(t, nil, config.Default())
	a.WS.WriteFile("a.py", []byte("x = 1\n"))
	a.Client, a.Model = c, "groq/llama"
	a.Alternatives = func(cur string) []Alternative {
		return []Alternative{{Model: "gemini/gemini-2.5-pro", NumCtx: 32768}, {Model: "qwen2.5-coder:7b", Local: true, NumCtx: 8192}}
	}
	ch := make(chan Event, 16)
	go a.Run(context.Background(), "what is x in a.py?", nil, ch)
	var qs []EvQuestion
	var sw []EvModelChanged
	for e := range ch {
		switch ev := e.(type) {
		case EvQuestion:
			qs = append(qs, ev)
			ev.Reply <- pick(ev.Options)
		case EvModelChanged:
			sw = append(sw, ev)
		case EvDone:
			return ev, qs, sw
		}
	}
	t.Fatal("no EvDone")
	return EvDone{}, nil, nil
}

func choose(label string) func([]Option) string {
	return func(opts []Option) string {
		for _, o := range opts {
			if strings.HasPrefix(o.Label, label) {
				return "I choose: " + o.Label
			}
		}
		return ""
	}
}

func recommended(opts []Option) string {
	for _, o := range opts {
		if o.Recommended {
			return "I choose: " + o.Label
		}
	}
	return ""
}

func TestFailoverSwitchesProvider(t *testing.T) {
	c := &flaky{fail: map[string]int{"groq/llama": -1}, reason: ollama.RateLimited}
	d, qs, sw := runFailover(t, c, choose("Switch to gemini"))
	if d.Err != nil || !strings.Contains(d.Summary, "x = 1") {
		t.Fatalf("done = %+v", d)
	}
	if len(qs) != 1 || len(sw) != 1 || sw[0].Model != "gemini/gemini-2.5-pro" || sw[0].NumCtx != 32768 {
		t.Fatalf("questions %d switches %+v", len(qs), sw)
	}
	labels := []string{}
	for _, o := range qs[0].Options {
		labels = append(labels, o.Label)
	}
	if !strings.Contains(qs[0].Text, "groq is rate limited") || strings.Join(labels, " | ") !=
		"Wait 1s and try groq/llama again | Switch to gemini/gemini-2.5-pro | Use the local model qwen2.5-coder:7b" {
		t.Fatalf("question %q options %v", qs[0].Text, labels)
	}
	for _, m := range c.calls[1:] {
		if m != "gemini/gemini-2.5-pro" {
			t.Fatalf("every later call should use the new model: %v", c.calls)
		}
	}
}

func TestFailoverWaitsThenRetries(t *testing.T) {
	c := &flaky{fail: map[string]int{"groq/llama": 1}, reason: ollama.RateLimited}
	d, qs, sw := runFailover(t, c, recommended) // a short rate limit: waiting is recommended
	if d.Err != nil || len(qs) != 1 || len(sw) != 0 || !strings.HasPrefix(recommended(qs[0].Options), "I choose: Wait") {
		t.Fatalf("done %+v questions %d switches %d", d, len(qs), len(sw))
	}
}

func TestFailoverQuotaOffersNoWait(t *testing.T) {
	c := &flaky{fail: map[string]int{"groq/llama": -1}, reason: ollama.OutOfQuota}
	d, qs, sw := runFailover(t, c, recommended)
	if d.Err != nil || len(sw) != 1 || sw[0].Model != "gemini/gemini-2.5-pro" {
		t.Fatalf("done %+v switches %+v", d, sw)
	}
	for _, o := range qs[0].Options {
		if strings.HasPrefix(o.Label, "Wait") {
			t.Fatal("waiting does not help when the quota is used up")
		}
	}
}

func TestFailoverToLocalModel(t *testing.T) {
	c := &flaky{fail: map[string]int{"groq/llama": -1}, reason: ollama.Down}
	d, _, sw := runFailover(t, c, choose("Use the local model"))
	if d.Err != nil || len(sw) != 1 || sw[0].Model != "qwen2.5-coder:7b" || sw[0].NumCtx != 8192 {
		t.Fatalf("done %+v switches %+v", d, sw)
	}
}

func TestFailoverDeclinedStops(t *testing.T) {
	c := &flaky{fail: map[string]int{"groq/llama": -1}, reason: ollama.RateLimited}
	d, qs, _ := runFailover(t, c, func([]Option) string { return "" })
	if d.Err == nil || len(qs) != 1 || !strings.Contains(d.Err.Error(), "slow down") {
		t.Fatalf("done %+v after %d questions", d, len(qs))
	}
}

func TestFailoverSkipsModelsThatAlreadyFailed(t *testing.T) {
	client := &flaky{
		fail:   map[string]int{"groq/llama": -1, "gemini/pro": -1},
		reason: ollama.OutOfQuota,
	}
	a := &Agent{Client: client, Model: "groq/llama"}
	a.Alternatives = func(current string) []Alternative {
		if current == "groq/llama" {
			return []Alternative{{Model: "gemini/pro"}}
		}
		return []Alternative{{Model: "groq/llama"}, {Model: "local", Local: true}}
	}
	events := make(chan Event, 8)
	done := make(chan error, 1)
	go func() {
		_, err := a.chat(context.Background(), ollama.ChatRequest{
			Messages: []ollama.Message{{Role: "system", Content: "test"}},
		}, nil, events)
		done <- err
		close(events)
	}()
	for event := range events {
		if question, ok := event.(EvQuestion); ok {
			question.Reply <- recommended(question.Options)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(client.calls, ","); got != "groq/llama,gemini/pro,local" {
		t.Fatalf("models called: %s", got)
	}
}
