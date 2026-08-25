package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"telegram-pc-ai/internal/audit"
	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/storage"
)

// Gateway exposes the HTTP surface that PC Agents connect to: a pairing
// handshake and the authenticated WebSocket upgrade.
type Gateway struct {
	hub        *Hub
	store      *storage.Store
	log        *slog.Logger
	pairingTTL time.Duration
	maxFrame   int64
	heartbeat  time.Duration
	// Notify is called when a new PC asks to be paired, so the bot can tell the
	// user a code is waiting.
	Notify func(p *storage.Pairing)
	// Audit records connection-level events. Optional; nil disables it.
	Audit *audit.Logger
}

// GatewayOptions configures the gateway.
type GatewayOptions struct {
	Hub        *Hub
	Store      *storage.Store
	Logger     *slog.Logger
	PairingTTL time.Duration
	MaxFrame   int64
	Heartbeat  time.Duration
	Audit      *audit.Logger
}

// NewGateway creates the agent-facing HTTP gateway.
func NewGateway(opts GatewayOptions) *Gateway {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.PairingTTL <= 0 {
		opts.PairingTTL = 10 * time.Minute
	}
	if opts.MaxFrame <= 0 {
		opts.MaxFrame = 16 << 20
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = 15 * time.Second
	}
	return &Gateway{
		hub: opts.Hub, store: opts.Store, log: opts.Logger, Audit: opts.Audit,
		pairingTTL: opts.PairingTTL, maxFrame: opts.MaxFrame, heartbeat: opts.Heartbeat,
	}
}

// Routes registers the gateway's handlers.
func (g *Gateway) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /agent/register", g.handleRegister)
	mux.HandleFunc("GET /agent/register/status", g.handleRegisterStatus)
	mux.HandleFunc("GET /agent/ws", g.handleWebSocket)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok", "agents_online": len(g.hub.OnlineIDs()),
		})
	})
}

