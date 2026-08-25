// Package storage persists conversations, agents, approvals and the audit
// trail. SQLite is the MVP default; the driver is pure Go so no cgo toolchain
// is required on the machine running the bot.
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
)

// ErrNotFound is returned when a lookup misses.
var ErrNotFound = errors.New("not found")

// Store is the database handle.
type Store struct {
	db     *sql.DB
	pepper string
}

// Open connects to the database, creating the file and schema if needed.
// The URL may be "file:data/bot.db" or a bare path.
func Open(url, pepper string) (*Store, error) {
	path := strings.TrimPrefix(url, "file:")
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// SQLite tolerates a single writer; keeping the pool small avoids
	// spurious "database is locked" errors under concurrent tool calls.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping database: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db, pepper: pepper}, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

// User is an authorised Telegram user and their currently selected PC.
type User struct {
	TelegramUserID  int64
	Username        string
	SelectedAgentID string
}

// UpsertUser records first contact and refreshes the username.
func (s *Store) UpsertUser(ctx context.Context, id int64, username string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO users (telegram_user_id, username, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(telegram_user_id) DO UPDATE SET username = excluded.username, updated_at = excluded.updated_at`,
		id, username, now(), now())
	return err
}

// GetUser loads a user record.
func (s *Store) GetUser(ctx context.Context, id int64) (*User, error) {
	u := &User{TelegramUserID: id}
	var username, selected sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT username, selected_agent_id FROM users WHERE telegram_user_id = ?`, id).
		Scan(&username, &selected)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.Username = username.String
	u.SelectedAgentID = selected.String
	return u, nil
}

// SelectAgent records which PC a user is currently controlling.
func (s *Store) SelectAgent(ctx context.Context, userID int64, agentID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET selected_agent_id = ?, updated_at = ? WHERE telegram_user_id = ?`,
		agentID, now(), userID)
	return err
}

// ---------------------------------------------------------------------------
// Agents
// ---------------------------------------------------------------------------

// Agent is a paired PC.
type Agent struct {
	ID         string
	Name       string
	OS         string
	Arch       string
	Hostname   string
	Version    string
	PairedBy   int64
	CreatedAt  time.Time
	LastSeenAt time.Time
	Revoked    bool
}

// CreateAgent stores a newly paired agent with its hashed token.
func (s *Store) CreateAgent(ctx context.Context, a *Agent, token string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agents (id, name, token_hash, os, arch, hostname, version, paired_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Name, security.HashToken(s.pepper, token), a.OS, a.Arch, a.Hostname, a.Version, a.PairedBy, now())
	return err
}

// GetAgent loads one agent by ID.
func (s *Store) GetAgent(ctx context.Context, id string) (*Agent, error) {
	return s.scanAgent(s.db.QueryRowContext(ctx, agentSelect+` WHERE id = ?`, id))
}

// GetAgentByName loads one active agent by its display name, case-insensitively.
func (s *Store) GetAgentByName(ctx context.Context, name string) (*Agent, error) {
	return s.scanAgent(s.db.QueryRowContext(ctx,
		agentSelect+` WHERE revoked = 0 AND lower(name) = lower(?)`, name))
}

const agentSelect = `SELECT id, name, os, arch, hostname, version, COALESCE(paired_by, 0), created_at, COALESCE(last_seen_at, ''), revoked FROM agents`

func (s *Store) scanAgent(row *sql.Row) (*Agent, error) {
	var a Agent
	var created, lastSeen string
	var revoked int
	err := row.Scan(&a.ID, &a.Name, &a.OS, &a.Arch, &a.Hostname, &a.Version, &a.PairedBy, &created, &lastSeen, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.CreatedAt = parseTime(created)
	a.LastSeenAt = parseTime(lastSeen)
	a.Revoked = revoked != 0
	return &a, nil
}

// ListAgents returns all agents that have not been revoked.
func (s *Store) ListAgents(ctx context.Context) ([]*Agent, error) {
	rows, err := s.db.QueryContext(ctx, agentSelect+` WHERE revoked = 0 ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Agent
	for rows.Next() {
		var a Agent
		var created, lastSeen string
		var revoked int
		if err := rows.Scan(&a.ID, &a.Name, &a.OS, &a.Arch, &a.Hostname, &a.Version, &a.PairedBy, &created, &lastSeen, &revoked); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTime(created)
		a.LastSeenAt = parseTime(lastSeen)
		a.Revoked = revoked != 0
		out = append(out, &a)
	}
	return out, rows.Err()
}

// AuthenticateAgent verifies an agent's credentials. Both the unknown-agent and
// wrong-token cases return the same error so the caller cannot use the
// distinction to enumerate agent IDs.
func (s *Store) AuthenticateAgent(ctx context.Context, id, token string) (*Agent, error) {
	var hash string
	var revoked int
	err := s.db.QueryRowContext(ctx, `SELECT token_hash, revoked FROM agents WHERE id = ?`, id).
		Scan(&hash, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		// Still burn the comparison so timing does not distinguish the cases.
		security.TokenMatches(s.pepper, token, strings.Repeat("0", 64))
		return nil, protocol.Errorf(protocol.ErrUnauthorized, "invalid agent credentials")
	}
	if err != nil {
		return nil, err
	}
	if !security.TokenMatches(s.pepper, token, hash) || revoked != 0 {
		return nil, protocol.Errorf(protocol.ErrUnauthorized, "invalid agent credentials")
	}
	return s.GetAgent(ctx, id)
}

// UpdateAgentPresence refreshes the metadata reported at connection time.
func (s *Store) UpdateAgentPresence(ctx context.Context, id, osName, arch, hostname, version string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE agents SET os = ?, arch = ?, hostname = ?, version = ?, last_seen_at = ? WHERE id = ?`,
		osName, arch, hostname, version, now(), id)
	return err
}

// TouchAgent records a heartbeat.
func (s *Store) TouchAgent(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agents SET last_seen_at = ? WHERE id = ?`, now(), id)
	return err
}

