package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

var schema = json.RawMessage(`{"anyOf":[{"type":"object","properties":{"thought":{"type":"string"},"tool":{"const":"finish"},"message":{"type":"string"}},"required":["thought","tool","message"]}]}`)

func chatReq(model string) ollama.ChatRequest {
	return ollama.ChatRequest{Model: model, Format: schema, Options: ollama.Options{Temperature: 0.2, NumPredict: 100},
		Messages: []ollama.Message{{Role: "system", Content: "You are coder."}, {Role: "user", Content: "hi"}, {Role: "assistant", Content: `{"tool":"x"}`}, {Role: "user", Content: "RESULT"}}}
}

// recorder keeps every request body a fake server receives.
type recorder struct {
	mu     sync.Mutex
	bodies []map[string]any
	heads  []http.Header
}

func (r *recorder) add(req *http.Request) map[string]any {
	b, _ := io.ReadAll(req.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	r.mu.Lock()
	r.bodies = append(r.bodies, m)
	r.heads = append(r.heads, req.Header.Clone())
	r.mu.Unlock()
	return m
}

func sse(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, c := range chunks {
		fmt.Fprintf(w, "data: %s\n\n", c)
	}
}

// ---- OpenAI-compatible ----------------------------------------------------

func TestOpenAIStreamsAndSendsJSONMode(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		sse(w, `{"choices":[{"delta":{"content":"{\"tool\":"}}]}`, `{"choices":[{"delta":{"content":"\"finish\"}"}}]}`,
			`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5}}`, "[DONE]")
	}))
	defer srv.Close()
	c := NewOpenAI("groq", srv.URL, "k1")
	var toks []string
	res, err := c.Chat(context.Background(), chatReq("llama"), func(s string) { toks = append(toks, s) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != `{"tool":"finish"}` || len(toks) != 2 || res.PromptTokens != 12 || res.ResponseTokens != 5 {
		t.Fatalf("got %+v %v", res, toks)
	}
	b, h := rec.bodies[0], rec.heads[0]
	if h.Get("Authorization") != "Bearer k1" || b["model"] != "llama" || b["stream"] != true {
		t.Fatalf("request %v %v", h, b)
	}
	if rf, _ := b["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Fatalf("json mode not requested: %v", b)
	}
	sys := b["messages"].([]any)[0].(map[string]any)
	if sys["role"] != "system" || !strings.Contains(sys["content"].(string), `"tool":{"const":"finish"}`) {
		t.Fatalf("the schema should be stated in the system prompt: %v", sys)
	}
}

func TestOpenAIAdaptsToRejectedParameters(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := rec.add(r)
		if _, ok := b["max_tokens"]; ok {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead."}}`)
			return
		}
		if _, ok := b["temperature"]; ok {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"Unsupported value: 'temperature' does not support 0.2 with this model."}}`)
			return
		}
		sse(w, `{"choices":[{"delta":{"content":"ok"}}]}`, "[DONE]")
	}))
	defer srv.Close()
	c := NewOpenAI("openai", srv.URL, "k")
	for i := 0; i < 2; i++ {
		if res, err := c.Chat(context.Background(), chatReq("gpt-5"), nil); err != nil || res.Content != "ok" {
			t.Fatalf("call %d: %v %v", i, res, err)
		}
	}
	// First call: 2 rejections then success; second call remembers.
	if len(rec.bodies) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(rec.bodies))
	}
	last := rec.bodies[3]
	if _, ok := last["max_completion_tokens"]; !ok || last["temperature"] != nil {
		t.Fatalf("adjustments not remembered: %v", last)
	}
}

func TestOpenAIRetriesRateLimits(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"slow down"}}`)
			return
		}
		sse(w, `{"choices":[{"delta":{"content":"ok"}}]}`, "[DONE]")
	}))
	defer srv.Close()
	res, err := NewOpenAI("groq", srv.URL, "k").Chat(context.Background(), chatReq("m"), nil)
	if err != nil || res.Content != "ok" || n != 2 {
		t.Fatalf("%v %v after %d requests", res, err, n)
	}
}

