package ai

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The exact body the ai.nibros.space gateway returns when "stream" is absent:
// a complete completion object with the SSE terminator appended and no
// separator between them. encoding/json reports this as
// `invalid character 'd' after top-level value`.
const trailingTerminatorBody = `{"choices":[{"finish_reason":"stop","index":0,` +
	`"message":{"content":"Hi there!","role":"assistant"}}],` +
	`"model":"kimi-k3","object":"chat.completion",` +
	`"usage":{"total_tokens":134}}data: [DONE]`

func TestDecodeCompletionAcceptsWellFormedJSON(t *testing.T) {
	got, err := decodeCompletion([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"total_tokens":7}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Choices[0].Message.Text() != "hello" {
		t.Fatalf("content = %q", got.Choices[0].Message.Text())
	}
	if got.Usage.TotalTokens != 7 {
		t.Fatalf("total_tokens = %d", got.Usage.TotalTokens)
	}
}

func TestDecodeCompletionAcceptsTrailingSSETerminator(t *testing.T) {
	got, err := decodeCompletion([]byte(trailingTerminatorBody))
	if err != nil {
		t.Fatalf("the gateway's own response shape was rejected: %v", err)
	}
	if len(got.Choices) != 1 {
		t.Fatalf("choices = %d", len(got.Choices))
	}
	if got.Choices[0].Message.Text() != "Hi there!" {
		t.Fatalf("content = %q", got.Choices[0].Message.Text())
	}
	if got.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason = %q", got.Choices[0].FinishReason)
	}
}

// Tool calls must survive the same path, since that is most of what this bot
// does with the model.
func TestDecodeCompletionKeepsToolCallsThroughTrailingTerminator(t *testing.T) {
	body := `{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"role":"assistant",` +
		`"tool_calls":[{"id":"get_system_info_0","index":0,"type":"function",` +
		`"function":{"name":"get_system_info","arguments":"{}"}}]}}]}data: [DONE]`

	got, err := decodeCompletion([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	calls := got.Choices[0].Message.ToolCalls
	if len(calls) != 1 {
		t.Fatalf("tool_calls = %d", len(calls))
	}
	if calls[0].Function.Name != "get_system_info" || calls[0].ID != "get_system_info_0" {
		t.Fatalf("tool call = %+v", calls[0])
	}
	if args, err := ParseArguments(calls[0].Function.Arguments); err != nil || string(args) != "{}" {
		t.Fatalf("arguments = %q, err = %v", args, err)
	}
}

func TestDecodeCompletionAcceptsSSEFramedObjects(t *testing.T) {
	body := "data: {\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"framed\"}}]}\n\ndata: [DONE]\n"

	got, err := decodeCompletion([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if got.Choices[0].Message.Text() != "framed" {
		t.Fatalf("content = %q", got.Choices[0].Message.Text())
	}
}

// Incremental deltas cannot be salvaged, so the error must name the real cause
// instead of surfacing a JSON syntax error the operator cannot act on.
func TestDecodeCompletionExplainsStreamingDeltas(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\ndata: [DONE]\n"

	_, err := decodeCompletion([]byte(body))
	if err == nil {
		t.Fatal("a delta stream was accepted")
	}
	if !strings.Contains(err.Error(), "stream") {
		t.Fatalf("error does not mention streaming: %v", err)
	}
}

func TestDecodeCompletionSurfacesGatewayErrors(t *testing.T) {
	got, err := decodeCompletion([]byte(`{"error":{"message":"no credit","type":"billing"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Error == nil || got.Error.Message != "no credit" {
		t.Fatalf("error = %+v", got.Error)
	}
}

func TestDecodeCompletionRejectsUnusableBodies(t *testing.T) {
	for name, body := range map[string]string{
		"empty":      "",
		"whitespace": "   \n\n ",
		"html":       "<html><body>502 Bad Gateway</body></html>",
		"truncated":  `{"choices":[{"message":{"role":"assi`,
	} {
		if _, err := decodeCompletion([]byte(body)); err == nil {
			t.Errorf("%s body was accepted", name)
		}
	}
}

// The field must be present and false, not omitted: its absence is what made
// the gateway stream in the first place.
func TestCompleteAlwaysSendsStreamFalse(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(trailingTerminatorBody))
	}))
	defer srv.Close()

	client := NewClient(ClientOptions{
		BaseURL: srv.URL, APIKey: "k", Model: "ai/kimi-k3",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	completion, err := client.Complete(context.Background(),
		[]Message{{Role: RoleUser, Content: "what model are you"}}, nil)
	if err != nil {
		t.Fatalf("a text/event-stream reply still failed: %v", err)
	}
	if completion.Message.Text() != "Hi there!" {
		t.Fatalf("content = %q", completion.Message.Text())
	}

	stream, present := body["stream"]
	if !present {
		t.Fatal("the request omitted the stream field")
	}
	if stream != false {
		t.Fatalf("stream = %v, want false", stream)
	}
}

// A body the client cannot read is a compatibility problem, so it should fail
// once and say so rather than retrying three times first.
func TestCompleteDoesNotRetryUnreadableBodies(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		_, _ = w.Write([]byte("<html>not json</html>"))
	}))
	defer srv.Close()

	client := NewClient(ClientOptions{
		BaseURL: srv.URL, APIKey: "k", Model: "m",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if _, err := client.Complete(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, nil); err == nil {
		t.Fatal("an unreadable body was accepted")
	}
	if attempts != 1 {
		t.Fatalf("the request was sent %d times, want 1", attempts)
	}
}
