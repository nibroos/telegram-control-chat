package audit

import (
	"encoding/json"
	"strings"
	"testing"
)

// Specification section 34 lists what must never appear in a log. These are the
// shapes that would otherwise slip through because the key name looks harmless.
func TestRedactJSONRemovesSecretsByKey(t *testing.T) {
	raw := json.RawMessage(`{
		"path": "/home/u/projects/app/config.yaml",
		"password": "hunter2",
		"api_key": "abcdef123456",
		"AUTHORIZATION": "Bearer xyz",
		"session_token": "s3cr3t",
		"nested": {"db_password": "pw", "host": "localhost"}
	}`)

	got := RedactJSON(raw)
	for _, secret := range []string{"hunter2", "abcdef123456", "Bearer xyz", "s3cr3t", `"pw"`} {
		if strings.Contains(got, secret) {
			t.Errorf("the secret %q survived redaction: %s", secret, got)
		}
	}
	// Non-secret context must survive, or the audit trail is useless.
	for _, keep := range []string{"config.yaml", "localhost"} {
		if !strings.Contains(got, keep) {
			t.Errorf("the non-secret value %q was removed: %s", keep, got)
		}
	}
}

func TestRedactJSONOmitsFileContents(t *testing.T) {
	raw := json.RawMessage(`{"path":"/p/x","content":"line one\nline two\nline three"}`)

	got := RedactJSON(raw)
	if strings.Contains(got, "line one") {
		t.Fatalf("file contents were written to the audit log: %s", got)
	}
	if !strings.Contains(got, "bytes omitted") {
		t.Fatalf("no placeholder was recorded in place of the contents: %s", got)
	}
	if !strings.Contains(got, "/p/x") {
		t.Fatalf("the path was lost: %s", got)
	}
}

// A command line has no key names to go on, so the secret has to be recognised
// by its own shape.
func TestRedactTextCatchesSecretsInFreeText(t *testing.T) {
	cases := []struct {
		in     string
		secret string
	}{
		{"deploy --token=ghp_abcdefghijklmnopqrstuvwxyz01", "ghp_abcdefghijklmnopqrstuvwxyz01"},
		{"export OPENAI_KEY=sk-abcdefghijklmnopqrstuvwx", "sk-abcdefghijklmnopqrstuvwx"},
		{"aws configure AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
		{"password: correcthorsebatterystaple", "correcthorsebatterystaple"},
		{"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n-----END RSA PRIVATE KEY-----", "MIIEow"},
	}
	for _, tc := range cases {
		got := RedactText(tc.in)
		if strings.Contains(got, tc.secret) {
			t.Errorf("RedactText(%q) leaked %q: %s", tc.in, tc.secret, got)
		}
		if !strings.Contains(got, Redacted) {
			t.Errorf("RedactText(%q) produced no redaction marker: %s", tc.in, got)
		}
	}
}

func TestRedactJSONTruncatesHugeArguments(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"note": strings.Repeat("x", 50000)})
	if err != nil {
		t.Fatal(err)
	}
	got := RedactJSON(raw)
	if len(got) > maxArgumentChars+64 {
		t.Fatalf("argument was not truncated: %d characters", len(got))
	}
}

func TestRedactJSONHandlesMalformedInput(t *testing.T) {
	if got := RedactJSON(json.RawMessage(`{not json, token=ghp_abcdefghijklmnopqrst}`)); strings.Contains(got, "ghp_abcdefghijklmnopqrst") {
		t.Fatalf("a secret in malformed JSON was logged: %s", got)
	}
	if got := RedactJSON(nil); got != "" {
		t.Fatalf("empty input produced %q", got)
	}
}
