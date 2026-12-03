package providers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/RobertOdhiz/coder/internal/agent"
	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/providers"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

// script answers like a hosted model would: coder's steps in order (the
// first one wrapped in a code fence, as hosted models sometimes do), and
// fixed replies for the checker and writer passes.
type script struct {
	mu    sync.Mutex
	steps []string
	i     int
}

func (s *script) reply(prompt string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case strings.Contains(prompt, "You check an answer"):
		return `{"answers_question":true,"unsupported":"","ok":true}`
	case strings.Contains(prompt, "You rewrite a draft"):
		return ""
	}
	if s.i >= len(s.steps) {
		return `{"thought":"done","tool":"finish","message":"out of script"}`
	}
	s.i++
	return s.steps[s.i-1]
}

// prompt is all the text of a request body, to recognise the pass.
func prompt(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	return string(b)
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func runAgent(t *testing.T, llm ollama.Chatter, model string) agent.EvDone {
	t.Helper()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".coder"), 0o755)
	os.WriteFile(filepath.Join(root, "calc.py"), []byte("def add(a, b):\n    return a + b\n"), 0o644)
	ws, _ := workspace.Open(root)
	j, err := journal.Create(ws.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	a := &agent.Agent{Client: llm, WS: ws, Journal: j, Config: config.Default(), Model: model, NumCtx: providers.RemoteNumCtx, Threads: 2}
	ch := make(chan agent.Event, 64)
	go a.Run(context.Background(), "what does add in calc.py return?", nil, ch)
	for e := range ch {
		if d, ok := e.(agent.EvDone); ok {
			return d
		}
	}
	t.Fatal("no EvDone")
	return agent.EvDone{}
}

var steps = []string{
	"```json\n{\"thought\":\"look\",\"tool\":\"read_file\",\"path\":\"calc.py\"}\n```",
	"{\"thought\":\"answer\",\"tool\":\"finish\",\"message\":\"`add` returns the sum: `return a + b` (calc.py:2).\",\"not_done\":\"\",\"unsure\":\"\",\"next\":\"\"}",
}

func checkDone(t *testing.T, d agent.EvDone) {
	t.Helper()
	if d.Err != nil || !strings.Contains(d.Summary, "return a + b") {
		t.Fatalf("done = %+v", d)
	}
}

func TestAgentOverOpenAICompatible(t *testing.T) {
	s := &script{steps: steps}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", jsonString(s.reply(prompt(r))))
	}))
	defer srv.Close()
	r, _ := providers.NewRouter(ollama.New(), nil)
	r.Add("groq", providers.NewOpenAI("groq", srv.URL, "k"))
	checkDone(t, runAgent(t, r, "groq/llama-3.3-70b-versatile"))
}

func TestAgentOverGemini(t *testing.T) {
	s := &script{steps: steps}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":%s}]}}]}\n\n", jsonString(s.reply(prompt(r))))
	}))
	defer srv.Close()
	r, _ := providers.NewRouter(ollama.New(), nil)
	r.Add("gemini", providers.NewGemini(srv.URL, "k"))
	checkDone(t, runAgent(t, r, "gemini/gemini-2.5-pro"))
}

func TestAgentOverClaude(t *testing.T) {
	s := &script{steps: steps}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := s.reply(prompt(r))
		w.Header().Set("Content-Type", "text/event-stream")
		ev := func(name, data string) { fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data) }
		ev("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`)
		ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+jsonString(text)+`}}`)
		ev("content_block_stop", `{"type":"content_block_stop","index":0}`)
		ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
		ev("message_stop", `{"type":"message_stop"}`)
	}))
	defer srv.Close()
	r, _ := providers.NewRouter(ollama.New(), nil)
	r.Add("anthropic", providers.NewAnthropic("k", option.WithBaseURL(srv.URL)))
	checkDone(t, runAgent(t, r, "anthropic/claude-opus-5-5"))
}

func TestAgentOverOllamaCloud(t *testing.T) {
	s := &script{steps: steps}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing cloud credentials")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/tags":
			fmt.Fprint(w, `{"models":[{"name":"gemma4:31b"},{"name":"nomic-embed-text"}]}`)
		case "/v1/chat/completions":
			body := prompt(r)
			if !strings.Contains(body, `"model":"gemma4:31b"`) || strings.Contains(body, `"response_format":`) {
				t.Errorf("unexpected chat request: %s", body)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", jsonString(s.reply(body)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	router, errs := providers.NewRouter(nil, []providers.Provider{{
		Name: "ollama-cloud", Kind: providers.KindOpenAI, BaseURL: srv.URL + "/v1", APIKey: "test-key",
	}})
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	models, errs := router.RemoteModels(context.Background())
	if len(errs) != 0 || len(models) != 1 || models[0].Name != "ollama-cloud/gemma4:31b" {
		t.Fatalf("models: %v, errors: %v", models, errs)
	}
	checkDone(t, runAgent(t, router, models[0].Name))
}

func TestAgentRecoversFromGroqJSONStreamError(t *testing.T) {
	s := &script{steps: steps}
	var rejected int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := prompt(r)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, `"response_format":`) {
			rejected++
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"Failed to validate JSON. Please adjust your prompt. See 'failed_generation' for more details.\"}}\n\n")
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", jsonString(s.reply(body)))
	}))
	defer srv.Close()
	router, _ := providers.NewRouter(nil, nil)
	router.Add("groq", providers.NewOpenAI("groq", srv.URL, "k"))
	checkDone(t, runAgent(t, router, "groq/openai/gpt-oss-120b"))
	if rejected != 1 {
		t.Fatalf("JSON mode was rejected %d times, want once", rejected)
	}
}
