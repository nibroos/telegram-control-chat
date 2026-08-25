// Package audit records every operation the system performs, with secrets
// stripped before anything is written (specification section 34).
package audit

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"telegram-pc-ai/internal/storage"
)

// Redacted replaces any value that must never reach a log.
const Redacted = "[REDACTED]"

// sensitiveKeys matches argument and header names whose values are secrets.
var sensitiveKeys = regexp.MustCompile(`(?i)(pass(word|wd)?|secret|token|api[_-]?key|apikey|authorization|auth|cookie|session|credential|private[_-]?key|passphrase|bearer)`)

// sensitivePatterns catch secrets that appear inside free-form strings such as
// a command line, where the key name gives no warning.
var sensitivePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(-----BEGIN [A-Z ]*PRIVATE KEY-----)[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----)`),
	regexp.MustCompile(`(?i)\b(gh[pousr]_[A-Za-z0-9]{16,})`),
	regexp.MustCompile(`(?i)\b(sk-[A-Za-z0-9_\-]{16,})`),
	regexp.MustCompile(`(?i)\b(AKIA[0-9A-Z]{16})\b`),
	regexp.MustCompile(`(?i)((?:password|token|secret|api[_-]?key)\s*[=:]\s*)(\S+)`),
}

// maxArgumentChars bounds how much of a tool's arguments is retained. A
// write_file body can be megabytes; the audit trail records that a write
// happened and to which path, not the payload.
const maxArgumentChars = 2000

// Logger writes audit records to the structured log, optionally to a dedicated
// file, and to the database.
type Logger struct {
	log   *slog.Logger
	store *storage.Store

	mu   sync.Mutex
	file *os.File
	enc  *json.Encoder
}

// New creates an audit logger. filePath may be empty.
func New(log *slog.Logger, store *storage.Store, filePath string) (*Logger, error) {
	l := &Logger{log: log, store: store}
	if filePath != "" {
		if dir := filepath.Dir(filePath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, err
			}
		}
		f, err := os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		l.file = f
		l.enc = json.NewEncoder(f)
	}
	return l, nil
}

// Close flushes the audit file.
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		return l.file.Close()
	}
	return nil
}

// Event is one auditable action.
type Event struct {
	UserID           int64
	AgentID          string
	ConversationID   string
	RequestID        string
	Event            string
	Tool             string
	Arguments        json.RawMessage
	ApprovalRequired bool
	ApprovalID       string
	Status           string
	ErrorCode        string
	Duration         time.Duration
}

// Record writes one event everywhere it belongs. Failures to persist are
// logged but never block the operation being audited.
func (l *Logger) Record(ctx context.Context, e Event) {
	args := RedactJSON(e.Arguments)

	attrs := []any{
		"event", e.Event,
		"user_id", e.UserID,
		"agent_id", e.AgentID,
		"conversation_id", e.ConversationID,
		"request_id", e.RequestID,
		"approval_required", e.ApprovalRequired,
		"status", e.Status,
	}
	if e.Tool != "" {
		attrs = append(attrs, "tool", e.Tool, "arguments", args)
	}
	if e.ErrorCode != "" {
		attrs = append(attrs, "error_code", e.ErrorCode)
	}
	if e.Duration > 0 {
		attrs = append(attrs, "duration_ms", e.Duration.Milliseconds())
	}
	l.log.LogAttrs(ctx, slog.LevelInfo, "audit", slog.Group("audit", attrs...))

	record := &storage.AuditRecord{
		Timestamp:        time.Now(),
		TelegramUserID:   e.UserID,
		AgentID:          e.AgentID,
		ConversationID:   e.ConversationID,
		RequestID:        e.RequestID,
		Event:            e.Event,
		Tool:             e.Tool,
		Arguments:        args,
		ApprovalRequired: e.ApprovalRequired,
		ApprovalID:       e.ApprovalID,
		Status:           e.Status,
		ErrorCode:        e.ErrorCode,
		DurationMS:       e.Duration.Milliseconds(),
	}
	if l.store != nil {
		if err := l.store.WriteAudit(ctx, record); err != nil {
			l.log.Warn("audit persistence failed", "error", err)
		}
	}
	if l.enc != nil {
		l.mu.Lock()
		_ = l.enc.Encode(map[string]any{
			"timestamp":         record.Timestamp.Format(time.RFC3339),
			"user_id":           record.TelegramUserID,
			"agent_id":          record.AgentID,
			"conversation_id":   record.ConversationID,
			"request_id":        record.RequestID,
			"event":             record.Event,
			"tool":              record.Tool,
			"arguments":         record.Arguments,
			"approval_required": record.ApprovalRequired,
			"approval_id":       record.ApprovalID,
			"status":            record.Status,
			"error_code":        record.ErrorCode,
			"duration_ms":       record.DurationMS,
		})
		l.mu.Unlock()
	}
}

// RedactJSON removes secret values from a JSON argument object and truncates
// the result. Input that is not valid JSON is redacted as free text.
func RedactJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return truncate(RedactText(string(raw)), maxArgumentChars)
	}
	cleaned := redactValue(v, false)
	out, err := json.Marshal(cleaned)
	if err != nil {
		return truncate(RedactText(string(raw)), maxArgumentChars)
	}
	return truncate(string(out), maxArgumentChars)
}

func redactValue(v any, parentSensitive bool) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for key, val := range t {
			if sensitiveKeys.MatchString(key) {
				out[key] = Redacted
				continue
			}
			// A file's contents are not a secret by name, but logging them
			// would copy whatever the file holds into the audit trail.
			if key == "content" {
				if s, ok := val.(string); ok {
					out[key] = summarise(s)
					continue
				}
			}
			out[key] = redactValue(val, parentSensitive)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactValue(val, parentSensitive)
		}
		return out
	case string:
		return RedactText(t)
	default:
		return v
	}
}

// RedactText masks well-known secret shapes inside a free-form string.
func RedactText(s string) string {
	out := s
	for _, re := range sensitivePatterns {
		out = re.ReplaceAllStringFunc(out, func(match string) string {
			groups := re.FindStringSubmatch(match)
			if len(groups) >= 3 && groups[1] != "" && strings.Contains(groups[1], "=") {
				return groups[1] + Redacted
			}
			if len(groups) >= 3 && strings.Contains(strings.ToUpper(groups[1]), "BEGIN") {
				return groups[1] + Redacted + groups[2]
			}
			if len(groups) >= 3 {
				return groups[1] + Redacted
			}
			return Redacted
		})
	}
	return out
}

func summarise(s string) string {
	return "[" + itoa(len(s)) + " bytes omitted]"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…[truncated]"
}
