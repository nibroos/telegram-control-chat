// Package telemetry reports traces and errors to an Elastic APM Server.
//
// Every call is safe on a nil or disabled Tracer, so instrumentation can be
// written straight through the code paths without an `if enabled` around each
// one, and the bot runs identically when APM is switched off.
//
// Instrumentation here is manual rather than automatic HTTP middleware. That is
// deliberate: the agent gateway's requests carry X-Agent-Token headers, and not
// capturing them at all is a stronger guarantee than relying on a sanitiser to
// strip them afterwards.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"go.elastic.co/apm/v2"
	"go.elastic.co/apm/v2/transport"
)

// Outcomes reported for a transaction.
const (
	OutcomeSuccess = "success"
	OutcomeFailure = "failure"
)

// Config describes where to report and how.
type Config struct {
	Enabled     bool
	ServerURL   string
	SecretToken string
	ServiceName string
	Environment string
	Version     string
	SampleRate  float64
	// Redact is applied to every error message and label value before it
	// leaves the process. Without it, a command line or a file path carrying a
	// token would be copied verbatim into Elasticsearch.
	Redact func(string) string
	Logger *slog.Logger
}

// Tracer reports to APM. The zero value and nil are both usable no-ops.
type Tracer struct {
	tracer *apm.Tracer
	redact func(string) string
	log    *slog.Logger
}

// New builds a tracer. A disabled configuration returns a working no-op rather
// than nil, so callers never need to guard.
func New(cfg Config) (*Tracer, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	t := &Tracer{redact: cfg.Redact, log: cfg.Logger}
	if t.redact == nil {
		t.redact = func(s string) string { return s }
	}
	if !cfg.Enabled {
		return t, nil
	}
	if cfg.ServerURL == "" {
		return nil, errors.New("apm.server_url is required when APM is enabled")
	}
	serverURL, err := url.Parse(cfg.ServerURL)
	if err != nil {
		return nil, fmt.Errorf("apm.server_url is not a valid URL: %w", err)
	}

	httpTransport, err := transport.NewHTTPTransport(transport.HTTPTransportOptions{
		ServerURLs:  []*url.URL{serverURL},
		SecretToken: cfg.SecretToken,
	})
	if err != nil {
		return nil, fmt.Errorf("create APM transport: %w", err)
	}

	tracer, err := apm.NewTracerOptions(apm.TracerOptions{
		ServiceName:        cfg.ServiceName,
		ServiceVersion:     cfg.Version,
		ServiceEnvironment: cfg.Environment,
		Transport:          httpTransport,
	})
	if err != nil {
		return nil, fmt.Errorf("create APM tracer: %w", err)
	}
	if cfg.SampleRate > 0 && cfg.SampleRate < 1 {
		tracer.SetSampler(apm.NewRatioSampler(cfg.SampleRate))
	}
	t.tracer = tracer
	cfg.Logger.Info("APM reporting enabled",
		"server", cfg.ServerURL, "service", cfg.ServiceName, "environment", cfg.Environment)
	return t, nil
}

// Enabled reports whether events are actually being sent.
func (t *Tracer) Enabled() bool { return t != nil && t.tracer != nil }

// Close flushes buffered events and shuts the tracer down.
func (t *Tracer) Close() {
	if !t.Enabled() {
		return
	}
	t.tracer.Flush(nil)
	t.tracer.Close()
}

// Flush pushes buffered events, bounded by ctx.
func (t *Tracer) Flush(ctx context.Context) {
	if !t.Enabled() {
		return
	}
	t.tracer.Flush(ctx.Done())
}

// ---------------------------------------------------------------------------
// Transactions
// ---------------------------------------------------------------------------

// Transaction is one traced unit of work, such as a Telegram turn.
type Transaction struct {
	tx      *apm.Transaction
	tracer  *Tracer
	started time.Time
}

// StartTransaction begins a transaction and returns a context carrying it.
// Spans and errors created with that context attach to it automatically.
func (t *Tracer) StartTransaction(ctx context.Context, name, kind string) (*Transaction, context.Context) {
	if !t.Enabled() {
		return &Transaction{tracer: t, started: time.Now()}, ctx
	}
	tx := t.tracer.StartTransaction(name, kind)
	return &Transaction{tx: tx, tracer: t, started: time.Now()},
		apm.ContextWithTransaction(ctx, tx)
}

