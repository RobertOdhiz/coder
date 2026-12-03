// Package ollama is a minimal client for the Ollama HTTP API. It streams
// responses so memory use stays flat regardless of output length.
package ollama

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultHost is used when OLLAMA_HOST is unset.
const DefaultHost = "http://127.0.0.1:11434"

// Client talks to one Ollama server.
type Client struct {
	Base string
	HTTP *http.Client
}

// New returns a client honoring OLLAMA_HOST.
func New() *Client {
	base := os.Getenv("OLLAMA_HOST")
	if base == "" {
		base = DefaultHost
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	// No overall timeout: generations can be long. Callers use contexts.
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: &http.Client{}}
}

// IsLoopback identifies an Ollama server on this computer.
func (c *Client) IsLoopback() bool {
	if c == nil {
		return false
	}
	u, err := url.Parse(c.Base)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// Model is an installed model as reported by /api/tags.
type Model struct {
	Name    string `json:"name"`
	Size    uint64 `json:"size"`
	Details struct {
		Family            string `json:"family"`
		ParameterSize     string `json:"parameter_size"`
		QuantizationLevel string `json:"quantization_level"`
	} `json:"details"`
}

// IsLocalChat excludes known cloud aliases and special-purpose models
// when choosing a local model automatically.
func (m Model) IsLocalChat() bool {
	name := strings.ToLower(m.Name + " " + m.Details.Family)
	if m.Size == 0 {
		return false
	}
	for _, word := range []string{":cloud", "-cloud", "embed", "guard", "rerank", "whisper"} {
		if strings.Contains(name, word) {
			return false
		}
	}
	return true
}

// Models lists locally installed models.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	var out struct {
		Models []Model `json:"models"`
	}
	if err := c.getJSON(ctx, "/api/tags", &out); err != nil {
		return nil, err
	}
	return out.Models, nil
}

// Loaded lists models currently resident in memory (/api/ps).
func (c *Client) Loaded(ctx context.Context) ([]Model, error) {
	var out struct {
		Models []Model `json:"models"`
	}
	if err := c.getJSON(ctx, "/api/ps", &out); err != nil {
		return nil, err
	}
	return out.Models, nil
}

// Chatter is anything that can run a chat: the local Ollama client, or a
// router that also reaches hosted models (see package providers).
type Chatter interface {
	Chat(ctx context.Context, req ChatRequest, onToken func(string)) (ChatResult, error)
}

// Message is one chat turn.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Options are model runtime parameters.
type Options struct {
	NumCtx      int     `json:"num_ctx,omitempty"`
	NumThread   int     `json:"num_thread,omitempty"`
	Temperature float64 `json:"temperature"`
	NumPredict  int     `json:"num_predict,omitempty"`
}

// ChatRequest is the body of /api/chat.
type ChatRequest struct {
	Model     string          `json:"model"`
	Messages  []Message       `json:"messages"`
	Stream    bool            `json:"stream"`
	Format    json.RawMessage `json:"format,omitempty"` // JSON schema constrains output
	Options   Options         `json:"options"`
	KeepAlive string          `json:"keep_alive,omitempty"`
	Think     *bool           `json:"think,omitempty"`
}

// ChatResult is the assembled final response.
type ChatResult struct {
	Content        string
	PromptTokens   int
	ResponseTokens int
	TotalDuration  time.Duration
}

type chatChunk struct {
	Message         Message `json:"message"`
	Done            bool    `json:"done"`
	Error           string  `json:"error"`
	PromptEvalCount int     `json:"prompt_eval_count"`
	EvalCount       int     `json:"eval_count"`
	TotalDuration   int64   `json:"total_duration"`
}

// Chat streams a chat completion. onToken (optional) receives each content
// fragment as it arrives.
func (c *Client) Chat(ctx context.Context, req ChatRequest, onToken func(string)) (ChatResult, error) {
	req.Stream = true
	body, err := json.Marshal(req)
	if err != nil {
		return ChatResult{}, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return ChatResult{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(hreq)
	if err != nil {
		return ChatResult{}, wrapConnErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ChatResult{}, apiError(resp)
	}

	var res ChatResult
	var sb strings.Builder
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var ch chatChunk
		if err := json.Unmarshal(sc.Bytes(), &ch); err != nil {
			return res, fmt.Errorf("ollama: bad stream chunk: %w", err)
		}
		if ch.Error != "" {
			return res, errors.New("ollama: " + ch.Error)
		}
		if ch.Message.Content != "" {
			sb.WriteString(ch.Message.Content)
			if onToken != nil {
				onToken(ch.Message.Content)
			}
		}
		if ch.Done {
			res.PromptTokens = ch.PromptEvalCount
			res.ResponseTokens = ch.EvalCount
			res.TotalDuration = time.Duration(ch.TotalDuration)
			break
		}
	}
	res.Content = sb.String()
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, err
	}
	return res, nil
}

// Unload asks Ollama to free the model's memory immediately.
func (c *Client) Unload(ctx context.Context, model string) error {
	body, _ := json.Marshal(map[string]any{"model": model, "keep_alive": 0})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/api/generate", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return wrapConnErr(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

func (c *Client) getJSON(ctx context.Context, path string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return wrapConnErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apiError(resp)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// Why a model is unavailable.
const (
	RateLimited = "rate limited"      // try again shortly
	OutOfQuota  = "out of quota"      // waiting will not help soon
	Down        = "not responding"    // outage, overload or network
	BadKey      = "rejecting the key" // the key needs fixing
)

// UnavailableError means a model cannot be used right now, after the
// client's own retries. The agent can then wait, switch to another
// provider or fall back to a local model.
type UnavailableError struct {
	Provider   string        // e.g. "groq", "ollama"
	Reason     string        // one of RateLimited, OutOfQuota, Down, BadKey
	RetryAfter time.Duration // the server's hint, if any
	Err        error
}

func (e *UnavailableError) Error() string { return e.Err.Error() }
func (e *UnavailableError) Unwrap() error { return e.Err }

// Unavailable classifies an HTTP failure: rate limits, quota, overload,
// outages and rejected keys. Other statuses return nil.
func Unavailable(provider string, status int, msg string, retryAfter time.Duration, err error) *UnavailableError {
	m := strings.ToLower(msg)
	var reason string
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		reason = BadKey
	case status == http.StatusTooManyRequests && (strings.Contains(m, "quota") || strings.Contains(m, "billing") || strings.Contains(m, "credit") || strings.Contains(m, "exhausted")):
		reason = OutOfQuota
	case status == http.StatusTooManyRequests:
		reason = RateLimited
	case status >= 500 || status == 0:
		reason = Down
	default:
		return nil
	}
	return &UnavailableError{Provider: provider, Reason: reason, RetryAfter: retryAfter, Err: err}
}

// ErrNotRunning means the Ollama server could not be reached.
var ErrNotRunning = errors.New("cannot reach Ollama — is it installed and running? (try: ollama serve)")

func wrapConnErr(err error) error {
	var ctxErr = errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if ctxErr {
		return err
	}
	return &UnavailableError{Provider: "ollama", Reason: Down, Err: fmt.Errorf("%w: %v", ErrNotRunning, err)}
}

func apiError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return fmt.Errorf("ollama: %s", e.Error)
	}
	return fmt.Errorf("ollama: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
}