func TestOpenAIBadKeyIsClear(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":{"message":"Invalid API Key"}}`)
	}))
	defer srv.Close()
	_, err := NewOpenAI("groq", srv.URL, "bad").Chat(context.Background(), chatReq("m"), nil)
	if err == nil || !strings.Contains(err.Error(), "API key was rejected") || !strings.Contains(err.Error(), "Invalid API Key") {
		t.Fatalf("got %v", err)
	}
}

func TestOpenAIModelsFiltersNonChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"gpt-5"},{"id":"text-embedding-3-large"},{"id":"whisper-1"},{"id":"llama-3.3-70b-versatile"},{"id":"tts-1"}]}`)
	}))
	defer srv.Close()
	ids, err := NewOpenAI("x", srv.URL, "k").Models(context.Background())
	if err != nil || strings.Join(ids, ",") != "gpt-5,llama-3.3-70b-versatile" {
		t.Fatalf("%v %v", ids, err)
	}
}

// ---- Gemini ------------------------------------------------------------------

func TestGeminiNativeRequestAndStream(t *testing.T) {
	rec := &recorder{}
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.String()
		rec.add(r)
		sse(w,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"thinking…","thought":true}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"tool\":"}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"\"finish\"}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":30,"candidatesTokenCount":4,"thoughtsTokenCount":6}}`)
	}))
	defer srv.Close()
	res, err := NewGemini(srv.URL, "gk").Chat(context.Background(), chatReq("gemini-2.5-pro"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != `{"tool":"finish"}` || res.PromptTokens != 30 || res.ResponseTokens != 10 {
		t.Fatalf("got %+v", res)
	}
	if path != "/models/gemini-2.5-pro:streamGenerateContent?alt=sse" || rec.heads[0].Get("x-goog-api-key") != "gk" {
		t.Fatalf("request %s %v", path, rec.heads[0])
	}
	b := rec.bodies[0]
	contents := b["contents"].([]any)
	roles := []string{}
	for _, c := range contents {
		roles = append(roles, c.(map[string]any)["role"].(string))
	}
	if strings.Join(roles, ",") != "user,model,user" {
		t.Fatalf("roles %v", roles)
	}
	si := b["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"]
	gen := b["generationConfig"].(map[string]any)
	if si != "You are coder." || gen["responseMimeType"] != "application/json" || gen["responseJsonSchema"] == nil {
		t.Fatalf("system %v gen %v", si, gen)
	}
}

func TestGeminiFallsBackWhenSchemaRejected(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := rec.add(r)
		if b["generationConfig"].(map[string]any)["responseJsonSchema"] != nil {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"code":400,"message":"Invalid JSON payload: unknown field responseJsonSchema"}}`)
			return
		}
		sse(w, `{"candidates":[{"content":{"parts":[{"text":"{}"}]}}]}`)
	}))
	defer srv.Close()
	res, err := NewGemini(srv.URL, "k").Chat(context.Background(), chatReq("gemini-x"), nil)
	if err != nil || res.Content != "{}" {
		t.Fatalf("%v %v", res, err)
	}
	si := rec.bodies[1]["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(si, "JSON Schema") {
		t.Fatalf("schema should move into the prompt: %q", si)
	}
}

func TestGeminiBlockedIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"promptFeedback":{"blockReason":"SAFETY"}}`)
	}))
	defer srv.Close()
	_, err := NewGemini(srv.URL, "k").Chat(context.Background(), chatReq("g"), nil)
	if err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("got %v", err)
	}
}

