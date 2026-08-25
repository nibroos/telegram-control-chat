package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"telegram-pc-ai/internal/ai"
)

// Tool arguments are model output and are interpolated into HTML-formatted
// messages, so escaping is what keeps a crafted path from becoming markup.
func TestEscapeHTMLNeutralisesMarkup(t *testing.T) {
	got := escapeHTML(`<b>bold</b> & "quotes" <script>alert(1)</script>`)

	if strings.Contains(got, "<b>") || strings.Contains(got, "<script>") {
		t.Fatalf("markup survived escaping: %s", got)
	}
	if !strings.Contains(got, "&lt;b&gt;") || !strings.Contains(got, "&amp;") {
		t.Fatalf("unexpected escaping: %s", got)
	}
}

func TestCodeAndPreEscapeTheirContents(t *testing.T) {
	if got := code("rm -rf <dir>"); strings.Contains(got, "<dir>") {
		t.Fatalf("code() did not escape its contents: %s", got)
	}
	got := pre("if a < b && c > d")
	inner := strings.TrimSuffix(strings.TrimPrefix(got, "<pre>"), "</pre>")
	if strings.ContainsAny(inner, "<>") {
		t.Fatalf("pre() left unescaped angle brackets: %s", got)
	}
	if !strings.Contains(inner, "&lt;") || !strings.Contains(inner, "&amp;&amp;") {
		t.Fatalf("pre() did not escape its contents: %s", got)
	}
}

func TestChunkKeepsEveryPieceWithinTheLimit(t *testing.T) {
	text := strings.Repeat("a line of output\n", 500)

	chunks := Chunk(text, 500)
	if len(chunks) < 2 {
		t.Fatal("long text was not split")
	}
	for i, chunk := range chunks {
		if n := utf8.RuneCountInString(chunk); n > 500 {
			t.Fatalf("chunk %d is %d runes, over the limit", i, n)
		}
	}
	// Nothing may be silently dropped.
	joined := strings.Join(chunks, "\n")
	if !strings.Contains(joined, "a line of output") {
		t.Fatal("content was lost")
	}
	if got, want := strings.Count(joined, "a line of output"), 500; got != want {
		t.Fatalf("kept %d lines of %d", got, want)
	}
}

func TestChunkLeavesShortTextAlone(t *testing.T) {
	chunks := Chunk("short", 500)
	if len(chunks) != 1 || chunks[0] != "short" {
		t.Fatalf("chunks = %q", chunks)
	}
}

func TestChunkHandlesTextWithNoBreakPoints(t *testing.T) {
	text := strings.Repeat("x", 1200)

	chunks := Chunk(text, 400)
	if len(chunks) != 3 {
		t.Fatalf("produced %d chunks, want 3", len(chunks))
	}
	if total := len(strings.Join(chunks, "")); total != 1200 {
		t.Fatalf("kept %d characters of 1200", total)
	}
}

func TestTruncateRunesCutsOnRuneBoundaries(t *testing.T) {
	text := "héllo wörld ✅ ✅ ✅"

	got := truncateRunes(text, 7)
	if utf8.RuneCountInString(got) != 7 {
		t.Fatalf("kept %d runes", utf8.RuneCountInString(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncation produced invalid UTF-8: %q", got)
	}
	if truncateRunes("short", 100) != "short" {
		t.Fatal("a short string was modified")
	}
}

func TestTooLongForMessagePrefersAFileForHugeOutput(t *testing.T) {
	if TooLongForMessage(strings.Repeat("x", 1000), 3500) {
		t.Fatal("ordinary output was routed to a file")
	}
	if !TooLongForMessage(strings.Repeat("x", 20000), 3500) {
		t.Fatal("a wall of output was not routed to a file")
	}
}

func TestStripTagsProducesReadablePlainText(t *testing.T) {
	got := stripTags("<b>Approval required</b>\n<code>rm -rf build</code> &amp; more")

	if strings.Contains(got, "<") || strings.Contains(got, "&amp;") {
		t.Fatalf("markup survived: %q", got)
	}
	if !strings.Contains(got, "Approval required") || !strings.Contains(got, "rm -rf build") {
		t.Fatalf("content was lost: %q", got)
	}
}

func TestParseCallbackRequiresBothParts(t *testing.T) {
	action, id, ok := parseCallback("ap:approval_abc123")
	if !ok || action != callbackApprove || id != "approval_abc123" {
		t.Fatalf("parsed %q/%q/%v", action, id, ok)
	}
	for _, data := range []string{"", "ap", "ap:", ":abc", "nonsense"} {
		if _, _, ok := parseCallback(data); ok {
			t.Errorf("%q was parsed as valid callback data", data)
		}
	}
}

// Callback data must stay inside Telegram's 64-byte limit and must never carry
// the operation itself (specification section 49).
func TestApprovalKeyboardCarriesOnlyAnOpaqueID(t *testing.T) {
	markup := approvalKeyboard("approval_0123456789abcdef01234567")

	if len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 2 {
		t.Fatalf("unexpected layout %+v", markup.InlineKeyboard)
	}
	for _, button := range markup.InlineKeyboard[0] {
		if len(button.CallbackData) > 64 {
			t.Errorf("callback data is %d bytes, over Telegram's limit", len(button.CallbackData))
		}
		for _, forbidden := range []string{"rm", "/", "path", "command", " "} {
			if strings.Contains(button.CallbackData, forbidden) {
				t.Errorf("callback data contains %q: %s", forbidden, button.CallbackData)
			}
		}
	}
}

func TestHumanDurationReadsNaturally(t *testing.T) {
	cases := map[int]string{
		1:    "1 second",
		18:   "18 seconds",
		60:   "1 minute",
		90:   "1m 30s",
		3700: "1h 1m",
	}
	for seconds, want := range cases {
		if got := humanDuration(seconds); got != want {
			t.Errorf("humanDuration(%d) = %q, want %q", seconds, got, want)
		}
	}
}

// The progress message is the last thing a user looks at, so it must not
// report success for a turn that failed.
func TestTurnStatusTextReflectsTheOutcome(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"success", nil, "✅ Done"},
		{"cancelled", context.Canceled, "🚫 Stopped"},
		{"no agent", ai.ErrNoAgent, "🔴 No PC available"},
		{"gateway failure", errors.New("AI gateway returned HTTP 502"), "❌ Failed"},
		{"wrapped cancellation", fmt.Errorf("turn aborted: %w", context.Canceled), "🚫 Stopped"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := turnStatusText(tc.err); got != tc.want {
				t.Fatalf("turnStatusText(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}
