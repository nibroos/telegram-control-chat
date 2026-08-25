package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/storage"
)

func newTestGateway(t *testing.T) (*Gateway, *Hub, *storage.Store, *httptest.Server) {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.db"), "pepper-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := NewHub(HubOptions{Logger: log, HeartbeatInterval: time.Second, MaxInFlight: 2})
	gateway := NewGateway(GatewayOptions{
		Hub: hub, Store: store, Logger: log,
		PairingTTL: time.Minute, Heartbeat: time.Second,
	})
	mux := http.NewServeMux()
	gateway.Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return gateway, hub, store, srv
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/agent/ws"
}

// Specification section 23: an agent with no credentials, or the wrong ones,
// must never reach the message loop.
func TestWebSocketRejectsUnauthenticatedAgents(t *testing.T) {
	_, _, store, srv := newTestGateway(t)
	token, _ := security.GenerateToken()
	if err := store.CreateAgent(context.Background(), &storage.Agent{ID: "agent_1", Name: "DEV-PC"}, token); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		headers http.Header
	}{
		{"no credentials", http.Header{}},
		{"no token", http.Header{"X-Agent-Id": []string{"agent_1"}}},
		{"wrong token", http.Header{"X-Agent-Id": []string{"agent_1"}, "X-Agent-Token": []string{"not-the-token"}}},
		{"unknown agent", http.Header{"X-Agent-Id": []string{"agent_nope"}, "X-Agent-Token": []string{token}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL(srv), tc.headers)
			if err == nil {
				conn.Close()
				t.Fatal("the connection was accepted")
			}
			if resp == nil || resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %v, want 401", resp)
			}
		})
	}
}

// A valid agent connects, is registered, and can answer a tool request. This is
// the correlation path: the result must come back to the caller that issued it.
func TestAuthenticatedAgentServesToolRequests(t *testing.T) {
	_, hub, store, srv := newTestGateway(t)
	ctx := context.Background()

	token, _ := security.GenerateToken()
	if err := store.CreateAgent(ctx, &storage.Agent{ID: "agent_1", Name: "DEV-PC"}, token); err != nil {
		t.Fatal(err)
	}

	header := http.Header{}
	header.Set("X-Agent-ID", "agent_1")
	header.Set("X-Agent-Token", token)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), header)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.WriteJSON(protocol.Hello{
		Type: protocol.TypeHello, Version: protocol.Version, AgentID: "agent_1",
		Name: "DEV-PC", OS: "linux", Tools: []string{"get_system_info", "not_a_real_tool"},
	}); err != nil {
		t.Fatal(err)
	}
	var ack protocol.HelloAck
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatal(err)
	}
	if ack.Type != protocol.TypeHelloAck {
		t.Fatalf("first frame is %q", ack.Type)
	}

	waitFor(t, func() bool { return hub.Online("agent_1") })

	// Serve one request from the fake agent side.
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var env protocol.Envelope
			_ = json.Unmarshal(data, &env)
			if env.Type != protocol.TypeToolRequest {
				continue
			}
			var req protocol.ToolRequest
			_ = json.Unmarshal(data, &req)
			_ = conn.WriteJSON(protocol.ToolResult{
				Type: protocol.TypeToolResult, RequestID: req.RequestID, Success: true,
				Result: json.RawMessage(`{"hostname":"DEV-PC"}`),
			})
		}
	}()

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := hub.Call(callCtx, "agent_1", &protocol.ToolRequest{
		RequestID: "req_1", Tool: "get_system_info", Arguments: json.RawMessage(`{}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success || res.RequestID != "req_1" {
		t.Fatalf("result = %+v", res)
	}

	// A tool the agent did not offer must be refused without a round trip.
	refused, err := hub.Call(callCtx, "agent_1", &protocol.ToolRequest{
		RequestID: "req_2", Tool: "take_screenshot", Arguments: json.RawMessage(`{}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if refused.Success || refused.Error.Code != protocol.ErrToolNotFound {
		t.Fatalf("result = %+v, want TOOL_NOT_FOUND", refused)
	}
}

// Progress updates must reach the caller that issued that request, and only
// that caller.
func TestProgressIsDeliveredToTheIssuingCaller(t *testing.T) {
	_, hub, store, srv := newTestGateway(t)
	ctx := context.Background()

	token, _ := security.GenerateToken()
	if err := store.CreateAgent(ctx, &storage.Agent{ID: "agent_1", Name: "DEV-PC"}, token); err != nil {
		t.Fatal(err)
	}
	header := http.Header{}
	header.Set("X-Agent-ID", "agent_1")
	header.Set("X-Agent-Token", token)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), header)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.WriteJSON(protocol.Hello{
		Type: protocol.TypeHello, Version: protocol.Version, Name: "DEV-PC",
		Tools: []string{"run_command"},
	}); err != nil {
		t.Fatal(err)
	}
	var ack protocol.HelloAck
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return hub.Online("agent_1") })

	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var env protocol.Envelope
			_ = json.Unmarshal(data, &env)
			if env.Type != protocol.TypeToolRequest {
				continue
			}
			var req protocol.ToolRequest
			_ = json.Unmarshal(data, &req)

			// Two updates for this request, plus one for a request nobody is
			// waiting on, which must be dropped rather than misdelivered.
			_ = conn.WriteJSON(protocol.Progress{
				Type: protocol.TypeProgress, RequestID: req.RequestID,
				Message: "still running the command", ElapsedMS: 5000,
			})
			_ = conn.WriteJSON(protocol.Progress{
				Type: protocol.TypeProgress, RequestID: "req_nobody_is_waiting",
				Message: "orphan", ElapsedMS: 5000,
			})
			_ = conn.WriteJSON(protocol.Progress{
				Type: protocol.TypeProgress, RequestID: req.RequestID,
				Message: "still running the command", ElapsedMS: 10000,
			})
			_ = conn.WriteJSON(protocol.ToolResult{
				Type: protocol.TypeToolResult, RequestID: req.RequestID, Success: true,
				Result: json.RawMessage(`{"exit_code":0}`),
			})
		}
	}()

	updates := make(chan *protocol.Progress, 8)
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := hub.Call(callCtx, "agent_1", &protocol.ToolRequest{
		RequestID: "req_watched", Tool: "run_command", Arguments: json.RawMessage(`{}`),
	}, func(p *protocol.Progress) { updates <- p })
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success {
		t.Fatalf("result = %+v", res)
	}

	seen := 0
	deadline := time.After(2 * time.Second)
	for seen < 2 {
		select {
		case p := <-updates:
			if p.RequestID != "req_watched" {
				t.Fatalf("received an update for %q", p.RequestID)
			}
			if p.Message == "orphan" {
				t.Fatal("an update for another request was delivered here")
			}
			seen++
		case <-deadline:
			t.Fatalf("received %d of 2 progress updates", seen)
		}
	}
}

