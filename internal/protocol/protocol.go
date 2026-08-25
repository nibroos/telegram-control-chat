// Package protocol defines the wire format shared by the Bot Backend (server)
// and the PC Agent (client). It intentionally has no dependencies on either
// side's internals so both can be compiled and tested independently.
package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Protocol version negotiated at connection time.
const Version = "1"

// Message types carried over the WebSocket connection.
const (
	TypeHello       = "hello"        // agent -> server, first frame after upgrade
	TypeHelloAck    = "hello_ack"    // server -> agent
	TypeToolRequest = "tool_request" // server -> agent
	TypeToolResult  = "tool_result"  // agent -> server
	TypeCancel      = "cancel"       // server -> agent
	TypeProgress    = "progress"     // agent -> server, optional streaming update
	TypePing        = "ping"         // server -> agent heartbeat
	TypePong        = "pong"         // agent -> server heartbeat
)

// Error codes. This is the closed set referenced by the specification; the
// Telegram layer maps them to human readable text.
const (
	ErrUnauthorized     = "UNAUTHORIZED"
	ErrAgentOffline     = "AGENT_OFFLINE"
	ErrToolNotFound     = "TOOL_NOT_FOUND"
	ErrInvalidArgument  = "INVALID_ARGUMENT"
	ErrPermissionDenied = "PERMISSION_DENIED"
	ErrApprovalRequired = "APPROVAL_REQUIRED"
	ErrApprovalExpired  = "APPROVAL_EXPIRED"
	ErrCommandTimeout   = "COMMAND_TIMEOUT"
	ErrFileNotFound     = "FILE_NOT_FOUND"
	ErrPathNotAllowed   = "PATH_NOT_ALLOWED"
	ErrProcessNotFound  = "PROCESS_NOT_FOUND"
	ErrExecutionFailed  = "EXECUTION_FAILED"
	ErrInternal         = "INTERNAL_ERROR"
	ErrCancelled        = "CANCELLED"
)

// Envelope is the outer frame. Only Type is guaranteed to be present; the
// receiver re-unmarshals the raw bytes into the concrete message.
type Envelope struct {
	Type string `json:"type"`
}

// Hello is sent by the agent immediately after the socket is established.
type Hello struct {
	Type     string `json:"type"`
	Version  string `json:"version"`
	AgentID  string `json:"agent_id"`
	Name     string `json:"name"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Hostname string `json:"hostname"`
	AgentVer string `json:"agent_version"`
	// Tools the agent is willing to execute. The server intersects this with
	// its own catalog so an agent can never widen its own surface.
	Tools []string `json:"tools"`
	// AllowedPaths and AllowedCommands describe the agent's own sandbox. They
	// are advisory only: the server uses them to tell the model what exists,
	// never to decide what is permitted. Enforcement stays on the agent.
	AllowedPaths    []string `json:"allowed_paths,omitempty"`
	AllowedCommands []string `json:"allowed_commands,omitempty"`
}

// HelloAck confirms registration of the live connection.
type HelloAck struct {
	Type              string `json:"type"`
	Version           string `json:"version"`
	HeartbeatInterval string `json:"heartbeat_interval"`
	ServerTime        string `json:"server_time"`
}

// ToolRequest asks the agent to execute one tool.
type ToolRequest struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	// TimeoutMS is authoritative: the agent must abort past this deadline.
	TimeoutMS int64 `json:"timeout_ms"`
	// Approved marks a request that already cleared the Telegram approval
	// gate. The agent still applies its own policy on top of this.
	Approved bool `json:"approved,omitempty"`
	// ApprovalID is recorded in the agent's local audit trail.
	ApprovalID string `json:"approval_id,omitempty"`
}

// ToolResult is the agent's reply to a ToolRequest.
type ToolResult struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id"`
	Success   bool            `json:"success"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *Error          `json:"error,omitempty"`
	DurationM int64           `json:"duration_ms,omitempty"`
	// Binary carries base64 payloads (screenshots) out of band from Result so
	// the JSON body stays readable in logs.
	Binary *Binary `json:"binary,omitempty"`
}

// Binary is an out-of-band attachment produced by a tool.
type Binary struct {
	MimeType string `json:"mime_type"`
	Filename string `json:"filename"`
	DataB64  string `json:"data_b64"`
}

// Progress is an optional incremental update for long running tools.
type Progress struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Message   string `json:"message"`
	ElapsedMS int64  `json:"elapsed_ms"`
}

// Cancel aborts an in-flight request.
type Cancel struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
}

// Heartbeat is used for both ping and pong frames.
type Heartbeat struct {
	Type string `json:"type"`
	Time string `json:"time"`
}

// Error is a structured tool failure.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// Errorf builds a structured error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// NewID returns a prefixed, cryptographically random identifier such as
// "req_9f3c1a...". Every request, conversation and approval carries one so
// concurrent operations can never be correlated with the wrong response.
func NewID(prefix string) string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing is unrecoverable; fall back to a timestamp so we
		// never emit a duplicate-looking empty ID.
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b)
}
