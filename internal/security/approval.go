package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
)

// Approval statuses (specification section 20).
const (
	StatusPending   = "pending"
	StatusApproved  = "approved"
	StatusRejected  = "rejected"
	StatusExpired   = "expired"
	StatusCancelled = "cancelled"
	StatusExecuted  = "executed"
	StatusFailed    = "failed"
)

// Errors returned when a callback cannot be honoured.
var (
	ErrApprovalNotFound = errors.New("approval not found")
	ErrApprovalSettled  = errors.New("approval has already been decided")
	ErrNotOwner         = errors.New("approval belongs to a different user")
)

// Approval is one pending request for human confirmation.
type Approval struct {
	ID             string
	ConversationID string
	UserID         int64
	AgentID        string
	Tool           string
	Arguments      json.RawMessage
	Permission     catalog.Permission
	// Reason is the plain-language description of what will happen, shown in
	// the Telegram prompt.
	Reason string
	// Fingerprint binds the approval to this exact tool and these exact
	// arguments so a decision can never be replayed against a different call.
	Fingerprint string
	// JobNumber is set when the approval starts a background job, so the
	// prompt can name it and several concurrent prompts stay distinguishable.
	JobNumber int64
	Status    string
	CreatedAt time.Time
	ExpiresAt time.Time

	decided chan Decision
	once    sync.Once
}

// Decision is the outcome delivered to the waiting agent loop.
type Decision struct {
	Status string
	// DecidedBy is the Telegram user who pressed the button.
	DecidedBy int64
}

// Approved reports whether the tool call may proceed.
func (d Decision) Approved() bool { return d.Status == StatusApproved }

// Sink persists approval lifecycle events. The store implements it; tests pass
// nil, which disables persistence.
type Sink interface {
	SaveApproval(ctx context.Context, a *Approval) error
	UpdateApprovalStatus(ctx context.Context, id, status string) error
}

// ApprovalManager tracks pending approvals and wakes the agent loop when the
// user decides. Pending approvals live in memory only: if the bot restarts, an
// in-flight approval is simply gone, which fails closed.
type ApprovalManager struct {
	mu      sync.Mutex
	pending map[string]*Approval
	ttl     time.Duration
	sink    Sink
	now     func() time.Time

	// settled is called whenever an approval reaches a terminal state. It
	// exists for approvals nobody is waiting on: a background job's prompt is
	// answered long after the turn that raised it has ended.
	settled func(a *Approval, d Decision)
}

// NewApprovalManager creates a manager whose approvals expire after ttl.
func NewApprovalManager(ttl time.Duration, sink Sink) *ApprovalManager {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &ApprovalManager{
		pending: map[string]*Approval{},
		ttl:     ttl,
		sink:    sink,
		now:     time.Now,
	}
}

// OnSettled registers the callback invoked when any approval is decided,
// expires or is cancelled. It runs on its own goroutine.
func (m *ApprovalManager) OnSettled(fn func(a *Approval, d Decision)) {
	m.mu.Lock()
	m.settled = fn
	m.mu.Unlock()
}

// Sweep expires approvals whose deadline has passed.
//
// Wait starts a timer for approvals a turn is blocked on, but an approval that
// gates a background job has no waiter, so its expiry has to be driven from
// outside. Call this periodically.
func (m *ApprovalManager) Sweep(ctx context.Context) int {
	now := m.now()
	m.mu.Lock()
	var overdue []string
	for id, a := range m.pending {
		if now.After(a.ExpiresAt) {
			overdue = append(overdue, id)
		}
	}
	m.mu.Unlock()

	for _, id := range overdue {
		m.settle(ctx, id, StatusExpired, 0)
	}
	return len(overdue)
}

// TTL returns the configured approval lifetime.
func (m *ApprovalManager) TTL() time.Duration { return m.ttl }

// Fingerprint derives the binding between an approval and the exact call it
// authorises.
func Fingerprint(tool string, args json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(tool))
	h.Write([]byte{0})
	h.Write(canonicalJSON(args))
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalJSON re-marshals arguments so that key order and insignificant
// whitespace cannot produce two different fingerprints for the same call.
func canonicalJSON(raw json.RawMessage) []byte {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	out, err := json.Marshal(v) // encoding/json sorts map keys
	if err != nil {
		return raw
	}
	return out
}