// Label attaches a searchable key/value to the transaction. String values are
// redacted; a label is as public as an error message.
func (tx *Transaction) Label(key string, value any) {
	if tx == nil || tx.tx == nil {
		return
	}
	tx.tx.Context.SetLabel(key, tx.tracer.redactValue(value))
}

// Name overrides the transaction name after the fact, once enough is known to
// describe it well.
func (tx *Transaction) Name(name string) {
	if tx == nil || tx.tx == nil {
		return
	}
	tx.tx.Name = name
}

// End closes the transaction with an outcome of success or failure.
func (tx *Transaction) End(outcome string) {
	if tx == nil || tx.tx == nil {
		return
	}
	tx.tx.Outcome = outcome
	if outcome == OutcomeFailure {
		tx.tx.Result = "error"
	} else {
		tx.tx.Result = "success"
	}
	tx.tx.End()
}

// ---------------------------------------------------------------------------
// Spans
// ---------------------------------------------------------------------------

// Span is a traced step inside a transaction.
type Span struct {
	span   *apm.Span
	tracer *Tracer
}

// StartSpan begins a span inside whatever transaction ctx carries.
func (t *Tracer) StartSpan(ctx context.Context, name, kind string) (*Span, context.Context) {
	if !t.Enabled() {
		return &Span{tracer: t}, ctx
	}
	span, spanCtx := apm.StartSpan(ctx, name, kind)
	return &Span{span: span, tracer: t}, spanCtx
}

// Label attaches a searchable key/value to the span.
func (s *Span) Label(key string, value any) {
	if s == nil || s.span == nil {
		return
	}
	s.span.Context.SetLabel(key, s.tracer.redactValue(value))
}

// End closes the span.
func (s *Span) End() {
	if s == nil || s.span == nil {
		return
	}
	s.span.End()
}

// EndWithOutcome closes the span, recording whether the step succeeded.
func (s *Span) EndWithOutcome(ok bool) {
	if s == nil || s.span == nil {
		return
	}
	if ok {
		s.span.Outcome = OutcomeSuccess
	} else {
		s.span.Outcome = OutcomeFailure
	}
	s.span.End()
}

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

// CaptureError reports an error, attached to the transaction and span carried
// by ctx so it appears in context in the APM UI.
//
// The message is redacted before it is sent. The original error's Go type is
// preserved as a label, since replacing the value loses it otherwise.
func (t *Tracer) CaptureError(ctx context.Context, err error, labels map[string]string) {
	if !t.Enabled() || err == nil {
		return
	}
	safe := errors.New(t.redact(err.Error()))
	e := t.tracer.NewError(safe)
	e.Handled = true
	// SetTransaction dereferences its argument immediately, so a context with
	// no transaction must not reach it. An error reported outside a traced
	// span is still worth recording; it just has nothing to attach to.
	if tx := apm.TransactionFromContext(ctx); tx != nil {
		e.SetTransaction(tx)
	}
	if span := apm.SpanFromContext(ctx); span != nil {
		e.SetSpan(span)
	}
	e.Context.SetLabel("error_type", fmt.Sprintf("%T", err))
	for key, value := range labels {
		if value == "" {
			continue
		}
		e.Context.SetLabel(sanitizeKey(key), t.redact(value))
	}
	e.Send()
}

// CaptureMessage reports a failure that has no Go error behind it, such as a
// structured tool error returned by the PC agent.
func (t *Tracer) CaptureMessage(ctx context.Context, message string, labels map[string]string) {
	if !t.Enabled() || message == "" {
		return
	}
	t.CaptureError(ctx, errors.New(message), labels)
}

// redactValue applies redaction to string values and passes others through.
func (t *Tracer) redactValue(value any) any {
	if s, ok := value.(string); ok {
		return t.redact(s)
	}
	return value
}

// sanitizeKey keeps label keys to the characters Elasticsearch is happy with.
func sanitizeKey(key string) string {
	return strings.NewReplacer(".", "_", "*", "_", `"`, "_", " ", "_").Replace(key)
}

// APM exposes the underlying tracer for the Elastic instrumentation modules,
// which take an *apm.Tracer directly. It returns nil when APM is disabled, so
// callers must check before wrapping anything with it.
func (t *Tracer) APM() *apm.Tracer {
	if !t.Enabled() {
		return nil
	}
	return t.tracer
}
