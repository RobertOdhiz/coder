package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

// Gemini talks to Google's native Gemini API (generateContent).
type Gemini struct {
	BaseURL string
	Key     string
	HTTP    *http.Client

	mu       sync.Mutex
	noSchema map[string]bool // models that rejected responseJsonSchema
}

func NewGemini(baseURL, key string) *Gemini {
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com/v1beta"
	}
	return &Gemini{BaseURL: strings.TrimRight(baseURL, "/"), Key: key, HTTP: &http.Client{}, noSchema: map[string]bool{}}
}

type gemPart struct {
	Text    string `json:"text,omitempty"`
	Thought bool   `json:"thought,omitempty"`
}

type gemContent struct {
	Role  string    `json:"role,omitempty"`
	Parts []gemPart `json:"parts"`
}

func (c *Gemini) Chat(ctx context.Context, req ollama.ChatRequest, onToken func(string)) (ollama.ChatResult, error) {
	start := time.Now()
	var system []string
	var contents []gemContent
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			system = append(system, m.Content)
		case "assistant":
			contents = append(contents, gemContent{Role: "model", Parts: []gemPart{{Text: m.Content}}})
		default:
			contents = append(contents, gemContent{Role: "user", Parts: []gemPart{{Text: m.Content}}})
		}
	}
	for attempt := 0; ; attempt++ {
		c.mu.Lock()
		noSchema := c.noSchema[req.Model]
		c.mu.Unlock()
		gen := map[string]any{
			"temperature":     req.Options.Temperature,
			"maxOutputTokens": max(req.Options.NumPredict, remoteMaxTokens),
		}
		sys := strings.Join(system, "\n\n")
		if len(req.Format) > 0 {
			gen["responseMimeType"] = "application/json"
			if noSchema {
				// Without schema enforcement the model must be told the shape.
				sys = withSchemaInstruction([]ollama.Message{{Role: "system", Content: sys}}, req.Format)[0].Content
			} else {
				gen["responseJsonSchema"] = req.Format
			}
		}
		body := map[string]any{"contents": contents, "generationConfig": gen}
		if sys != "" {
			body["systemInstruction"] = gemContent{Parts: []gemPart{{Text: sys}}}
		}
		res, status, msg, err := c.stream(ctx, req.Model, body, onToken)
		if err == nil {
			res.TotalDuration = time.Since(start)
			return res.ChatResult, nil
		}
		if attempt >= 4 {
			return res.ChatResult, unavailable("gemini", status, msg, res.retryAfter, err)
		}
		switch {
		case status == http.StatusBadRequest && len(req.Format) > 0 && !noSchema && strings.Contains(strings.ToLower(msg), "schema"):
			c.mu.Lock()
			c.noSchema[req.Model] = true
			c.mu.Unlock()
		case retryable(status):
			if werr := wait(ctx, attempt, res.retryAfter); werr != nil {
				return res.ChatResult, werr
			}
		default:
			return res.ChatResult, unavailable("gemini", status, msg, res.retryAfter, err)
		}
	}
}

func (c *Gemini) stream(ctx context.Context, model string, body map[string]any, onToken func(string)) (streamResult, int, string, error) {
	var res streamResult
	b, _ := json.Marshal(body)
	u := c.BaseURL + "/models/" + url.PathEscape(model) + ":streamGenerateContent?alt=sse"
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return res, 0, "", err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("x-goog-api-key", c.Key)
	resp, err := c.HTTP.Do(hreq)
	if err != nil {
		return res, 0, "", fmt.Errorf("gemini: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		res.retryAfter = retryAfter(resp)
		msg := errorText(resp)
		return res, resp.StatusCode, msg, fmt.Errorf("gemini: %s", describeStatus(resp.StatusCode, msg))
	}
	var sb strings.Builder
	var blocked string
	err = readSSE(resp.Body, func(data []byte) error {
		var ch struct {
			Candidates []struct {
				Content      gemContent `json:"content"`
				FinishReason string     `json:"finishReason"`
			} `json:"candidates"`
			PromptFeedback struct {
				BlockReason string `json:"blockReason"`
			} `json:"promptFeedback"`
			Usage struct {
				Prompt     int `json:"promptTokenCount"`
				Candidates int `json:"candidatesTokenCount"`
				Thoughts   int `json:"thoughtsTokenCount"`
			} `json:"usageMetadata"`
		}
		if err := json.Unmarshal(data, &ch); err != nil {
			return fmt.Errorf("gemini: bad stream chunk: %w", err)
		}
		if r := ch.PromptFeedback.BlockReason; r != "" {
			blocked = r
		}
		for _, cand := range ch.Candidates {
			for _, p := range cand.Content.Parts {
				if p.Thought || p.Text == "" {
					continue // the model's own reasoning is not part of the reply
				}
				sb.WriteString(p.Text)
				if onToken != nil {
					onToken(p.Text)
				}
			}
			if r := cand.FinishReason; r == "SAFETY" || r == "PROHIBITED_CONTENT" || r == "BLOCKLIST" {
				blocked = r
			}
		}
		if ch.Usage.Prompt > 0 {
			res.PromptTokens, res.ResponseTokens = ch.Usage.Prompt, ch.Usage.Candidates+ch.Usage.Thoughts
		}
		return nil
	})
	res.Content = sb.String()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && res.Content == "" && blocked != "" {
		err = fmt.Errorf("gemini declined this request (%s)", strings.ToLower(blocked))
	}
	return res, resp.StatusCode, "", err
}

// Models lists the Gemini models that can generate content.
func (c *Gemini) Models(ctx context.Context) ([]string, error) {
	var ids []string
	token := ""
	for page := 0; page < 10; page++ {
		var out struct {
			Models []struct {
				Name    string   `json:"name"`
				Methods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
			Next string `json:"nextPageToken"`
		}
		u := c.BaseURL + "/models?pageSize=1000"
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		if err := getJSON(ctx, c.HTTP, u, map[string]string{"x-goog-api-key": c.Key}, &out); err != nil {
			return nil, fmt.Errorf("gemini: %w", err)
		}
		for _, m := range out.Models {
			id := strings.TrimPrefix(m.Name, "models/")
			for _, meth := range m.Methods {
				if meth == "generateContent" && chatModel(id) {
					ids = append(ids, id)
					break
				}
			}
		}
		if token = out.Next; token == "" {
			break
		}
	}
	return ids, nil
}
