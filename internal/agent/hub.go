// Package agent implements both halves of the PC Agent link: the Hub, which
// runs inside the Bot Backend and tracks connected agents, and the Client,
// which runs on the controlled PC and executes tools.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"telegram-pc-ai/internal/protocol"
)

// Hub tracks the live WebSocket connections from PC Agents.
//
// Agents connect outbound, so nothing on the controlled machine is exposed to
// the internet; the Hub is the only side that listens.
type Hub struct {
	mu    sync.RWMutex
	conns map[string]*Conn
	log   *slog.Logger

	heartbeat   time.Duration
	callTimeou  time.Duration
	maxInFlight int

	// listeners are notified when an agent connects or disconnects.
	listenerMu sync.Mutex
	listeners  []func(agentID string, online bool)
}

// HubOptions configures the hub.
type HubOptions struct {
	Logger            *slog.Logger
	HeartbeatInterval time.Duration
	CallTimeout       time.Duration
	MaxInFlight       int
}

// NewHub creates an agent hub.
func NewHub(opts HubOptions) *Hub {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = 15 * time.Second
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = 30 * time.Second
	}
	if opts.MaxInFlight <= 0 {
		opts.MaxInFlight = 4
	}
	return &Hub{
		conns:       map[string]*Conn{},
		log:         opts.Logger,
		heartbeat:   opts.HeartbeatInterval,
		callTimeou:  opts.CallTimeout,
		maxInFlight: opts.MaxInFlight,
	}
}

// OnPresenceChange registers a callback fired when an agent connects or drops.
func (h *Hub) OnPresenceChange(fn func(agentID string, online bool)) {
	h.listenerMu.Lock()
	defer h.listenerMu.Unlock()
	h.listeners = append(h.listeners, fn)
}

func (h *Hub) notify(agentID string, online bool) {
	h.listenerMu.Lock()
	listeners := append([]func(string, bool){}, h.listeners...)
	h.listenerMu.Unlock()
	for _, fn := range listeners {
		go fn(agentID, online)
	}
}

// Conn is one connected PC Agent.
type Conn struct {
	AgentID     string
	Name        string
	Info        protocol.Hello
	ConnectedAt time.Time

	hub   *Hub
	ws    *websocket.Conn
	log   *slog.Logger
	tools map[string]bool

	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan *protocol.ToolResult
	// progress holds the caller's live-update handler for each in-flight
	// request, keyed the same way as pending so an update can never be
	// delivered to the wrong operation.
	progress map[string]func(*protocol.Progress)

	// slots bounds concurrent tool executions on one machine.
	slots chan struct{}

	closeOnce sync.Once
	closed    chan struct{}

	lastSeenMu sync.Mutex
	lastSeen   time.Time
}

// Register adds a connection, replacing any previous one for the same agent.
// A second connection from the same agent means the first is stale.
func (h *Hub) Register(c *Conn) {
	h.mu.Lock()
	if existing, ok := h.conns[c.AgentID]; ok {
		h.mu.Unlock()
		existing.Close()
		h.mu.Lock()
	}
	h.conns[c.AgentID] = c
	h.mu.Unlock()
	h.log.Info("agent connected", "agent_id", c.AgentID, "name", c.Name, "os", c.Info.OS)
	h.notify(c.AgentID, true)
}

// Unregister removes a connection if it is still the current one.
func (h *Hub) Unregister(c *Conn) {
	h.mu.Lock()
	if current, ok := h.conns[c.AgentID]; ok && current == c {
		delete(h.conns, c.AgentID)
	}
	h.mu.Unlock()
	h.log.Info("agent disconnected", "agent_id", c.AgentID, "name", c.Name)
	h.notify(c.AgentID, false)
}

// Get returns the live connection for an agent.
func (h *Hub) Get(agentID string) (*Conn, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.conns[agentID]
	return c, ok
}

// Online reports whether an agent is currently connected.
func (h *Hub) Online(agentID string) bool {
	_, ok := h.Get(agentID)
	return ok
}

// OnlineIDs lists the connected agents.
func (h *Hub) OnlineIDs() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.conns))
	for id := range h.conns {
		out = append(out, id)
	}
	return out
}

// ErrAgentOffline is returned when there is no live connection.
var ErrAgentOffline = errors.New("agent offline")

// Call sends a tool request to an agent and waits for its result.
//
// Correlation is by request ID: a response is delivered only to the goroutine
// that issued that exact request, so two concurrent operations can never see
// each other's results. onProgress, when non-nil, receives the agent's live
// updates for this request and only this request.
func (h *Hub) Call(ctx context.Context, agentID string, req *protocol.ToolRequest, onProgress func(*protocol.Progress)) (*protocol.ToolResult, error) {
	conn, ok := h.Get(agentID)
	if !ok {
		return nil, ErrAgentOffline
	}
	return conn.Call(ctx, req, onProgress)
}

