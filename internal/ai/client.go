// Package ai talks to the OpenAI-compatible AI Gateway and runs the tool
// calling loop. It knows nothing about how tools are executed and nothing about
// whether they are allowed: those are the Bot Backend's and the PC Agent's
// jobs.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"telegram-pc-ai/internal/telemetry"
)

// Roles in a conversation.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// Message is one entry in the conversation. Content is either a string or a
// slice of ContentPart for multimodal messages, which is what the gateway's
// OpenAI-compatible schema expects.
type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// Text returns the message content as plain text, flattening multimodal parts.
func (m Message) Text() string {
	switch v := m.Content.(type) {
	case string:
		return v
	case []ContentPart:
		var b strings.Builder
		for _, part := range v {
			if part.Type == "text" {
				b.WriteString(part.Text)
			}
		}
		return b.String()
	case []any:
		var b strings.Builder
		for _, raw := range v {
			if part, ok := raw.(map[string]any); ok {
				if text, ok := part["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

// ContentPart is one element of a multimodal message.
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ImageURL carries an inline image, typically as a data URI.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// ToolCall is the model's request to run one tool.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall holds the tool name and its JSON-encoded arguments.
type FunctionCall struct {
	Name string `json:"name"`
	// Arguments is a JSON string, per the OpenAI schema. It is model output and
	// is validated before use, never trusted.
	Arguments string `json:"arguments"`
}

// Tool is a function definition offered to the model.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction describes one callable tool.
type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`
	ToolChoice  string    `json:"tool_choice,omitempty"`
	Temperature float64   `json:"temperature,omitempty"`
	// Stream is always false and is always sent, never omitted. A gateway that
	// sees no "stream" field may default to streaming and answer with
	// text/event-stream, which this client does not consume.
	Stream bool `json:"stream"`
}

type chatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int     `json:"index"`
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

// Client is a minimal OpenAI-compatible chat client.
//
// It deliberately knows only a base URL, an API key and a model name: model
// routing and fallback are the gateway's responsibility, not the bot's.
type Client struct {
	baseURL string
	apiKey  string
	model   string
	temp    float64
	http    *http.Client
	log     *slog.Logger
	tracer  *telemetry.Tracer
}

// ClientOptions configures the AI client.
type ClientOptions struct {
	BaseURL     string
	APIKey      string
	Model       string
	Temperature float64
	Timeout     time.Duration
	Logger      *slog.Logger
	Tracer      *telemetry.Tracer
}

// NewClient creates an AI gateway client.
func NewClient(opts ClientOptions) *Client {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 120 * time.Second
	}
	return &Client{
		baseURL: strings.TrimRight(opts.BaseURL, "/"),
		apiKey:  opts.APIKey,
		model:   opts.Model,
		temp:    opts.Temperature,
		http:    &http.Client{Timeout: opts.Timeout},
		log:     opts.Logger,
		tracer:  opts.Tracer,
	}
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// GatewayError is a failure that came from the AI gateway rather than from
// anything on the user's PC.
//
// It is a typed error so the Telegram layer can explain it in plain language
// without matching on message text — and, importantly, can say that nothing
// ran on the machine.
type GatewayError struct {
	// StatusCode is the HTTP status, or 0 when the gateway was unreachable.
	StatusCode int
	// Attempts is how many times the request was tried before giving up.
	Attempts int
	// Model is the model name that was requested.
	Model string
	// Body is a trimmed excerpt of the gateway's response.
	Body string
	// Cause is the transport error, when there was no HTTP response at all.
	Cause error
}

func (e *GatewayError) Error() string {
	switch {
	case e.StatusCode == 0 && e.Cause != nil:
		return fmt.Sprintf("cannot reach the AI gateway: %v", e.Cause)
	case e.Body != "":
		return fmt.Sprintf("AI gateway returned HTTP %d: %s", e.StatusCode, e.Body)
	default:
		return fmt.Sprintf("AI gateway returned HTTP %d", e.StatusCode)
	}
}

func (e *GatewayError) Unwrap() error { return e.Cause }

// Unreachable reports whether the gateway could not be contacted at all.
func (e *GatewayError) Unreachable() bool { return e.StatusCode == 0 }

// Completion is one model turn.
type Completion struct {
	Message      Message
	FinishReason string
	TotalTokens  int
}

// maxAttempts bounds retries of a single request.
const maxAttempts = 3

// Complete sends one chat completion request, retrying transient failures.
func (c *Client) Complete(ctx context.Context, messages []Message, toolDefs []Tool) (*Completion, error) {
	payload := chatRequest{
		Model:       c.model,
		Messages:    messages,
		Tools:       toolDefs,
		Temperature: c.temp,
		Stream:      false,
	}
	if len(toolDefs) > 0 {
		payload.ToolChoice = "auto"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	var lastErr error
	attempted := 0
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attempted = attempt
		if attempt > 1 {
			delay := time.Duration(attempt-1) * 2 * time.Second
			c.log.Debug("retrying AI request", "attempt", attempt, "delay", delay)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		completion, retryable, err := c.attempt(ctx, body)
		if err == nil {
			return completion, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}
	// Preserve the typed error through the retry wrapper, so the caller can
	// still tell a 502 from a 403 after three attempts.
	var gwErr *GatewayError
	if errors.As(lastErr, &gwErr) {
		gwErr.Attempts = attempted
		return nil, gwErr
	}
	return nil, fmt.Errorf("the AI gateway did not respond successfully after %d attempts: %w", maxAttempts, lastErr)
}

func (c *Client) attempt(ctx context.Context, body []byte) (*Completion, bool, error) {
	span, ctx := c.tracer.StartSpan(ctx, "chat.completions", "external.http")
	span.Label("model", c.model)
	span.Label("request_bytes", len(body))
	ok := false
	defer func() { span.EndWithOutcome(ok) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		// Network-level failures are worth another try.
		return nil, true, &GatewayError{Model: c.model, Cause: err}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, true, fmt.Errorf("cannot read the AI gateway response: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, true, &GatewayError{
			StatusCode: resp.StatusCode, Model: c.model, Body: snippet(raw),
		}
	}
	if resp.StatusCode != http.StatusOK {
		// 4xx other than rate limiting means the request itself is wrong;
		// repeating it would only waste time.
		return nil, false, &GatewayError{
			StatusCode: resp.StatusCode, Model: c.model, Body: snippet(raw),
		}
	}

	parsed, err := decodeCompletion(raw)
	if err != nil {
		// A 200 response the client cannot read is a compatibility problem,
		// not a transient one: repeating it only delays the error.
		return nil, false, err
	}
	if parsed.Error != nil {
		return nil, false, fmt.Errorf("AI gateway error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return nil, true, fmt.Errorf("the AI gateway returned no choices")
	}
	choice := parsed.Choices[0]
	ok = true
	span.Label("total_tokens", parsed.Usage.TotalTokens)
	span.Label("finish_reason", choice.FinishReason)
	return &Completion{
		Message:      choice.Message,
		FinishReason: choice.FinishReason,
		TotalTokens:  parsed.Usage.TotalTokens,
	}, false, nil
}

// decodeCompletion parses a chat completion response body.
//
// Well-formed JSON is the normal case. Two other shapes are tolerated, because
// OpenAI-compatible gateways produce them in practice even when the request
// asks for a non-streaming reply:
//
//   - a complete JSON object with the SSE terminator glued to the end and no
//     separator, as in `{"choices":[...]}data: [DONE]`;
//   - genuine SSE framing where each event carries a whole completion object.
//
// Incremental deltas are the one shape that cannot be salvaged, and they get a
// message that says so rather than a JSON syntax error.
func decodeCompletion(raw []byte) (*chatResponse, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("the AI gateway returned an empty response body")
	}

	var parsed chatResponse
	if err := json.Unmarshal(trimmed, &parsed); err == nil {
		return &parsed, nil
	}

	// Decode just the first JSON value and ignore whatever follows it.
	if trimmed[0] == '{' {
		var first chatResponse
		if err := json.NewDecoder(bytes.NewReader(trimmed)).Decode(&first); err == nil {
			return &first, nil
		}
	}

	if events := sseEvents(trimmed); len(events) > 0 {
		var last *chatResponse
		for _, event := range events {
			var candidate chatResponse
			if err := json.Unmarshal(event, &candidate); err != nil {
				continue
			}
			if candidate.Error != nil {
				return &candidate, nil
			}
			if len(candidate.Choices) > 0 && !isEmptyMessage(candidate.Choices[0].Message) {
				complete := candidate
				last = &complete
			}
		}
		if last != nil {
			return last, nil
		}
		return nil, errors.New("the AI gateway is streaming incremental deltas, which this client cannot assemble; " +
			"the request already sets \"stream\": false, so the gateway is ignoring it")
	}

	return nil, fmt.Errorf("malformed AI gateway response: %s", snippet(raw))
}

// sseEvents extracts the payloads of "data:" lines, skipping the terminator.
func sseEvents(body []byte) [][]byte {
	var out [][]byte
	for _, line := range bytes.Split(body, []byte("\n")) {
		payload, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		payload = bytes.TrimSpace(payload)
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		out = append(out, payload)
	}
	return out
}

// isEmptyMessage reports whether a choice carried no assistant message, which
// is how a streamed delta appears once decoded into this shape.
func isEmptyMessage(m Message) bool {
	return m.Role == "" && m.Content == nil && len(m.ToolCalls) == 0
}

// snippet trims an error body so a gateway's HTML error page cannot flood the
// logs or a Telegram message.
func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}