func TestCallOnOfflineAgentFails(t *testing.T) {
	_, hub, _, _ := newTestGateway(t)

	_, err := hub.Call(context.Background(), "agent_missing", &protocol.ToolRequest{
		RequestID: "req_1", Tool: "get_system_info",
	}, nil)
	if err != ErrAgentOffline {
		t.Fatalf("got %v, want ErrAgentOffline", err)
	}
	if hub.Online("agent_missing") {
		t.Fatal("an unknown agent reported as online")
	}
}

// Pairing codes come from the server, are single-use, and yield credentials
// only after the user confirms (specification sections 44 and 45).
func TestPairingHandshake(t *testing.T) {
	gateway, _, store, srv := newTestGateway(t)
	ctx := context.Background()

	// Notify runs on its own goroutine, so the result is handed back over a
	// channel rather than a plain variable.
	notifications := make(chan *storage.Pairing, 1)
	gateway.Notify = func(p *storage.Pairing) { notifications <- p }

	resp, err := http.Post(srv.URL+"/agent/register", "application/json",
		strings.NewReader(`{"name":"DEV-PC","os":"linux","arch":"amd64"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var reg RegisterResponse
	if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
		t.Fatal(err)
	}
	if len(reg.PairingCode) != 6 || reg.PairingID == "" {
		t.Fatalf("registration = %+v", reg)
	}

	// Before the user confirms, polling must yield nothing.
	status := pollPairing(t, srv, reg.PairingID)
	if status.Token != "" {
		t.Fatal("credentials were issued before the user confirmed")
	}

	pairing, err := store.FindPendingPairingByCode(ctx, reg.PairingCode)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := security.GenerateToken()
	if err := store.CreateAgent(ctx, &storage.Agent{ID: "agent_1", Name: pairing.Name}, token); err != nil {
		t.Fatal(err)
	}
	if err := store.ApprovePairing(ctx, pairing.ID, "agent_1", token); err != nil {
		t.Fatal(err)
	}

	claimed := pollPairing(t, srv, reg.PairingID)
	if claimed.AgentID != "agent_1" || claimed.Token != token {
		t.Fatalf("claim = %+v", claimed)
	}
	// Single use: a second poll must not hand out the token again.
	if second := pollPairing(t, srv, reg.PairingID); second.Token != "" {
		t.Fatal("the token was issued twice")
	}

	select {
	case notified := <-notifications:
		if notified.Name != "DEV-PC" {
			t.Fatalf("notified about %q", notified.Name)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the user was not told a PC is waiting to be paired")
	}
}

func pollPairing(t *testing.T, srv *httptest.Server, pairingID string) StatusResponse {
	t.Helper()
	resp, err := http.Get(srv.URL + "/agent/register/status?pairing_id=" + pairingID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var status StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestRegisterRejectsMalformedRequests(t *testing.T) {
	_, _, _, srv := newTestGateway(t)

	for _, body := range []string{`{}`, `{"name":""}`, `not json`} {
		resp, err := http.Post(srv.URL+"/agent/register", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("body %q was accepted", body)
		}
	}
}

func TestIntersectToolsDropsUnknownNames(t *testing.T) {
	got := intersectTools([]string{"read_file", "definitely_not_a_tool", "git_status"})

	if len(got) != 2 {
		t.Fatalf("kept %v", got)
	}
	for _, name := range got {
		if name == "definitely_not_a_tool" {
			t.Fatal("an agent widened its own surface with an unknown tool")
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition was not met within the timeout")
}