// Call issues a request on this connection.
func (c *Conn) Call(ctx context.Context, req *protocol.ToolRequest, onProgress func(*protocol.Progress)) (*protocol.ToolResult, error) {
	if len(c.tools) > 0 && !c.tools[req.Tool] {
		return &protocol.ToolResult{
			Type: protocol.TypeToolResult, RequestID: req.RequestID, Success: false,
			Error: protocol.Errorf(protocol.ErrToolNotFound,
				"the agent %q does not offer the tool %q", c.Name, req.Tool),
		}, nil
	}

	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, ErrAgentOffline
	}

	replies := make(chan *protocol.ToolResult, 1)
	c.pendingMu.Lock()
	c.pending[req.RequestID] = replies
	if onProgress != nil {
		c.progress[req.RequestID] = onProgress
	}
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, req.RequestID)
		delete(c.progress, req.RequestID)
		c.pendingMu.Unlock()
	}()

	req.Type = protocol.TypeToolRequest
	if err := c.write(req); err != nil {
		return nil, err
	}

	select {
	case res := <-replies:
		return res, nil
	case <-c.closed:
		return nil, ErrAgentOffline
	case <-ctx.Done():
		// Tell the agent to stop working on something nobody is waiting for.
		_ = c.write(&protocol.Cancel{Type: protocol.TypeCancel, RequestID: req.RequestID})
		return nil, ctx.Err()
	}
}

// write serialises one frame. A single mutex is required because the WebSocket
// library permits only one concurrent writer.
func (c *Conn) write(v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.SetWriteDeadline(time.Now().Add(20 * time.Second)); err != nil {
		return err
	}
	return c.ws.WriteJSON(v)
}

// Close terminates the connection once.
func (c *Conn) Close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.ws.Close()
	})
}

// LastSeen reports the time of the most recent frame from this agent.
func (c *Conn) LastSeen() time.Time {
	c.lastSeenMu.Lock()
	defer c.lastSeenMu.Unlock()
	return c.lastSeen
}

func (c *Conn) touch() {
	c.lastSeenMu.Lock()
	c.lastSeen = time.Now()
	c.lastSeenMu.Unlock()
}

// readLoop consumes frames until the connection fails. It runs for the life of
// the connection and is the only reader.
func (c *Conn) readLoop(onHeartbeat func()) {
	defer c.Close()
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				c.log.Debug("agent read ended", "agent_id", c.AgentID, "error", err)
			}
			return
		}
		c.touch()

		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			c.log.Warn("malformed frame from agent", "agent_id", c.AgentID)
			continue
		}
		switch env.Type {
		case protocol.TypeToolResult:
			var res protocol.ToolResult
			if err := json.Unmarshal(data, &res); err != nil {
				c.log.Warn("malformed tool result", "agent_id", c.AgentID)
				continue
			}
			c.pendingMu.Lock()
			ch, ok := c.pending[res.RequestID]
			if ok {
				delete(c.pending, res.RequestID)
			}
			c.pendingMu.Unlock()
			if !ok {
				// A result for a request that already timed out or was
				// cancelled. Dropping it is correct: nothing is waiting, and
				// delivering it elsewhere would mix up operations.
				c.log.Debug("dropping unmatched tool result", "request_id", res.RequestID)
				continue
			}
			ch <- &res
		case protocol.TypePong:
			if onHeartbeat != nil {
				onHeartbeat()
			}
		case protocol.TypeProgress:
			var p protocol.Progress
			if err := json.Unmarshal(data, &p); err != nil {
				continue
			}
			c.pendingMu.Lock()
			handler, ok := c.progress[p.RequestID]
			c.pendingMu.Unlock()
			if ok {
				// The handler edits a Telegram message, so it runs off the read
				// loop: a slow API call must not stall the connection.
				go handler(&p)
			}
		default:
			c.log.Debug("ignoring unexpected frame", "type", env.Type)
		}
	}
}

// pingLoop keeps the connection warm and detects a silently dead peer.
func (c *Conn) pingLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-ticker.C:
			if time.Since(c.LastSeen()) > 3*interval {
				c.log.Warn("agent stopped responding", "agent_id", c.AgentID)
				c.Close()
				return
			}
			if err := c.write(&protocol.Heartbeat{
				Type: protocol.TypePing, Time: time.Now().UTC().Format(time.RFC3339),
			}); err != nil {
				c.Close()
				return
			}
		}
	}
}
