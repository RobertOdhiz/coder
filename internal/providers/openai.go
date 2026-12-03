package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

// OpenAI talks to any OpenAI-compatible Chat Completions API.
//
// Services differ in which parameters they accept (reasoning models want
// max_completion_tokens and no temperature; some reject response_format),
// so a 400 that names a parameter adjusts the request and retries, and
// the adjustment is remembered per model.
type OpenAI struct {
	Name    string
	BaseURL string
	Key     string
	HTTP    *http.Client

	mu     sync.Mutex
	quirks map[string]quirks
}

type quirks struct {
	completionTokens bool // send max_completion_tokens instead of max_tokens
	noTemperature    bool
	noJSONMode       bool
}

func NewOpenAI(name, baseURL, key string) *OpenAI {
	return &OpenAI{Name: name, BaseURL: strings.TrimRight(baseURL, "/"), Key: key, HTTP: &http.Client{}, quirks: map[string]quirks{}}
}

// remoteMaxTokens is the reply cap for hosted models: higher than for local
// ones, since reasoning models spend part of it before answering.
const remoteMaxTokens = 8192

func (c *OpenAI) Chat(ctx context.Context, req ollama.ChatRequest, onToken func(string)) (ollama.ChatResult, error) {
	start := time.Now()
	msgs := withSchemaInstruction(req.Messages, req.Format)
	for attempt := 0; ; attempt++ {
		c.mu.Lock()
		q := c.quirks[req.Model]
		c.mu.Unlock()
		body := map[string]any{"model": req.Model, "messages": msgs, "stream": true}
		max := max(req.Options.NumPredict, remoteMaxTokens)
		if q.completionTokens {
			body["max_completion_tokens"] = max
		} else {
			body["max_tokens"] = max
		}
		if !q.noTemperature {
			body["temperature"] = req.Options.Temperature
		}
		if len(req.Format) > 0 && !q.noJSONMode && c.Name != ollamaCloud {
			body["response_format"] = map[string]string{"type": "json_object"}
		}
		res, status, msg, err := c.stream(ctx, body, onToken)
		if err == nil {
			res.TotalDuration = time.Since(start)
			return res.ChatResult, nil
		}
		if attempt >= 4 {
			return res.ChatResult, unavailable(c.Name, status, msg, res.retryAfter, err)
		}
		switch {
		case status == http.StatusBadRequest && adjust(&q, msg),
			status == http.StatusOK && res.Content == "" && body["response_format"] != nil && strings.Contains(strings.ToLower(msg), "failed to validate json"):
			if status == http.StatusOK {
				q.noJSONMode = true
			}
			c.mu.Lock()
			c.quirks[req.Model] = q
			c.mu.Unlock()
		case retryable(status):
			if werr := wait(ctx, attempt, res.retryAfter); werr != nil {
				return res.ChatResult, werr
			}
		default:
			return res.ChatResult, unavailable(c.Name, status, msg, res.retryAfter, err)
		}
	}
}

// adjust changes q for a 400 that names an unsupported parameter, and
// reports whether it changed anything.
func adjust(q *quirks, msg string) bool {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "max_tokens") && !q.completionTokens:
		q.completionTokens = true
	case strings.Contains(m, "temperature") && !q.noTemperature:
		q.noTemperature = true
	case (strings.Contains(m, "response_format") || strings.Contains(m, "json")) && !q.noJSONMode:
		q.noJSONMode = true
	default:
		return false
	}
	return true
}

type streamResult struct {
	ollama.ChatResult
	retryAfter time.Duration
}