// Create registers a pending approval and returns it. The caller sends the
// Telegram prompt and then calls Wait.
func (m *ApprovalManager) Create(ctx context.Context, req *Approval) *Approval {
	now := m.now()
	req.ID = protocol.NewID("approval")
	req.Status = StatusPending
	req.CreatedAt = now
	req.ExpiresAt = now.Add(m.ttl)
	req.Fingerprint = Fingerprint(req.Tool, req.Arguments)
	req.decided = make(chan Decision, 1)

	m.mu.Lock()
	m.pending[req.ID] = req
	m.mu.Unlock()

	if m.sink != nil {
		_ = m.sink.SaveApproval(ctx, req)
	}
	return req
}

// Wait blocks until the user decides, the approval expires, or the surrounding
// context is cancelled (for example by /cancel). Every path removes the
// approval from the pending set, so an ID is strictly single-use.
func (m *ApprovalManager) Wait(ctx context.Context, a *Approval) Decision {
	timer := time.NewTimer(time.Until(a.ExpiresAt))
	defer timer.Stop()

	select {
	case d := <-a.decided:
		return d
	case <-timer.C:
		return m.settle(ctx, a.ID, StatusExpired, 0)
	case <-ctx.Done():
		return m.settle(ctx, a.ID, StatusCancelled, 0)
	}
}

// Decide records the user's choice. It is called from the Telegram callback
// handler and is safe to call concurrently with Wait.
func (m *ApprovalManager) Decide(ctx context.Context, id string, userID int64, approve bool) (*Approval, error) {
	m.mu.Lock()
	a, ok := m.pending[id]
	m.mu.Unlock()
	if !ok {
		return nil, ErrApprovalNotFound
	}
	// Only the user the prompt was addressed to may answer it. Without this,
	// any authorised user could approve another's pending action.
	if a.UserID != userID {
		return nil, ErrNotOwner
	}
	if m.now().After(a.ExpiresAt) {
		m.settle(ctx, id, StatusExpired, 0)
		return a, ErrApprovalSettled
	}
	status := StatusRejected
	if approve {
		status = StatusApproved
	}
	if d := m.settle(ctx, id, status, userID); d.Status != status {
		return a, ErrApprovalSettled
	}
	return a, nil
}

// Cancel abandons a pending approval, used by /cancel.
func (m *ApprovalManager) Cancel(ctx context.Context, id string, userID int64) error {
	m.mu.Lock()
	a, ok := m.pending[id]
	m.mu.Unlock()
	if !ok {
		return ErrApprovalNotFound
	}
	if a.UserID != userID {
		return ErrNotOwner
	}
	m.settle(ctx, id, StatusCancelled, userID)
	return nil
}

// CancelAllForUser abandons every approval owned by a user.
func (m *ApprovalManager) CancelAllForUser(ctx context.Context, userID int64) int {
	m.mu.Lock()
	var ids []string
	for id, a := range m.pending {
		if a.UserID == userID {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.settle(ctx, id, StatusCancelled, userID)
	}
	return len(ids)
}

// PendingForUser returns the user's outstanding approvals.
func (m *ApprovalManager) PendingForUser(userID int64) []*Approval {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Approval
	for _, a := range m.pending {
		if a.UserID == userID {
			out = append(out, a)
		}
	}
	return out
}

// settle removes the approval and delivers the decision exactly once. The
// returned decision reflects what actually happened, which may differ from the
// requested status if another goroutine settled it first.
func (m *ApprovalManager) settle(ctx context.Context, id, status string, userID int64) Decision {
	m.mu.Lock()
	a, ok := m.pending[id]
	if ok {
		delete(m.pending, id)
	}
	m.mu.Unlock()
	if !ok {
		return Decision{Status: StatusExpired}
	}

	d := Decision{Status: status, DecidedBy: userID}
	a.once.Do(func() {
		a.Status = status
		// Buffered by one, so this never blocks even when nothing is waiting.
		a.decided <- d
		close(a.decided)
		if m.sink != nil {
			_ = m.sink.UpdateApprovalStatus(ctx, id, status)
		}
		m.mu.Lock()
		hook := m.settled
		m.mu.Unlock()
		if hook != nil {
			go hook(a, d)
		}
	})
	return d
}

// RecordOutcome persists the terminal state of an approved call.
func (m *ApprovalManager) RecordOutcome(ctx context.Context, id string, ok bool) {
	if m.sink == nil {
		return
	}
	status := StatusFailed
	if ok {
		status = StatusExecuted
	}
	_ = m.sink.UpdateApprovalStatus(ctx, id, status)
}
