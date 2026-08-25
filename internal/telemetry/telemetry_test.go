package telemetry

import (
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// intake collects the ndjson events an agent posts, so a test can assert on
// exactly what would reach Elasticsearch.
type intake struct {
	mu     sync.Mutex
	events []map[string]any
	srv    *httptest.Server
}

func newIntake(t *testing.T) *intake {
	t.Helper()
	in := &intake{}
	in.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/intake/v2/events") {
			w.WriteHeader(http.StatusOK)
			return
		}
		// The agent compresses the intake stream. Reading it raw would
		// silently find no events, which would make every "the secret is
		// absent" assertion below pass for entirely the wrong reason.
		var reader io.Reader = r.Body
		switch r.Header.Get("Content-Encoding") {
		case "deflate":
			zr, err := zlib.NewReader(r.Body)
			if err != nil {
				t.Errorf("cannot inflate intake body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer zr.Close()
			reader = zr
		case "gzip":
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("cannot gunzip intake body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer gz.Close()
			reader = gz
		}
		body, _ := io.ReadAll(reader)
		in.mu.Lock()
		for _, line := range strings.Split(string(body), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal([]byte(line), &event); err == nil {
				in.events = append(in.events, event)
			}
		}
		in.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(in.srv.Close)
	return in
}

func (in *intake) raw() string {
	in.mu.Lock()
	defer in.mu.Unlock()
	out, _ := json.Marshal(in.events)
	return string(out)
}

func (in *intake) kinds() map[string]int {
	in.mu.Lock()
	defer in.mu.Unlock()
	counts := map[string]int{}
	for _, event := range in.events {
		for key := range event {
			counts[key]++
		}
	}
	return counts
}

func newTestTracer(t *testing.T, in *intake, redact func(string) string) *Tracer {
	t.Helper()
	tracer, err := New(Config{
		Enabled: true, ServerURL: in.srv.URL, ServiceName: "test-service",
		Environment: "test", Version: "0.0.1", Redact: redact,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracer.Close)
	return tracer
}

// Instrumentation is written without guards, so every call has to be safe on a
// disabled tracer. If this breaks, turning APM off panics the bot.
func TestDisabledTracerIsAFullyUsableNoOp(t *testing.T) {
	tracer, err := New(Config{Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if tracer.Enabled() {
		t.Fatal("a disabled tracer reported as enabled")
	}

	tx, ctx := tracer.StartTransaction(context.Background(), "noop", "request")
	tx.Label("key", "value")
	tx.Name("renamed")
	span, ctx := tracer.StartSpan(ctx, "child", "app")
	span.Label("key", "value")
	span.End()
	span.EndWithOutcome(true)
	tracer.CaptureError(ctx, errors.New("boom"), map[string]string{"a": "b"})
	tracer.CaptureMessage(ctx, "boom", nil)
	tx.End(OutcomeSuccess)
	tracer.Flush(context.Background())
	tracer.Close()

	if tracer.APM() != nil {
		t.Fatal("a disabled tracer exposed an APM tracer to wrap handlers with")
	}
}

// A nil tracer must behave the same way, since that is what a caller holding a
// zero-value dependency will have.
func TestNilTracerIsSafe(t *testing.T) {
	var tracer *Tracer

	tx, ctx := tracer.StartTransaction(context.Background(), "noop", "request")
	tx.Label("k", "v")
	span, ctx := tracer.StartSpan(ctx, "child", "app")
	span.Label("k", "v")
	span.EndWithOutcome(false)
	tracer.CaptureError(ctx, errors.New("boom"), nil)
	tx.End(OutcomeFailure)
	tracer.Close()
}

func TestTransactionsAndSpansReachTheServer(t *testing.T) {
	in := newIntake(t)
	tracer := newTestTracer(t, in, nil)

	tx, ctx := tracer.StartTransaction(context.Background(), "conversation.turn", "request")
	tx.Label("agent_id", "agent_1")
	span, ctx := tracer.StartSpan(ctx, "tool.read_file", "app.tool")
	span.EndWithOutcome(true)
	tx.End(OutcomeSuccess)
	tracer.Flush(context.Background())

	kinds := in.kinds()
	if kinds["transaction"] == 0 {
		t.Errorf("no transaction was sent: %s", in.raw())
	}
	if kinds["span"] == 0 {
		t.Errorf("no span was sent: %s", in.raw())
	}
	if !strings.Contains(in.raw(), "conversation.turn") || !strings.Contains(in.raw(), "tool.read_file") {
		t.Errorf("names missing from payload: %s", in.raw())
	}
}

// The whole point of the redact hook: an error message carrying a credential
// must not be copied into Elasticsearch verbatim.
func TestErrorMessagesAreRedactedBeforeSending(t *testing.T) {
	in := newIntake(t)
	redact := func(s string) string { return strings.ReplaceAll(s, "ghp_supersecrettoken", "[REDACTED]") }
	tracer := newTestTracer(t, in, redact)

	tx, ctx := tracer.StartTransaction(context.Background(), "turn", "request")
	tracer.CaptureError(ctx,
		errors.New("command failed: git push --token=ghp_supersecrettoken"),
		map[string]string{"command": "git push --token=ghp_supersecrettoken"})
	tx.End(OutcomeFailure)
	tracer.Flush(context.Background())

	payload := in.raw()
	if strings.Contains(payload, "ghp_supersecrettoken") {
		t.Fatalf("the secret was sent to APM: %s", payload)
	}
	if !strings.Contains(payload, "[REDACTED]") {
		t.Fatalf("no redaction marker in payload: %s", payload)
	}
	if in.kinds()["error"] == 0 {
		t.Fatalf("no error event was sent: %s", payload)
	}
}

// Labels are as public as messages, so string values go through redaction too.
func TestLabelsAreRedacted(t *testing.T) {
	in := newIntake(t)
	redact := func(s string) string { return strings.ReplaceAll(s, "sekrit", "[REDACTED]") }
	tracer := newTestTracer(t, in, redact)

	tx, ctx := tracer.StartTransaction(context.Background(), "turn", "request")
	tx.Label("command", "deploy --password=sekrit")
	span, _ := tracer.StartSpan(ctx, "tool.run_command", "app.tool")
	span.Label("command", "deploy --password=sekrit")
	span.End()
	tx.End(OutcomeSuccess)
	tracer.Flush(context.Background())

	if strings.Contains(in.raw(), "sekrit") {
		t.Fatalf("a secret survived in labels: %s", in.raw())
	}
}

func TestNonStringLabelsSurvive(t *testing.T) {
	in := newIntake(t)
	tracer := newTestTracer(t, in, strings.ToUpper)

	tx, _ := tracer.StartTransaction(context.Background(), "turn", "request")
	tx.Label("iterations", 7)
	tx.Label("truncated", true)
	tx.End(OutcomeSuccess)
	tracer.Flush(context.Background())

	if !strings.Contains(in.raw(), "7") {
		t.Fatalf("numeric label was lost: %s", in.raw())
	}
}

func TestFailureOutcomeIsRecorded(t *testing.T) {
	in := newIntake(t)
	tracer := newTestTracer(t, in, nil)

	tx, _ := tracer.StartTransaction(context.Background(), "turn", "request")
	tx.End(OutcomeFailure)
	tracer.Flush(context.Background())

	if !strings.Contains(in.raw(), OutcomeFailure) {
		t.Fatalf("failure outcome missing: %s", in.raw())
	}
}

func TestEnabledWithoutServerURLIsAnError(t *testing.T) {
	if _, err := New(Config{Enabled: true}); err == nil {
		t.Fatal("APM was enabled with no server URL")
	}
	if _, err := New(Config{Enabled: true, ServerURL: "://nonsense"}); err == nil {
		t.Fatal("an invalid server URL was accepted")
	}
}

func TestSanitizeKeyStripsCharactersElasticRejects(t *testing.T) {
	if got := sanitizeKey(`a.b*c"d e`); strings.ContainsAny(got, `.*" `) {
		t.Fatalf("sanitizeKey left invalid characters: %q", got)
	}
}

// CaptureError is called from places that have no transaction in scope, such
// as a failed Telegram turn. The APM agent dereferences the transaction it is
// handed, so passing a nil one panics — which previously swallowed the very
// error message the user was waiting for.
func TestCaptureErrorWithoutATransaction(t *testing.T) {
	in := newIntake(t)
	tracer := newTestTracer(t, in, nil)

	// A bare context: no transaction, no span.
	tracer.CaptureError(context.Background(), errors.New("gateway returned 502"),
		map[string]string{"stage": "conversation_turn"})
	tracer.Flush(context.Background())

	payload := in.raw()
	if !strings.Contains(payload, "gateway returned 502") {
		t.Fatalf("the error was not reported: %s", payload)
	}
	if in.kinds()["error"] == 0 {
		t.Fatalf("no error event was sent: %s", payload)
	}
}

func TestCaptureErrorInsideASpanStillAttaches(t *testing.T) {
	in := newIntake(t)
	tracer := newTestTracer(t, in, nil)

	tx, ctx := tracer.StartTransaction(context.Background(), "turn", "request")
	span, spanCtx := tracer.StartSpan(ctx, "tool.run_command", "app.tool")
	tracer.CaptureError(spanCtx, errors.New("boom"), nil)
	span.End()
	tx.End(OutcomeFailure)
	tracer.Flush(context.Background())

	if in.kinds()["error"] == 0 {
		t.Fatalf("no error event was sent: %s", in.raw())
	}
}
