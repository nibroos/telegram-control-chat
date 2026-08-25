package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/tools"
)

// Version is reported to the server at connection time.
const Version = "1.0.0"

// Client is the PC Agent: it runs on the controlled machine, keeps one outbound
// connection to the Bot Backend, and executes approved tool requests.
type Client struct {
	wsURL    string
	pairURL  string
	name     string
	credFile string
	insecure bool

	reconnectMin time.Duration
	reconnectMax time.Duration

	exec *tools.Executor
	log  *slog.Logger
	http *http.Client

	credMu sync.Mutex
	id     string
	token  string

	runningMu sync.Mutex
	running   map[string]context.CancelFunc
}

// ClientOptions configures the PC Agent.
type ClientOptions struct {
	WebSocketURL    string
	PairURL         string
	Name            string
	CredentialsFile string
	AgentID         string
	AgentToken      string
	Insecure        bool
	ReconnectMin    time.Duration
	ReconnectMax    time.Duration
	Executor        *tools.Executor
	Logger          *slog.Logger
}

// Credentials is the on-disk agent identity issued at pairing time.
type Credentials struct {
	AgentID string `json:"agent_id"`
	Token   string `json:"token"`
	Server  string `json:"server"`
	Paired  string `json:"paired_at"`
}

// NewClient builds a PC Agent client.
func NewClient(opts ClientOptions) (*Client, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Executor == nil {
		return nil, errors.New("executor is required")
	}
	if opts.ReconnectMin <= 0 {
		opts.ReconnectMin = time.Second
	}
	if opts.ReconnectMax <= 0 {
		opts.ReconnectMax = 60 * time.Second
	}
	pairURL := opts.PairURL
	if pairURL == "" {
		derived, err := derivePairURL(opts.WebSocketURL)
		if err != nil {
			return nil, err
		}
		pairURL = derived
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if opts.Insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &Client{
		wsURL:        opts.WebSocketURL,
		pairURL:      pairURL,
		name:         opts.Name,
		credFile:     opts.CredentialsFile,
		insecure:     opts.Insecure,
		reconnectMin: opts.ReconnectMin,
		reconnectMax: opts.ReconnectMax,
		exec:         opts.Executor,
		log:          opts.Logger,
		http:         &http.Client{Timeout: 30 * time.Second, Transport: transport},
		id:           opts.AgentID,
		token:        opts.AgentToken,
		running:      map[string]context.CancelFunc{},
	}, nil
}

// derivePairURL turns the WebSocket endpoint into the HTTPS pairing base:
// wss://host/agent/ws becomes https://host/agent.
func derivePairURL(wsURL string) (string, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return "", fmt.Errorf("invalid server url: %w", err)
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	default:
		return "", fmt.Errorf("server url must use ws:// or wss://")
	}
	u.Path = strings.TrimSuffix(u.Path, "/ws")
	if u.Path == "" {
		u.Path = "/agent"
	}
	return u.String(), nil
}

