package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/storage"
	"telegram-pc-ai/internal/tools"
)

// TestEndToEndBotToAgent exercises the real path from the Bot Backend to a
// real PC Agent over a real WebSocket: pairing, authentication, dispatch,
// execution against the filesystem, and sandbox enforcement on the agent side.
//
// Only Telegram and the AI gateway are absent; everything between the hub and
// the disk is the production code.
func TestEndToEndBotToAgent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	gateway, hub, store, srv := newTestGateway(t)

	// A sandbox with one readable project and one directory outside it.
	sandbox := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(sandbox); err == nil {
		sandbox = resolved
	}
	projects := filepath.Join(sandbox, "projects")
	if err := os.MkdirAll(projects, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sandbox, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects, "notes.md"), []byte("# Notes\n\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandbox, "private", "secret.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	// --- Pairing, driven exactly as the agent and the user would ------------
	notifications := make(chan *storage.Pairing, 1)
	gateway.Notify = func(p *storage.Pairing) { notifications <- p }

	resp, err := http.Post(srv.URL+"/agent/register", "application/json",
		strings.NewReader(`{"name":"E2E-PC","os":"linux","arch":"amd64"}`))
	if err != nil {
		t.Fatal(err)
	}
	var reg RegisterResponse
	if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	select {
	case <-notifications:
	case <-time.After(3 * time.Second):
		t.Fatal("no pairing notification reached the user")
	}

	// The user types the code they read off the PC.
	pairing, err := store.FindPendingPairingByCode(ctx, reg.PairingCode)
	if err != nil {
		t.Fatal(err)
	}
	token, err := security.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAgent(ctx, &storage.Agent{ID: "agent_e2e", Name: pairing.Name}, token); err != nil {
		t.Fatal(err)
	}
	if err := store.ApprovePairing(ctx, pairing.ID, "agent_e2e", token); err != nil {
		t.Fatal(err)
	}

	// --- The real agent, with a real executor -------------------------------
	paths, err := security.NewPathPolicy(security.PathConfig{AllowedPaths: []string{projects}})
	if err != nil {
		t.Fatal(err)
	}
	commands := security.NewCommandPolicy(security.CommandConfig{
		AllowedCommands: []string{"go"},
		DefaultTimeout:  10 * time.Second,
		MaxTimeout:      20 * time.Second,
	})
	executor := tools.NewExecutor(paths, commands,
		tools.Limits{MaxFileBytes: 1 << 20, MaxOutputBytes: 64 << 10, MaxDirEntries: 100},
		tools.ScreenshotConfig{Enabled: false})

	client, err := NewClient(ClientOptions{
		WebSocketURL:    wsURL(srv),
		Name:            "E2E-PC",
		CredentialsFile: filepath.Join(t.TempDir(), "credentials.json"),
		Executor:        executor,
		ReconnectMin:    50 * time.Millisecond,
		ReconnectMax:    200 * time.Millisecond,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The agent collects the credentials the user just authorised, over the
	// same single-use claim endpoint it would use in production.
	claimed := pollPairing(t, srv, reg.PairingID)
	if claimed.Token == "" {
		t.Fatal("the agent could not collect its credentials")
	}
	client.id, client.token = claimed.AgentID, claimed.Token

	agentCtx, stopAgent := context.WithCancel(ctx)
	defer stopAgent()
	go func() { _ = client.Run(agentCtx) }()

	waitFor(t, func() bool { return hub.Online("agent_e2e") })

	// --- A read-only tool, executed for real --------------------------------
	res, err := hub.Call(ctx, "agent_e2e", &protocol.ToolRequest{
		Type: protocol.TypeToolRequest, RequestID: protocol.NewID("req"),
		Tool: catalog.ReadFile, TimeoutMS: 10000,
		Arguments: json.RawMessage(`{"path":"` + filepath.Join(projects, "notes.md") + `"}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success {
		t.Fatalf("reading an allowed file failed: %v", res.Error)
	}
	var read tools.ReadFileResult
	if err := json.Unmarshal(res.Result, &read); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read.Content, "hello") {
		t.Fatalf("content = %q", read.Content)
	}

	// --- The agent refuses what the server would have let through -----------
	refused, err := hub.Call(ctx, "agent_e2e", &protocol.ToolRequest{
		Type: protocol.TypeToolRequest, RequestID: protocol.NewID("req"),
		Tool: catalog.ReadFile, TimeoutMS: 10000, Approved: true,
		Arguments: json.RawMessage(`{"path":"` + filepath.Join(sandbox, "private", "secret.txt") + `"}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if refused.Success {
		t.Fatal("the agent executed a request outside its own sandbox")
	}
	if refused.Error.Code != protocol.ErrPathNotAllowed {
		t.Fatalf("code = %q, want PATH_NOT_ALLOWED", refused.Error.Code)
	}

	// --- Two concurrent calls must not cross wires --------------------------
	type outcome struct {
		requestID string
		result    *protocol.ToolResult
	}
	results := make(chan outcome, 2)
	for _, tool := range []string{catalog.SystemInfo, catalog.ListDirectory} {
		args := json.RawMessage(`{}`)
		if tool == catalog.ListDirectory {
			args = json.RawMessage(`{"path":"` + projects + `"}`)
		}
		requestID := protocol.NewID("req")
		go func() {
			r, err := hub.Call(ctx, "agent_e2e", &protocol.ToolRequest{
				Type: protocol.TypeToolRequest, RequestID: requestID,
				Tool: tool, TimeoutMS: 20000, Arguments: args,
			}, nil)
			if err != nil {
				results <- outcome{requestID, nil}
				return
			}
			results <- outcome{requestID, r}
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case got := <-results:
			if got.result == nil {
				t.Fatal("a concurrent call failed")
			}
			if got.result.RequestID != got.requestID {
				t.Fatalf("response %q was delivered to the caller of %q",
					got.result.RequestID, got.requestID)
			}
		case <-ctx.Done():
			t.Fatal("a concurrent call never returned")
		}
	}

	// --- Reconnection after the link drops ----------------------------------
	conn, ok := hub.Get("agent_e2e")
	if !ok {
		t.Fatal("the agent vanished")
	}
	conn.Close()
	waitFor(t, func() bool { return !hub.Online("agent_e2e") })
	waitFor(t, func() bool { return hub.Online("agent_e2e") })

	after, err := hub.Call(ctx, "agent_e2e", &protocol.ToolRequest{
		Type: protocol.TypeToolRequest, RequestID: protocol.NewID("req"),
		Tool: catalog.SystemInfo, TimeoutMS: 20000, Arguments: json.RawMessage(`{}`),
	}, nil)
	if err != nil || !after.Success {
		t.Fatalf("the agent did not work after reconnecting: %v %v", err, after)
	}

	// --- Shutting the agent down leaves the hub consistent ------------------
	stopAgent()
	waitFor(t, func() bool { return !hub.Online("agent_e2e") })
	if _, err := hub.Call(ctx, "agent_e2e", &protocol.ToolRequest{
		Type: protocol.TypeToolRequest, RequestID: protocol.NewID("req"), Tool: catalog.SystemInfo,
	}, nil); err != ErrAgentOffline {
		t.Fatalf("got %v, want ErrAgentOffline", err)
	}
}
