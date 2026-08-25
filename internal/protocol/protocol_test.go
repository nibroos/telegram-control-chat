package protocol

import (
	"encoding/json"
	"testing"
)

// Every operation carries a unique ID so a response can never be matched to the
// wrong request (specification section 25).
func TestNewIDIsUniqueAndPrefixed(t *testing.T) {
	seen := make(map[string]bool, 1000)
	for i := 0; i < 1000; i++ {
		id := NewID("req")
		if seen[id] {
			t.Fatalf("duplicate id %q after %d draws", id, i)
		}
		seen[id] = true
		if len(id) < 8 || id[:4] != "req_" {
			t.Fatalf("unexpected id shape %q", id)
		}
	}
}

func TestEnvelopeIdentifiesConcreteMessages(t *testing.T) {
	req := ToolRequest{
		Type: TypeToolRequest, RequestID: "req_1", Tool: "get_system_info",
		Arguments: json.RawMessage(`{}`), TimeoutMS: 15000,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Type != TypeToolRequest {
		t.Fatalf("type = %q", env.Type)
	}

	var round ToolRequest
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatal(err)
	}
	if round.RequestID != req.RequestID || round.Tool != req.Tool || round.TimeoutMS != req.TimeoutMS {
		t.Fatalf("round trip changed the request: %+v", round)
	}
}

func TestToolResultCarriesStructuredErrors(t *testing.T) {
	res := ToolResult{
		Type: TypeToolResult, RequestID: "req_1", Success: false,
		Error: Errorf(ErrPermissionDenied, "path is outside allowed directories"),
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var round ToolResult
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatal(err)
	}
	if round.Success {
		t.Fatal("a failure round-tripped as a success")
	}
	if round.Error == nil || round.Error.Code != ErrPermissionDenied {
		t.Fatalf("error = %+v", round.Error)
	}
	if round.Error.Error() == "" {
		t.Fatal("the error has no message")
	}
}

// The error codes are a closed set that the Telegram layer maps to text; a
// silently renamed constant would surface as an unexplained failure.
func TestErrorCodesAreDistinct(t *testing.T) {
	codes := []string{
		ErrUnauthorized, ErrAgentOffline, ErrToolNotFound, ErrInvalidArgument,
		ErrPermissionDenied, ErrApprovalRequired, ErrApprovalExpired, ErrCommandTimeout,
		ErrFileNotFound, ErrPathNotAllowed, ErrProcessNotFound, ErrExecutionFailed,
		ErrInternal, ErrCancelled,
	}
	seen := map[string]bool{}
	for _, code := range codes {
		if code == "" {
			t.Fatal("an error code is empty")
		}
		if seen[code] {
			t.Fatalf("duplicate error code %q", code)
		}
		seen[code] = true
	}
}
