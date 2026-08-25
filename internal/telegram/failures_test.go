package telegram

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"telegram-pc-ai/internal/agent"
	"telegram-pc-ai/internal/ai"
)

// The question a user actually has when something fails is "did it touch my
// machine?". Every explanation must answer it.
func TestEveryFailureSaysWhetherThePCWasTouched(t *testing.T) {
	cases := []error{
		&ai.GatewayError{StatusCode: 502, Model: "bbai", Attempts: 3},
		&ai.GatewayError{StatusCode: 403, Model: "bbai"},
		&ai.GatewayError{StatusCode: 401},
		&ai.GatewayError{StatusCode: 429, Attempts: 3},
		&ai.GatewayError{Cause: errors.New("dial tcp: connection refused")},
		context.DeadlineExceeded,
		errors.New("something unexpected"),
	}
	for _, err := range cases {
		got := explainTurnFailure(err)
		if got.Headline == "" {
			t.Errorf("%v: no headline", err)
		}
		if got.Reassurance == "" {
			t.Errorf("%v: does not say whether the PC was affected", err)
		}
		rendered := got.render()
		if !strings.Contains(rendered, "❌") {
			t.Errorf("%v: rendered without a failure marker", err)
		}
	}
}

// A 502 is the gateway's fault and worth retrying; a 403 is not. The message
// has to distinguish them, because the user's next action differs.
func TestGatewayFailuresAdviseTheRightNextStep(t *testing.T) {
	transient := explainTurnFailure(&ai.GatewayError{StatusCode: http.StatusBadGateway, Attempts: 3})
	if !strings.Contains(transient.Detail, "again") {
		t.Errorf("a 502 does not suggest retrying: %q", transient.Detail)
	}
	if !strings.Contains(transient.Detail, "3 times") {
		t.Errorf("a 502 does not mention the attempts made: %q", transient.Detail)
	}

	permanent := explainTurnFailure(&ai.GatewayError{StatusCode: http.StatusForbidden, Model: "bbai"})
	if !strings.Contains(permanent.Detail, "not help") {
		t.Errorf("a 403 does not say retrying is pointless: %q", permanent.Detail)
	}
	if !strings.Contains(permanent.Detail, "bbai") {
		t.Errorf("a 403 does not name the model that was refused: %q", permanent.Detail)
	}

	badKey := explainTurnFailure(&ai.GatewayError{StatusCode: http.StatusUnauthorized})
	if !strings.Contains(badKey.Detail, "AI_API_KEY") {
		t.Errorf("a 401 does not name the setting to fix: %q", badKey.Detail)
	}
}

func TestUnreachableGatewayIsDistinguishedFromAnErrorResponse(t *testing.T) {
	got := explainTurnFailure(&ai.GatewayError{Cause: errors.New("dial tcp: connection refused")})

	if !strings.Contains(got.Headline, "can't reach") {
		t.Fatalf("headline = %q", got.Headline)
	}
	if strings.Contains(got.Detail, "HTTP") {
		t.Fatalf("an unreachable gateway was described with an HTTP status: %q", got.Detail)
	}
}

func TestOfflineAgentExplanation(t *testing.T) {
	got := explainTurnFailure(agent.ErrAgentOffline)

	if !strings.Contains(strings.ToLower(got.Headline), "offline") {
		t.Fatalf("headline = %q", got.Headline)
	}
}

// The technical detail must survive, escaped, for when it is actually needed.
func TestRenderKeepsTheTechnicalDetailEscaped(t *testing.T) {
	got := failureExplanation{
		Headline:  "Something broke",
		Technical: `error: <script>alert(1)</script> & more`,
	}.render()

	if strings.Contains(got, "<script>") {
		t.Fatalf("technical detail was not escaped: %s", got)
	}
	if !strings.Contains(got, "alert(1)") {
		t.Fatalf("technical detail was dropped: %s", got)
	}
}

// A gateway error must keep its type through the retry wrapper, or the layer
// above can only match on message text.
func TestGatewayErrorSurvivesWrapping(t *testing.T) {
	var target *ai.GatewayError
	wrapped := errors.Join(errors.New("context"), &ai.GatewayError{StatusCode: 502})

	if !errors.As(wrapped, &target) || target.StatusCode != 502 {
		t.Fatal("the typed gateway error did not survive wrapping")
	}
}