// Run pairs if necessary, then keeps the connection up until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	if err := c.ensureCredentials(ctx); err != nil {
		return err
	}

	backoff := c.reconnectMin
	for {
		if ctx.Err() != nil {
			return nil
		}
		started := time.Now()
		err := c.connectOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		// A connection that actually stood up resets the backoff. Without this
		// the delay ratchets to the ceiling and stays there, so an agent that
		// has survived a few restarts takes a full minute to come back from
		// one that lasts seconds.
		if time.Since(started) > 30*time.Second {
			backoff = c.reconnectMin
		}
		if err != nil {
			c.log.Warn("connection lost", "error", err, "retry_in", backoff.Round(time.Second))
		} else {
			c.log.Info("disconnected", "retry_in", backoff.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		// Exponential backoff, capped, so a server outage does not turn into a
		// reconnect storm.
		backoff *= 2
		if backoff > c.reconnectMax {
			backoff = c.reconnectMax
		}
	}
}

// ensureCredentials loads, or obtains through pairing, this agent's identity.
func (c *Client) ensureCredentials(ctx context.Context) error {
	c.credMu.Lock()
	haveEnv := c.id != "" && c.token != ""
	c.credMu.Unlock()
	if haveEnv {
		c.log.Info("using agent credentials from the environment")
		return nil
	}
	if creds, err := c.loadCredentials(); err == nil && creds.AgentID != "" && creds.Token != "" {
		c.credMu.Lock()
		c.id, c.token = creds.AgentID, creds.Token
		c.credMu.Unlock()
		c.log.Info("loaded agent credentials", "agent_id", creds.AgentID, "file", c.credFile)
		return nil
	}
	return c.pair(ctx)
}

// pair performs the enrolment handshake and prints the code the user must
// confirm in Telegram.
func (c *Client) pair(ctx context.Context) error {
	hostname, _ := os.Hostname()
	body, _ := json.Marshal(RegisterRequest{
		Name: c.name, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Hostname: hostname, Version: Version,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.pairURL+"/register", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the bot backend at %s: %w", c.pairURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pairing was refused (HTTP %d)", resp.StatusCode)
	}
	var reg RegisterResponse
	if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
		return fmt.Errorf("malformed pairing response: %w", err)
	}

	fmt.Printf("\n  This PC is not paired yet.\n\n"+
		"  Pairing code: %s\n\n"+
		"  Send this to your bot in Telegram:  /pair %s\n\n"+
		"  The code expires at %s.\n\n", reg.PairingCode, reg.PairingCode, reg.ExpiresAt)

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		statusURL := fmt.Sprintf("%s/register/status?pairing_id=%s", c.pairURL, url.QueryEscape(reg.PairingID))
		sreq, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
		if err != nil {
			return err
		}
		sresp, err := c.http.Do(sreq)
		if err != nil {
			c.log.Warn("pairing poll failed", "error", err)
			continue
		}
		var status StatusResponse
		decodeErr := json.NewDecoder(sresp.Body).Decode(&status)
		code := sresp.StatusCode
		sresp.Body.Close()
		if code == http.StatusGone {
			return errors.New("the pairing code expired; restart the agent to get a new one")
		}
		if code != http.StatusOK || decodeErr != nil {
			continue
		}
		if status.Token == "" {
			continue
		}
		c.credMu.Lock()
		c.id, c.token = status.AgentID, status.Token
		c.credMu.Unlock()
		if err := c.saveCredentials(Credentials{
			AgentID: status.AgentID, Token: status.Token, Server: c.wsURL,
			Paired: time.Now().Format(time.RFC3339),
		}); err != nil {
			c.log.Warn("could not save credentials; the agent will need to pair again next start", "error", err)
		}
		fmt.Printf("  Paired. Agent ID: %s\n\n", status.AgentID)
		return nil
	}
}

func (c *Client) loadCredentials() (Credentials, error) {
	var creds Credentials
	data, err := os.ReadFile(c.credFile)
	if err != nil {
		return creds, err
	}
	err = json.Unmarshal(data, &creds)
	return creds, err
}

func (c *Client) saveCredentials(creds Credentials) error {
	if dir := filepath.Dir(c.credFile); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	// 0600: the token is a credential for this machine.
	return os.WriteFile(c.credFile, data, 0o600)
}

// connectOnce establishes one connection and serves it until it fails.
func (c *Client) connectOnce(ctx context.Context) error {
	c.credMu.Lock()
	id, token := c.id, c.token
	c.credMu.Unlock()

	dialer := &websocket.Dialer{
		HandshakeTimeout: 20 * time.Second,
		Proxy:            http.ProxyFromEnvironment,
	}
	if c.insecure {
		dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	header := http.Header{}
	header.Set("X-Agent-ID", id)
	header.Set("X-Agent-Token", token)
	header.Set("User-Agent", "telegram-pc-agent/"+Version)

	ws, resp, err := dialer.DialContext(ctx, c.wsURL, header)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("the server rejected these agent credentials; delete %s and pair again", c.credFile)
		}
		return err
	}
	defer ws.Close()

	hostname, _ := os.Hostname()
	hello := protocol.Hello{
		Type: protocol.TypeHello, Version: protocol.Version, AgentID: id, Name: c.name,
		OS: runtime.GOOS, Arch: runtime.GOARCH, Hostname: hostname, AgentVer: Version,
		Tools:           c.exec.Supported(),
		AllowedPaths:    c.exec.AllowedPaths(),
		AllowedCommands: c.exec.AllowedCommands(),
	}
	if err := ws.WriteJSON(hello); err != nil {
		return err
	}
	var ack protocol.HelloAck
	_ = ws.SetReadDeadline(time.Now().Add(20 * time.Second))
	if err := ws.ReadJSON(&ack); err != nil {
		return fmt.Errorf("no acknowledgement from the server: %w", err)
	}
	_ = ws.SetReadDeadline(time.Time{})
	c.log.Info("connected to bot backend", "agent_id", id, "tools", len(hello.Tools))

	return c.serve(ctx, ws)
}