func TestGeminiModelsPagesAndFilters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pageToken") == "" {
			fmt.Fprint(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent","countTokens"]},{"name":"models/text-embedding-004","supportedGenerationMethods":["embedContent"]}],"nextPageToken":"p2"}`)
			return
		}
		fmt.Fprint(w, `{"models":[{"name":"models/gemini-2.5-flash","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer srv.Close()
	ids, err := NewGemini(srv.URL, "k").Models(context.Background())
	if err != nil || strings.Join(ids, ",") != "gemini-2.5-pro,gemini-2.5-flash" {
		t.Fatalf("%v %v", ids, err)
	}
}

// ---- Anthropic (SDK) ------------------------------------------------------------

func anthropicStream(w http.ResponseWriter, text, stop string) {
	w.Header().Set("Content-Type", "text/event-stream")
	ev := func(name, data string) { fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data) }
	ev("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":40,"output_tokens":1}}}`)
	ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	for _, part := range []string{text[:len(text)/2], text[len(text)/2:]} {
		b, _ := json.Marshal(part)
		ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+string(b)+`}}`)
	}
	ev("content_block_stop", `{"type":"content_block_stop","index":0}`)
	ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stop+`"},"usage":{"output_tokens":9}}`)
	ev("message_stop", `{"type":"message_stop"}`)
}

func TestAnthropicRequestAndStream(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		anthropicStream(w, `{"tool":"finish"}`, "end_turn")
	}))
	defer srv.Close()
	c := NewAnthropic("ak", option.WithBaseURL(srv.URL))
	var toks []string
	res, err := c.Chat(context.Background(), chatReq("claude-opus-5-5"), func(s string) { toks = append(toks, s) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != `{"tool":"finish"}` || len(toks) != 2 || res.PromptTokens != 40 || res.ResponseTokens != 9 {
		t.Fatalf("got %+v %v", res, toks)
	}
	b, h := rec.bodies[0], rec.heads[0]
	if (h.Get("X-Api-Key") != "ak" && h.Get("Authorization") != "Bearer ak") || !strings.Contains(h.Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") {
		t.Fatalf("headers %v", h)
	}
	if b["fallbacks"] != "default" || b["temperature"] != nil || b["stream"] != true {
		t.Fatalf("body %v", b)
	}
	sys := b["system"].([]any)[0].(map[string]any)["text"]
	msgs := b["messages"].([]any)
	if sys != "You are coder." || len(msgs) != 3 || msgs[1].(map[string]any)["role"] != "assistant" {
		t.Fatalf("system %v messages %v", sys, msgs)
	}
	format := b["output_config"].(map[string]any)["format"].(map[string]any)
	branch := format["schema"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)
	if format["type"] != "json_schema" || branch["additionalProperties"] != false {
		t.Fatalf("structured output %v", format)
	}
}

func TestAnthropicNoFallbackForOtherModels(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		anthropicStream(w, "{}", "end_turn")
	}))
	defer srv.Close()
	if _, err := NewAnthropic("k", option.WithBaseURL(srv.URL)).Chat(context.Background(), chatReq("claude-haiku-4-5"), nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.bodies[0]["fallbacks"]; ok {
		t.Fatal("fallbacks only for models that accept them")
	}
}

func TestAnthropicRefusalIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicStream(w, "no", "refusal")
	}))
	defer srv.Close()
	_, err := NewAnthropic("k", option.WithBaseURL(srv.URL)).Chat(context.Background(), chatReq("claude-opus-5-5"), nil)
	if err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("got %v", err)
	}
}

