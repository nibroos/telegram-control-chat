package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"telegram-pc-ai/internal/agent"
	"telegram-pc-ai/internal/ai"
)

// A failure message has one job: tell the user what happened, whether anything
// changed on their PC, and what to do next. A raw HTTP status does none of that.
type failureExplanation struct {
	// Headline says what went wrong, in the user's terms.
	Headline string
	// Detail says what it means and what to do about it.
	Detail string
	// Reassurance states whether the PC was touched. This is the part people
	// actually want to know when something fails mid-request.
	Reassurance string
	// Technical is the underlying error, kept for when it matters.
	Technical string
}

// render builds the Telegram message.
func (f failureExplanation) render() string {
	lines := []string{"❌ " + bold(f.Headline)}
	if f.Detail != "" {
		lines = append(lines, "", escapeHTML(f.Detail))
	}
	if f.Reassurance != "" {
		lines = append(lines, "", escapeHTML(f.Reassurance))
	}
	if f.Technical != "" {
		lines = append(lines, "", pre(truncateRunes(f.Technical, 500)))
	}
	return strings.Join(lines, "\n")
}

// explainTurnFailure turns an error into something worth reading.
func explainTurnFailure(err error) failureExplanation {
	var gwErr *ai.GatewayError
	if errors.As(err, &gwErr) {
		return explainGatewayFailure(gwErr)
	}
	if errors.Is(err, agent.ErrAgentOffline) {
		return failureExplanation{
			Headline:    "Your PC went offline",
			Detail:      "The agent disconnected part-way through this request.",
			Reassurance: "Anything already running on the PC may have continued; nothing new was started.",
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return failureExplanation{
			Headline:    "This took too long",
			Detail:      "The request passed its deadline and was abandoned.",
			Reassurance: "Nothing further was run on your PC.",
			Technical:   err.Error(),
		}
	}
	return failureExplanation{
		Headline:    "I could not complete that",
		Reassurance: "Nothing was run on your PC.",
		Technical:   err.Error(),
	}
}

// explainGatewayFailure translates the gateway's own status codes.
//
// These are the failures a user cannot act on from the error text alone: a bare
// "502" says nothing about whose fault it is or whether their machine was
// touched, and both of those are answerable.
func explainGatewayFailure(err *ai.GatewayError) failureExplanation {
	base := failureExplanation{
		// The gateway sits between the bot and the model, so a failure there
		// means the request never reached the point of doing anything.
		Reassurance: "Nothing was run on your PC — this failed before I could act.",
		Technical:   err.Error(),
	}
	attempts := ""
	if err.Attempts > 1 {
		attempts = fmt.Sprintf(" I tried %d times.", err.Attempts)
	}

	switch {
	case err.Unreachable():
		base.Headline = "I can't reach the AI gateway"
		base.Detail = "The connection failed outright — the gateway may be down, or this machine may have lost network access." + attempts
	case err.StatusCode == http.StatusUnauthorized:
		base.Headline = "The AI gateway rejected my credentials"
		base.Detail = "AI_API_KEY is missing, wrong or expired. This needs fixing in .env; retrying will not help."
	case err.StatusCode == http.StatusForbidden:
		base.Headline = "The AI gateway refused this model"
		base.Detail = fmt.Sprintf(
			"It declined the request for %q. The usual cause is that the model is disabled or "+
				"out of quota on the gateway — check it there. Retrying will not help until it is enabled.",
			err.Model)
	case err.StatusCode == http.StatusNotFound:
		base.Headline = "The AI gateway does not know that model"
		base.Detail = fmt.Sprintf("It has no model called %q. Check AI_MODEL in .env.", err.Model)
	case err.StatusCode == http.StatusTooManyRequests:
		base.Headline = "The AI gateway is rate limiting me"
		base.Detail = "Too many requests too quickly." + attempts + " Waiting a minute usually clears it."
	case err.StatusCode >= 500:
		base.Headline = "The AI gateway is having trouble"
		base.Detail = fmt.Sprintf(
			"It returned HTTP %d, which is a fault on its side rather than in your request.%s "+
				"Sending the same message again often works once it recovers.",
			err.StatusCode, attempts)
	default:
		base.Headline = "The AI gateway rejected the request"
		base.Detail = fmt.Sprintf("It returned HTTP %d.", err.StatusCode)
	}
	return base
}

// RenderTurnFailure exposes the rendered explanation for diagnostics and
// documentation. The bot uses explainTurnFailure directly.
func RenderTurnFailure(err error) string { return explainTurnFailure(err).render() }