// serve reads requests and dispatches them, one goroutine per request so a slow
// tool does not block the connection.
func (c *Client) serve(ctx context.Context, ws *websocket.Conn) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var writeMu sync.Mutex
	send := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(30 * time.Second))
		return ws.WriteJSON(v)
	}

	// Closing the socket when the context ends unblocks the read below.
	go func() {
		<-ctx.Done()
		_ = ws.Close()
	}()

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return err
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		switch env.Type {
		case protocol.TypePing:
			if err := send(&protocol.Heartbeat{
				Type: protocol.TypePong, Time: time.Now().UTC().Format(time.RFC3339),
			}); err != nil {
				return err
			}
		case protocol.TypeCancel:
			var cancelMsg protocol.Cancel
			if err := json.Unmarshal(data, &cancelMsg); err == nil {
				c.cancelRequest(cancelMsg.RequestID)
			}
		case protocol.TypeToolRequest:
			var req protocol.ToolRequest
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			go c.handleRequest(ctx, &req, send)
		}
	}
}

func (c *Client) handleRequest(ctx context.Context, req *protocol.ToolRequest, send func(any) error) {
	reqCtx, cancel := context.WithCancel(ctx)
	c.runningMu.Lock()
	c.running[req.RequestID] = cancel
	c.runningMu.Unlock()
	defer func() {
		cancel()
		c.runningMu.Lock()
		delete(c.running, req.RequestID)
		c.runningMu.Unlock()
	}()

	c.log.Info("tool request", "request_id", req.RequestID, "tool", req.Tool, "approved", req.Approved)

	// Long tools report in periodically so the user sees the machine is still
	// working, rather than only a clock ticking on the bot's side.
	done := make(chan struct{})
	defer close(done)
	go c.reportProgress(done, req, send)

	result := c.exec.Execute(reqCtx, req)
	if err := send(result); err != nil {
		c.log.Warn("cannot send tool result", "request_id", req.RequestID, "error", err)
		return
	}
	status := "success"
	if !result.Success {
		status = "failed"
	}
	c.log.Info("tool result", "request_id", req.RequestID, "tool", req.Tool,
		"status", status, "duration_ms", result.DurationM)
}

// progressInterval is how often a running tool reports that it is still alive.
// The first update is deliberately delayed by a full interval so that ordinary,
// fast tools never produce one.
const progressInterval = 5 * time.Second

func (c *Client) reportProgress(done <-chan struct{}, req *protocol.ToolRequest, send func(any) error) {
	started := time.Now()
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			elapsed := time.Since(started)
			if err := send(&protocol.Progress{
				Type:      protocol.TypeProgress,
				RequestID: req.RequestID,
				Message:   describeRunning(req.Tool),
				ElapsedMS: elapsed.Milliseconds(),
			}); err != nil {
				return
			}
		}
	}
}

// describeRunning names what the machine is busy with.
func describeRunning(tool string) string {
	switch tool {
	case "run_command":
		return "still running the command"
	case "git_pull":
		return "still pulling from the remote"
	default:
		return "still working on " + tool
	}
}

func (c *Client) cancelRequest(requestID string) {
	c.runningMu.Lock()
	cancel, ok := c.running[requestID]
	c.runningMu.Unlock()
	if ok {
		c.log.Info("cancelling request", "request_id", requestID)
		cancel()
	}
}