func TestAnthropicSchemaRejectedFallsBackToPrompt(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := rec.add(r)
		if b["output_config"] != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"output_config.format.schema: unsupported"}}`)
			return
		}
		anthropicStream(w, "{}", "end_turn")
	}))
	defer srv.Close()
	res, err := NewAnthropic("k", option.WithBaseURL(srv.URL)).Chat(context.Background(), chatReq("claude-opus-5-5"), nil)
	if err != nil || res.Content != "{}" {
		t.Fatalf("%v %v", res, err)
	}
	last := rec.bodies[len(rec.bodies)-1]
	if !strings.Contains(last["system"].([]any)[0].(map[string]any)["text"].(string), "JSON Schema") {
		t.Fatal("schema should move into the system prompt")
	}
}

func TestAnthropicBadKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer srv.Close()
	_, err := NewAnthropic("bad", option.WithBaseURL(srv.URL)).Chat(context.Background(), chatReq("claude-opus-5-5"), nil)
	if err == nil || !strings.Contains(err.Error(), "API key was rejected") || !strings.Contains(err.Error(), "invalid x-api-key") {
		t.Fatalf("got %v", err)
	}
}

func TestStrictSchema(t *testing.T) {
	out := string(strictSchema(json.RawMessage(`{"type":"object","properties":{"a":{"type":"object","properties":{}}}}`)))
	if strings.Count(out, `"additionalProperties":false`) != 2 {
		t.Fatal(out)
	}
}

// ---- router, store, rollout ------------------------------------------------------

type fakeRemote struct{ got string }

func (f *fakeRemote) Chat(ctx context.Context, req ollama.ChatRequest, on func(string)) (ollama.ChatResult, error) {
	f.got = req.Model
	return ollama.ChatResult{Content: "remote"}, nil
}
func (f *fakeRemote) Models(context.Context) ([]string, error) { return []string{"m1", "m2"}, nil }

func TestRouter(t *testing.T) {
	ol := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"message":{"role":"assistant","content":"local"},"done":true}`)
	}))
	defer ol.Close()
	f := &fakeRemote{}
	r := &Router{Ollama: &ollama.Client{Base: ol.URL, HTTP: http.DefaultClient}, remotes: map[string]Remote{}}
	r.Add("groq", f)
	if res, _ := r.Chat(context.Background(), ollama.ChatRequest{Model: "groq/llama-3.3"}, nil); res.Content != "remote" || f.got != "llama-3.3" {
		t.Fatalf("remote: %v %q", res, f.got)
	}
	if res, err := r.Chat(context.Background(), ollama.ChatRequest{Model: "ibm/granite3.3:8b"}, nil); err != nil || res.Content != "local" {
		t.Fatalf("an Ollama name with a slash should stay local: %v %v", res, err)
	}
	ms, errs := r.RemoteModels(context.Background())
	if len(errs) != 0 || len(ms) != 2 || ms[0].Name != "groq/m1" || !r.IsRemote(ms[0].Name) {
		t.Fatalf("%v %v", ms, errs)
	}
}

