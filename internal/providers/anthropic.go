package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

// Anthropic talks to Claude through the official SDK.
type Anthropic struct {
	client anthropic.Client

	mu       sync.Mutex
	noSchema map[string]bool // models that rejected coder's output schema
}

// NewAnthropic returns a Claude client. With an empty key the SDK finds
// credentials itself (ANTHROPIC_API_KEY, or a profile from "ant auth login").
func NewAnthropic(key string, extra ...option.RequestOption) *Anthropic {
	opts := []option.RequestOption{option.WithMaxRetries(3)}
	if key != "" {
		opts = append(opts, option.WithAPIKey(key))
	}
	return &Anthropic{client: anthropic.NewClient(append(opts, extra...)...), noSchema: map[string]bool{}}
}

// anthropicMaxTokens leaves room for adaptive thinking, which counts
// toward max_tokens, before the reply.
const anthropicMaxTokens = 16000

// fallbackModels accept the server-side refusal fallback ("default"
// routing): a declined request is re-served by a fallback model inside
// the same call instead of failing the step.
var fallbackModels = map[string]bool{
	"claude-fable-5-2": true, "claude-fable-5-1": true, "claude-opus-5-5": true, "claude-opus-5": true, "claude-sonnet-5-5": true,
}

func (c *Anthropic) Chat(ctx context.Context, req ollama.ChatRequest, onToken func(string)) (ollama.ChatResult, error) {
	start := time.Now()
	c.mu.Lock()
	noSchema := c.noSchema[req.Model]
	c.mu.Unlock()
	res, err := c.chat(ctx, req, noSchema, onToken)
	if err != nil && len(req.Format) > 0 && !noSchema && schemaRejected(err) {
		// Fall back to stating the shape in the prompt for this model.
		c.mu.Lock()
		c.noSchema[req.Model] = true
		c.mu.Unlock()
		res, err = c.chat(ctx, req, true, onToken)
	}
	res.TotalDuration = time.Since(start)
	if err != nil && ctx.Err() == nil {
		wrapped := fmt.Errorf("claude: %s", describeAnthropicErr(err))
		status, msg := 0, err.Error()
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			status, msg = apiErr.StatusCode, apiErrMessage(apiErr)
			if status == 529 { // overloaded
				status = 503
			}
		} else if strings.Contains(msg, "declined") {
			return res, wrapped // a refusal is not an outage
		}
		var after time.Duration
		if apiErr != nil && apiErr.Response != nil {
			after = retryAfter(apiErr.Response)
		}
		err = unavailable("anthropic", status, msg, after, wrapped)
	}
	return res, err
}

func (c *Anthropic) chat(ctx context.Context, req ollama.ChatRequest, noSchema bool, onToken func(string)) (ollama.ChatResult, error) {
	msgs := req.Messages
	if len(req.Format) > 0 && noSchema {
		msgs = withSchemaInstruction(msgs, req.Format)
	}
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(req.Model),
		MaxTokens: anthropicMaxTokens,
	}
	var system []string
	for _, m := range msgs {
		switch m.Role {
		case "system":
			system = append(system, m.Content)
		case "assistant":
			params.Messages = append(params.Messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{
				Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(m.Content)},
			}})
		default:
			params.Messages = append(params.Messages, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(m.Content)))
		}
	}
	if s := strings.Join(system, "\n\n"); s != "" {
		params.System = []anthropic.BetaTextBlockParam{{Text: s}}
	}
	if len(req.Format) > 0 && !noSchema {
		params.OutputConfig = anthropic.BetaOutputConfigParam{
			Format: anthropic.BetaJSONOutputFormatParam{Schema: json.RawMessage(strictSchema(req.Format))},
		}
	}
	if fallbackModels[req.Model] {
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}

	stream := c.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	var msg anthropic.BetaMessage
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return ollama.ChatResult{}, err
		}
		if d, ok := ev.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if t, ok := d.Delta.AsAny().(anthropic.BetaTextDelta); ok && t.Text != "" && onToken != nil {
				onToken(t.Text)
			}
		}
	}
	var res ollama.ChatResult
	for _, b := range msg.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			res.Content += t.Text
		}
	}
	res.PromptTokens = int(msg.Usage.InputTokens + msg.Usage.CacheReadInputTokens + msg.Usage.CacheCreationInputTokens)
	res.ResponseTokens = int(msg.Usage.OutputTokens)
	if err := stream.Err(); err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, err // kept unwrapped so Chat can inspect it
	}
	if string(msg.StopReason) == "refusal" {
		return res, errors.New("declined this request; try rephrasing it")
	}
	return res, nil
}

func describeAnthropicErr(err error) string {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		return describeStatus(apiErr.StatusCode, apiErrMessage(apiErr))
	}
	return err.Error()
}

func apiErrMessage(e *anthropic.Error) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(e.RawJSON()), &body) == nil && body.Error.Message != "" {
		return body.Error.Message
	}
	return e.Error()
}

// schemaRejected reports a 400 about the output schema.
func schemaRejected(err error) bool {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		return false
	}
	m := strings.ToLower(apiErrMessage(apiErr))
	return strings.Contains(m, "schema") || strings.Contains(m, "output_config") || strings.Contains(m, "format")
}

// strictSchema adds "additionalProperties": false to every object, which
// structured outputs require.
func strictSchema(schema json.RawMessage) json.RawMessage {
	var v any
	if json.Unmarshal(schema, &v) != nil {
		return schema
	}
	var walk func(any)
	walk = func(n any) {
		switch t := n.(type) {
		case map[string]any:
			if t["type"] == "object" {
				if _, ok := t["additionalProperties"]; !ok {
					t["additionalProperties"] = false
				}
			}
			for _, c := range t {
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(v)
	b, err := json.Marshal(v)
	if err != nil {
		return schema
	}
	return b
}

// Models lists the Claude models the key can use.
func (c *Anthropic) Models(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var ids []string
	pager := c.client.Models.ListAutoPaging(ctx, anthropic.ModelListParams{})
	for pager.Next() {
		ids = append(ids, pager.Current().ID)
	}
	if err := pager.Err(); err != nil {
		return nil, fmt.Errorf("anthropic: %s", describeAnthropicErr(err))
	}
	return ids, nil
}
