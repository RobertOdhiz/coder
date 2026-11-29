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
	"net/http"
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

// ErrNotRunning means the Ollama server could not be reached.
var ErrNotRunning = errors.New("cannot reach Ollama — is it installed and running? (try: ollama serve)")

func wrapConnErr(err error) error {
	var ctxErr = errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if ctxErr {
		return err
	}
	return fmt.Errorf("%w: %v", ErrNotRunning, err)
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
