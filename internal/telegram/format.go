package telegram

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Telegram's own limits. A message is rejected outright above 4096 characters,
// so long output is chunked or sent as a file instead (specification 37).
const (
	MaxMessageRunes = 4096
	MaxCaptionRunes = 1024
)

// escapeHTML escapes the three characters Telegram's HTML parse mode treats as
// markup. It is applied to every value the bot interpolates into a formatted
// message, including tool arguments, which are model output.
func escapeHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// code renders text as an inline code span.
func code(s string) string { return "<code>" + escapeHTML(s) + "</code>" }

// pre renders a preformatted block.
func pre(s string) string { return "<pre>" + escapeHTML(s) + "</pre>" }

// bold renders bold text.
func bold(s string) string { return "<b>" + escapeHTML(s) + "</b>" }

// truncateRunes shortens a string to at most n runes, cutting on a rune
// boundary so the result is always valid UTF-8.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// Chunk splits text into pieces that each fit inside limit runes, preferring to
// break at a blank line, then a newline, then a space.
func Chunk(text string, limit int) []string {
	if limit <= 0 || limit > MaxMessageRunes {
		limit = MaxMessageRunes
	}
	if utf8.RuneCountInString(text) <= limit {
		return []string{text}
	}

	var out []string
	remaining := text
	for utf8.RuneCountInString(remaining) > limit {
		window := runeSlice(remaining, 0, limit)
		cut := -1
		for _, sep := range []string{"\n\n", "\n", " "} {
			// Only accept a break in the last third of the window, so a single
			// long line is not split into a tiny fragment.
			if idx := strings.LastIndex(window, sep); idx > limit/3 {
				cut = idx + len(sep)
				break
			}
		}
		if cut <= 0 {
			cut = len(window)
		}
		out = append(out, strings.TrimRight(remaining[:cut], "\n"))
		remaining = strings.TrimLeft(remaining[cut:], "\n")
	}
	if strings.TrimSpace(remaining) != "" {
		out = append(out, remaining)
	}
	return out
}

func runeSlice(s string, start, end int) string {
	runes := []rune(s)
	if end > len(runes) {
		end = len(runes)
	}
	return string(runes[start:end])
}

// TooLongForMessage reports whether text should be sent as a file rather than
// as a series of messages.
func TooLongForMessage(text string, maxChars int) bool {
	if maxChars <= 0 {
		maxChars = MaxMessageRunes
	}
	// Three chunks is the point at which a wall of messages is worse for the
	// reader than a single downloadable file.
	return utf8.RuneCountInString(text) > maxChars*3
}

// humanDuration renders an elapsed time for the progress message.
func humanDuration(seconds int) string {
	switch {
	case seconds < 60:
		return fmt.Sprintf("%d second%s", seconds, plural(seconds))
	case seconds < 3600:
		m := seconds / 60
		s := seconds % 60
		if s == 0 {
			return fmt.Sprintf("%d minute%s", m, plural(m))
		}
		return fmt.Sprintf("%dm %ds", m, s)
	default:
		return fmt.Sprintf("%dh %dm", seconds/3600, (seconds%3600)/60)
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