// RevokeAgent disables an agent's credentials permanently.
func (s *Store) RevokeAgent(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agents SET revoked = 1 WHERE id = ?`, id)
	return err
}

// ---------------------------------------------------------------------------
// Pairing
// ---------------------------------------------------------------------------

// Pairing statuses.
const (
	PairingPending  = "pending"
	PairingApproved = "approved"
	PairingClaimed  = "claimed"
	PairingExpired  = "expired"
)

// Pairing is an in-progress agent enrolment.
type Pairing struct {
	ID        string
	Code      string
	Name      string
	OS        string
	Arch      string
	Hostname  string
	Version   string
	Status    string
	AgentID   string
	Token     string
	ExpiresAt time.Time
}

// CreatePairing registers a pending enrolment and its server-generated code.
func (s *Store) CreatePairing(ctx context.Context, p *Pairing) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO pairings (id, code, name, os, arch, hostname, version, status, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Code, p.Name, p.OS, p.Arch, p.Hostname, p.Version, PairingPending, now(),
		p.ExpiresAt.UTC().Format(time.RFC3339Nano))
	return err
}

// FindPendingPairingByCode looks up an unexpired, undecided enrolment.
func (s *Store) FindPendingPairingByCode(ctx context.Context, code string) (*Pairing, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, code, name, os, arch, hostname, version, status, expires_at
		FROM pairings WHERE status = ? ORDER BY created_at DESC`, PairingPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// The scan is a linear walk with a constant-time comparison rather than a
	// SQL equality match, so the query itself cannot leak which codes exist.
	var match *Pairing
	for rows.Next() {
		var p Pairing
		var expires string
		if err := rows.Scan(&p.ID, &p.Code, &p.Name, &p.OS, &p.Arch, &p.Hostname, &p.Version, &p.Status, &expires); err != nil {
			return nil, err
		}
		p.ExpiresAt = parseTime(expires)
		if security.CodeMatches(p.Code, code) && time.Now().Before(p.ExpiresAt) && match == nil {
			cp := p
			match = &cp
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if match == nil {
		return nil, ErrNotFound
	}
	return match, nil
}

// ApprovePairing marks an enrolment approved and stores the issued credentials
// for the agent to collect exactly once.
func (s *Store) ApprovePairing(ctx context.Context, pairingID, agentID, token string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE pairings SET status = ?, agent_id = ?, token = ? WHERE id = ? AND status = ?`,
		PairingApproved, agentID, token, pairingID, PairingPending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClaimPairing hands the issued credentials to the agent and clears them from
// the table, making the pairing single-use.
func (s *Store) ClaimPairing(ctx context.Context, pairingID string) (agentID, token string, err error) {
	var status string
	var agentIDN, tokenN sql.NullString
	var expires string
	err = s.db.QueryRowContext(ctx,
		`SELECT status, agent_id, token, expires_at FROM pairings WHERE id = ?`, pairingID).
		Scan(&status, &agentIDN, &tokenN, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	switch status {
	case PairingPending:
		if time.Now().After(parseTime(expires)) {
			_, _ = s.db.ExecContext(ctx, `UPDATE pairings SET status = ? WHERE id = ?`, PairingExpired, pairingID)
			return "", "", protocol.Errorf(protocol.ErrApprovalExpired, "pairing code expired")
		}
		return "", "", nil // still waiting for the user
	case PairingApproved:
		_, err = s.db.ExecContext(ctx,
			`UPDATE pairings SET status = ?, token = NULL WHERE id = ?`, PairingClaimed, pairingID)
		if err != nil {
			return "", "", err
		}
		return agentIDN.String, tokenN.String, nil
	default:
		return "", "", protocol.Errorf(protocol.ErrUnauthorized, "pairing is no longer valid")
	}
}

// ExpirePairings marks stale enrolments expired.
func (s *Store) ExpirePairings(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE pairings SET status = ?, token = NULL WHERE status = ? AND expires_at < ?`,
		PairingExpired, PairingPending, now())
	return err
}

// ---------------------------------------------------------------------------
// Conversations and messages
// ---------------------------------------------------------------------------

// Conversation groups a user's messages with one PC.
type Conversation struct {
	ID      string
	UserID  int64
	AgentID string
}

// ActiveConversation returns the user's current conversation, creating one if
// necessary.
func (s *Store) ActiveConversation(ctx context.Context, userID int64, agentID string) (*Conversation, error) {
	var id string
	var storedAgent sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT id, agent_id FROM conversations WHERE telegram_user_id = ? AND active = 1 ORDER BY created_at DESC LIMIT 1`,
		userID).Scan(&id, &storedAgent)
	if err == nil {
		if storedAgent.String != agentID {
			// The user switched PCs; the transcript follows them.
			_, _ = s.db.ExecContext(ctx, `UPDATE conversations SET agent_id = ?, updated_at = ? WHERE id = ?`,
				agentID, now(), id)
		}
		return &Conversation{ID: id, UserID: userID, AgentID: agentID}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	conv := &Conversation{ID: protocol.NewID("conv"), UserID: userID, AgentID: agentID}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO conversations (id, telegram_user_id, agent_id, active, created_at, updated_at) VALUES (?, ?, ?, 1, ?, ?)`,
		conv.ID, userID, agentID, now(), now())
	if err != nil {
		return nil, err
	}
	return conv, nil
}