// RegisterRequest is what an unpaired agent sends.
type RegisterRequest struct {
	Name     string `json:"name"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
}

// RegisterResponse carries the pairing code the user must confirm.
type RegisterResponse struct {
	PairingID   string `json:"pairing_id"`
	PairingCode string `json:"pairing_code"`
	ExpiresAt   string `json:"expires_at"`
}

// handleRegister starts a pairing. The code is generated here, on the server:
// a code chosen by the machine asking to be trusted would be no evidence at
// all. It is returned to the agent so the user can read it off the PC's own
// screen and type it into Telegram, which is what proves physical access.
func (g *Gateway) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req RegisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidArgument, "malformed request body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 64 {
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidArgument, "name is required and must be at most 64 characters")
		return
	}

	_ = g.store.ExpirePairings(r.Context())

	code, err := security.GeneratePairingCode(6)
	if err != nil {
		g.log.Error("cannot generate pairing code", "error", err)
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "cannot generate pairing code")
		return
	}
	pairing := &storage.Pairing{
		ID: protocol.NewID("pair"), Code: code, Name: name,
		OS: trim(req.OS, 64), Arch: trim(req.Arch, 32), Hostname: trim(req.Hostname, 128),
		Version: trim(req.Version, 32), ExpiresAt: time.Now().Add(g.pairingTTL),
	}
	if err := g.store.CreatePairing(r.Context(), pairing); err != nil {
		g.log.Error("cannot store pairing", "error", err)
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "cannot start pairing")
		return
	}
	g.log.Info("pairing requested", "pairing_id", pairing.ID, "name", name)
	g.record(r.Context(), audit.Event{Event: "pairing_requested", Status: "pending"})
	if g.Notify != nil {
		go g.Notify(pairing)
	}
	writeJSON(w, http.StatusOK, RegisterResponse{
		PairingID:   pairing.ID,
		PairingCode: code,
		ExpiresAt:   pairing.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// StatusResponse is the pairing poll result.
type StatusResponse struct {
	Status  string `json:"status"`
	AgentID string `json:"agent_id,omitempty"`
	Token   string `json:"token,omitempty"`
}

// handleRegisterStatus lets the agent collect its credentials once the user has
// confirmed. The credentials are handed out exactly once.
func (g *Gateway) handleRegisterStatus(w http.ResponseWriter, r *http.Request) {
	pairingID := r.URL.Query().Get("pairing_id")
	if pairingID == "" {
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidArgument, "pairing_id is required")
		return
	}
	agentID, token, err := g.store.ClaimPairing(r.Context(), pairingID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		writeError(w, http.StatusNotFound, protocol.ErrUnauthorized, "unknown pairing")
		return
	case err != nil:
		var perr *protocol.Error
		if errors.As(err, &perr) {
			writeError(w, http.StatusGone, perr.Code, perr.Message)
			return
		}
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "cannot check pairing")
		return
	}
	if agentID == "" {
		writeJSON(w, http.StatusOK, StatusResponse{Status: storage.PairingPending})
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: storage.PairingApproved, AgentID: agentID, Token: token})
}

var upgrader = websocket.Upgrader{
	HandshakeTimeout: 15 * time.Second,
	ReadBufferSize:   32 << 10,
	WriteBufferSize:  32 << 10,
	// Agents are not browsers, so there is no Origin to honour and no
	// cross-origin risk to guard against here; authentication is what matters.
	CheckOrigin: func(*http.Request) bool { return true },
}

// handleWebSocket authenticates the agent and, only then, upgrades.
//
// Authentication happens before the upgrade so an unauthorised agent gets a
// plain 401 and never reaches the message loop.
func (g *Gateway) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	agentID, token, ok := agentCredentials(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, protocol.ErrUnauthorized, "agent credentials are required")
		return
	}
	record, err := g.store.AuthenticateAgent(r.Context(), agentID, token)
	if err != nil {
		g.log.Warn("agent authentication failed", "agent_id", agentID, "remote", r.RemoteAddr)
		g.record(r.Context(), audit.Event{
			AgentID: agentID, Event: "agent_auth_failed", Status: "denied",
			ErrorCode: protocol.ErrUnauthorized,
		})
		writeError(w, http.StatusUnauthorized, protocol.ErrUnauthorized, "invalid agent credentials")
		return
	}

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		g.log.Warn("websocket upgrade failed", "agent_id", agentID, "error", err)
		return
	}
	ws.SetReadLimit(g.maxFrame)

	// The first frame must be a hello, within a short window.
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	var hello protocol.Hello
	if err := ws.ReadJSON(&hello); err != nil || hello.Type != protocol.TypeHello {
		g.log.Warn("agent sent no hello", "agent_id", agentID, "error", err)
		_ = ws.Close()
		return
	}
	// The connection's identity comes from the verified credentials, never from
	// the hello body: an agent cannot claim to be a different PC.
	hello.AgentID = record.ID
	// After the handshake, liveness is enforced by the heartbeat rather than a
	// read deadline, so a long-running tool does not look like a dead peer.
	_ = ws.SetReadDeadline(time.Time{})

	conn := &Conn{
		AgentID: record.ID, Name: record.Name, Info: hello, ConnectedAt: time.Now(),
		hub: g.hub, ws: ws, log: g.log,
		tools:    toSet(intersectTools(hello.Tools)),
		pending:  map[string]chan *protocol.ToolResult{},
		progress: map[string]func(*protocol.Progress){},
		slots:    make(chan struct{}, g.hub.maxInFlight),
		closed:   make(chan struct{}),
	}
	conn.touch()

	if err := conn.write(&protocol.HelloAck{
		Type: protocol.TypeHelloAck, Version: protocol.Version,
		HeartbeatInterval: g.heartbeat.String(),
		ServerTime:        time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		_ = ws.Close()
		return
	}

	ctx := context.WithoutCancel(r.Context())
	_ = g.store.UpdateAgentPresence(ctx, record.ID, hello.OS, hello.Arch, hello.Hostname, hello.AgentVer)

	g.hub.Register(conn)
	g.record(ctx, audit.Event{AgentID: record.ID, Event: "agent_connected", Status: "success"})
	defer func() {
		g.hub.Unregister(conn)
		_ = g.store.TouchAgent(context.Background(), record.ID)
		g.record(context.Background(), audit.Event{
			AgentID: record.ID, Event: "agent_disconnected", Status: "success",
			Duration: time.Since(conn.ConnectedAt),
		})
	}()

	go conn.pingLoop(g.heartbeat)
	conn.readLoop(func() {
		_ = g.store.TouchAgent(context.Background(), record.ID)
	})
}

// agentCredentials reads the agent identity from headers, accepting either a
// bearer token or an explicit token header.
func agentCredentials(r *http.Request) (id, token string, ok bool) {
	id = strings.TrimSpace(r.Header.Get("X-Agent-ID"))
	token = strings.TrimSpace(r.Header.Get("X-Agent-Token"))
	if token == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	if id == "" || token == "" {
		return "", "", false
	}
	return id, token, true
}

// record writes a connection-level audit entry when auditing is configured.
func (g *Gateway) record(ctx context.Context, e audit.Event) {
	if g.Audit != nil {
		g.Audit.Record(ctx, e)
	}
}

// intersectTools keeps only tools the server's own catalog knows about, so an
// agent cannot advertise a capability the server has no schema for.
func intersectTools(offered []string) []string {
	known := map[string]bool{}
	for _, name := range catalog.Names() {
		known[name] = true
	}
	var out []string
	for _, name := range offered {
		if known[name] {
			out = append(out, name)
		}
	}
	return out
}

func toSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"success": false,
		"error":   map[string]string{"code": code, "message": message},
	})
}