func (c *OpenAI) stream(ctx context.Context, body map[string]any, onToken func(string)) (streamResult, int, string, error) {
	var res streamResult
	b, _ := json.Marshal(body)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return res, 0, "", err
	}
	hreq.Header.Set("Content-Type", "application/json")
	if c.Key != "" {
		hreq.Header.Set("Authorization", "Bearer "+c.Key)
	}
	resp, err := c.HTTP.Do(hreq)
	if err != nil {
		return res, 0, "", fmt.Errorf("%s: %w", c.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		res.retryAfter = retryAfter(resp)
		msg := errorText(resp)
		return res, resp.StatusCode, msg, fmt.Errorf("%s: %s", c.Name, describeStatus(resp.StatusCode, msg))
	}
	var sb strings.Builder
	var streamError string
	err = readSSE(resp.Body, func(data []byte) error {
		var ch struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *usage `json:"usage"`
			XGroq struct {
				Usage *usage `json:"usage"`
			} `json:"x_groq"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &ch); err != nil {
			return fmt.Errorf("%s: bad stream chunk: %w", c.Name, err)
		}
		if ch.Error != nil {
			streamError = ch.Error.Message
			return fmt.Errorf("%s: %s", c.Name, streamError)
		}
		for _, choice := range ch.Choices {
			if t := choice.Delta.Content; t != "" {
				sb.WriteString(t)
				if onToken != nil {
					onToken(t)
				}
			}
		}
		for _, u := range []*usage{ch.Usage, ch.XGroq.Usage} {
			if u != nil {
				res.PromptTokens, res.ResponseTokens = u.Prompt, u.Completion
			}
		}
		return nil
	})
	res.Content = sb.String()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return res, resp.StatusCode, streamError, err
}

type usage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
}

// Models lists the chat models the service offers.
func (c *OpenAI) Models(ctx context.Context) ([]string, error) {
	if c.Name == ollamaCloud {
		var catalog struct {
			Models []struct {
				Name         string   `json:"name"`
				Capabilities []string `json:"capabilities"`
			} `json:"models"`
		}
		url := strings.TrimSuffix(c.BaseURL, "/v1") + "/api/tags"
		if err := getJSON(ctx, c.HTTP, url, map[string]string{"Authorization": "Bearer " + c.Key}, &catalog); err != nil {
			return nil, fmt.Errorf("%s: %w", c.Name, err)
		}
		var ids []string
		for _, model := range catalog.Models {
			if model.Name != "" && (slices.Contains(model.Capabilities, "completion") || len(model.Capabilities) == 0 && chatModel(model.Name)) {
				ids = append(ids, model.Name)
			}
		}
		return ids, nil
	}

	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := getJSON(ctx, c.HTTP, c.BaseURL+"/models", map[string]string{"Authorization": "Bearer " + c.Key}, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", c.Name, err)
	}
	var ids []string
	for _, m := range out.Data {
		if chatModel(m.ID) {
			ids = append(ids, strings.TrimPrefix(m.ID, "models/"))
		}
	}
	return ids, nil
}

// chatModel filters out embedding, speech, image and moderation models.
func chatModel(id string) bool {
	l := strings.ToLower(id)
	for _, w := range []string{"embed", "tts", "whisper", "dall-e", "image", "audio", "moderation", "realtime", "transcribe", "search", "guard", "speech", "davinci", "babbage", "veo", "imagen"} {
		if strings.Contains(l, w) {
			return false
		}
	}
	return true
}

// ---- shared helpers -------------------------------------------------------

// withSchemaInstruction tells the model the JSON shape it must reply with.
// Hosted APIs cannot all enforce coder's schema (a union of one object per
// tool), so it is stated in the system prompt as well.
func withSchemaInstruction(msgs []ollama.Message, schema json.RawMessage) []ollama.Message {
	if len(schema) == 0 {
		return msgs
	}
	note := "\n\nReply with exactly one JSON object and nothing else (no prose, no code fences). It must match this JSON Schema:\n" + string(schema)
	out := append([]ollama.Message(nil), msgs...)
	if len(out) > 0 && out[0].Role == "system" {
		out[0].Content += note
	} else {
		out = append([]ollama.Message{{Role: "system", Content: strings.TrimSpace(note)}}, out...)
	}
	return out
}

// readSSE calls fn with each server-sent event's data until [DONE].
func readSSE(r io.Reader, fn func([]byte) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		if len(data) == 0 {
			continue
		}
		if string(data) == "[DONE]" {
			return nil
		}
		if err := fn(data); err != nil {
			return err
		}
	}
	return sc.Err()
}

func getJSON(ctx context.Context, hc *http.Client, url string, headers map[string]string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for k, val := range headers {
		if val != "" && val != "Bearer " {
			req.Header.Set(k, val)
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", describeStatus(resp.StatusCode, errorText(resp)))
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// errorText pulls the message out of an error response.
func errorText(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && len(e.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(e.Error, &obj) == nil && obj.Message != "" {
			return obj.Message
		}
		var s string
		if json.Unmarshal(e.Error, &s) == nil && s != "" {
			return s
		}
	}
	var arr []struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &arr) == nil && len(arr) > 0 && arr[0].Error.Message != "" {
		return arr[0].Error.Message // Gemini sometimes wraps errors in a list
	}
	return strings.TrimSpace(string(b))
}

func describeStatus(code int, msg string) string {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "the API key was rejected (" + msg + "). Check it with: coder providers"
	case http.StatusNotFound:
		return "not found: " + msg
	case http.StatusTooManyRequests:
		return "rate limit or quota reached: " + msg
	}
	return fmt.Sprintf("HTTP %d: %s", code, msg)
}

// unavailable returns err as an *ollama.UnavailableError when the failure
// means the provider cannot be used right now (so the agent can wait or
// switch), and as itself otherwise. A cancelled request stays as it is.
func unavailable(provider string, status int, msg string, retryAfter time.Duration, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if status == 0 && msg == "" {
		msg = err.Error()
	}
	if ue := ollama.Unavailable(provider, status, msg, retryAfter, err); ue != nil {
		return ue
	}
	return err
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500 || status == 0
}

func retryAfter(resp *http.Response) time.Duration {
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(min(s, 60)) * time.Second
	}
	return 0
}

// backoffBase is the first retry delay (shortened in tests).
var backoffBase = time.Second

// wait backs off before a retry: the server's Retry-After, else 1s, 2s, 4s…
func wait(ctx context.Context, attempt int, after time.Duration) error {
	d := after
	if d == 0 {
		d = backoffBase << attempt
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