// CloseConversation deactivates the user's current conversation so the next
// message starts a fresh transcript. History is retained for auditing.
func (s *Store) CloseConversation(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE conversations SET active = 0, updated_at = ? WHERE telegram_user_id = ? AND active = 1`,
		now(), userID)
	return err
}

// AppendMessage stores one message. payload is the full provider-shaped message
// so history can be replayed to the model without lossy reconstruction.
func (s *Store) AppendMessage(ctx context.Context, convID, role, content string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var seq int64
	_ = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE conversation_id = ?`, convID).Scan(&seq)
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO messages (id, conversation_id, seq, role, content, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		protocol.NewID("msg"), convID, seq, role, content, string(raw), now())
	if err == nil {
		_, _ = s.db.ExecContext(ctx, `UPDATE conversations SET updated_at = ? WHERE id = ?`, now(), convID)
	}
	return err
}

// LoadMessages returns the last `limit` messages of a conversation in
// chronological order, as raw payloads.
func (s *Store) LoadMessages(ctx context.Context, convID string, limit int) ([]json.RawMessage, error) {
	if limit <= 0 {
		limit = 40
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT payload FROM (SELECT payload, seq FROM messages WHERE conversation_id = ? ORDER BY seq DESC LIMIT ?) ORDER BY seq ASC`,
		convID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []json.RawMessage
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(payload))
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Tool calls
// ---------------------------------------------------------------------------

// ToolCallRecord is one attempted tool execution.
type ToolCallRecord struct {
	ID             string
	ConversationID string
	AgentID        string
	Tool           string
	Arguments      string
	Result         string
	Status         string
	ErrorCode      string
	DurationMS     int64
}

// RecordToolCall persists a tool execution outcome.
func (s *Store) RecordToolCall(ctx context.Context, r *ToolCallRecord) error {
	if r.ID == "" {
		r.ID = protocol.NewID("tool")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO tool_calls (id, conversation_id, agent_id, tool, arguments, result, status, error_code, duration_ms, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ConversationID, r.AgentID, r.Tool, r.Arguments, r.Result, r.Status, r.ErrorCode, r.DurationMS, now())
	return err
}

// ---------------------------------------------------------------------------
// Approvals (implements security.Sink)
// ---------------------------------------------------------------------------

// SaveApproval persists a newly created approval request.
func (s *Store) SaveApproval(ctx context.Context, a *security.Approval) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO approvals (id, conversation_id, telegram_user_id, agent_id, tool, arguments, permission, reason, fingerprint, status, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.ConversationID, a.UserID, a.AgentID, a.Tool, string(a.Arguments),
		a.Permission.String(), a.Reason, a.Fingerprint, a.Status,
		a.CreatedAt.UTC().Format(time.RFC3339Nano), a.ExpiresAt.UTC().Format(time.RFC3339Nano))
	return err
}

// UpdateApprovalStatus records a lifecycle transition.
func (s *Store) UpdateApprovalStatus(ctx context.Context, id, status string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE approvals SET status = ?, decided_at = ? WHERE id = ?`, status, now(), id)
	return err
}

// ---------------------------------------------------------------------------
// Audit log
// ---------------------------------------------------------------------------

// AuditRecord is one line of the audit trail.
type AuditRecord struct {
	Timestamp        time.Time
	TelegramUserID   int64
	AgentID          string
	ConversationID   string
	RequestID        string
	Event            string
	Tool             string
	Arguments        string
	ApprovalRequired bool
	ApprovalID       string
	Status           string
	ErrorCode        string
	DurationMS       int64
}

// WriteAudit appends to the audit table.
func (s *Store) WriteAudit(ctx context.Context, r *AuditRecord) error {
	ts := r.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	required := 0
	if r.ApprovalRequired {
		required = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_logs (id, timestamp, telegram_user_id, agent_id, conversation_id, request_id, event, tool, arguments, approval_required, approval_id, status, error_code, duration_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		protocol.NewID("audit"), ts.UTC().Format(time.RFC3339Nano), r.TelegramUserID, r.AgentID,
		r.ConversationID, r.RequestID, r.Event, r.Tool, r.Arguments, required, r.ApprovalID,
		r.Status, r.ErrorCode, r.DurationMS)
	return err
}