func TestStoreAndRollout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	for _, pre := range Presets {
		for _, e := range pre.EnvKeys {
			t.Setenv(e, "")
		}
	}
	t.Setenv("CODER_EXPERIMENTAL_PROVIDERS", "")
	if err := Save(Provider{Name: "groq", Kind: KindOpenAI, BaseURL: "u", APIKey: "secret-key-1234"}); err != nil {
		t.Fatal(err)
	}
	if err := Save(Provider{Name: "mistral", Kind: KindOpenAI, BaseURL: "u", APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	ps, err := Load()
	if err != nil || len(ps) != 1 || ps[0].Name != "groq" {
		t.Fatalf("only rolled-out providers load: %v %v", ps, err)
	}
	t.Setenv("CODER_EXPERIMENTAL_PROVIDERS", "1")
	if ps, _ := Load(); len(ps) != 2 {
		t.Fatalf("experimental should load both: %v", ps)
	}
	t.Setenv("CODER_EXPERIMENTAL_PROVIDERS", "")
	t.Setenv("OPENAI_API_KEY", "env-key")
	ps, _ = Load()
	if len(ps) != 2 || ps[1].Name != "openai" {
		t.Fatalf("an env key should enable a preset: %v", ps)
	}
	if k, src := ps[1].Key(); k != "env-key" || src != "$OPENAI_API_KEY" {
		t.Fatal(k, src)
	}
	f, _ := File()
	if st, err := statMode(f); err != nil || st != 0o600 {
		t.Fatalf("key file must be private: %o %v", st, err)
	}
	if ok, _ := Remove("groq"); !ok {
		t.Fatal("remove")
	}
	if Mask("secret-key-1234") != "••••1234" {
		t.Fatal(Mask("secret-key-1234"))
	}
	var stable []string
	for _, p := range Presets {
		if p.Stable {
			stable = append(stable, p.Name)
		}
	}
	if strings.Join(stable, ",") != "anthropic,gemini,openai,groq,ollama-cloud" {
		t.Fatalf("rolled-out providers changed: %v", stable)
	}
}

func statMode(p string) (uint32, error) {
	st, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return uint32(st.Mode().Perm()), nil
}

func TestUnavailableAfterRetries(t *testing.T) {
	backoffBase = time.Millisecond
	defer func() { backoffBase = time.Second }()
	for _, c := range []struct {
		status int
		msg    string
		reason string
	}{
		{429, "Rate limit reached for model", ollama.RateLimited},
		{429, "You exceeded your current quota, please check your plan and billing details", ollama.OutOfQuota},
		{503, "overloaded", ollama.Down},
		{401, "Invalid API Key", ollama.BadKey},
	} {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n++
			w.WriteHeader(c.status)
			fmt.Fprintf(w, `{"error":{"message":%q}}`, c.msg)
		}))
		_, err := NewOpenAI("groq", srv.URL, "k").Chat(context.Background(), chatReq("m"), nil)
		srv.Close()
		var ue *ollama.UnavailableError
		if !errors.As(err, &ue) || ue.Reason != c.reason || ue.Provider != "groq" {
			t.Fatalf("%d %q: got %v", c.status, c.msg, err)
		}
		if c.status == 401 && n != 1 {
			t.Fatalf("a rejected key should not be retried (%d requests)", n)
		}
	}
}

func TestGeminiAndClaudeUnavailable(t *testing.T) {
	backoffBase = time.Millisecond
	defer func() { backoffBase = time.Second }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`)
	}))
	defer srv.Close()
	_, err := NewGemini(srv.URL, "k").Chat(context.Background(), chatReq("g"), nil)
	var ue *ollama.UnavailableError
	if !errors.As(err, &ue) || ue.Reason != ollama.OutOfQuota || ue.Provider != "gemini" {
		t.Fatalf("gemini: %v", err)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(529)
		fmt.Fprint(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	}))
	defer srv2.Close()
	_, err = NewAnthropic("k", option.WithBaseURL(srv2.URL), option.WithMaxRetries(0)).Chat(context.Background(), chatReq("claude-opus-5-5"), nil)
	if !errors.As(err, &ue) || ue.Reason != ollama.Down || ue.Provider != "anthropic" {
		t.Fatalf("claude: %v", err)
	}
}

func TestAlternatives(t *testing.T) {
	r := &Router{remotes: map[string]Remote{}}
	r.Add("groq", &fakeRemote{})
	r.Add("gemini", &fakeRemote{})
	models := []ollama.Model{{Name: "gemma4:12b"}, {Name: "qwen2.5-coder:7b"}, {Name: "groq/llama-3.3-70b-versatile"},
		{Name: "gemini/gemini-2.0-flash"}, {Name: "gemini/gemini-2.5-pro"}}
	got := r.Alternatives("groq/llama-3.3-70b-versatile", models)
	if len(got) != 2 || got[0].Model != "gemini/gemini-2.5-pro" || !got[1].Local || got[1].Model != "qwen2.5-coder:7b" {
		t.Fatalf("from groq: %+v", got)
	}
	got = r.Alternatives("qwen2.5-coder:7b", models)
	if len(got) != 2 || got[0].Provider != "groq" || got[1].Provider != "gemini" {
		t.Fatalf("from local: %+v", got)
	}
}
