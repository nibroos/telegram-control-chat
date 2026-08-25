// Package session tracks what each Telegram user is currently doing, so a
// second message cannot start a second agent loop on top of the first and so
// /cancel has something concrete to stop.
package session

import (
	"context"
	"sync"
	"time"
)

// Session is one user's in-flight turn.
type Session struct {
	UserID    int64
	StartedAt time.Time
	// StatusMessageID is the Telegram message being edited with progress.
	StatusMessageID int

	cancel context.CancelFunc
}

// Cancel aborts the running turn.
func (s *Session) Cancel() {
	if s.cancel != nil {
		s.cancel()
	}
}

// Manager holds the active session per user.
type Manager struct {
	mu       sync.Mutex
	sessions map[int64]*Session
}

// NewManager creates a session manager.
func NewManager() *Manager {
	return &Manager{sessions: map[int64]*Session{}}
}

// Begin starts a turn for a user. It reports false if one is already running,
// which is how a burst of messages is kept from fanning out into parallel work
// on the same PC.
func (m *Manager) Begin(ctx context.Context, userID int64) (*Session, context.Context, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.sessions[userID]; busy {
		return nil, nil, false
	}
	turnCtx, cancel := context.WithCancel(ctx)
	s := &Session{UserID: userID, StartedAt: time.Now(), cancel: cancel}
	m.sessions[userID] = s
	return s, turnCtx, true
}

// End finishes a turn and releases the user's slot.
func (m *Manager) End(userID int64) {
	m.mu.Lock()
	s, ok := m.sessions[userID]
	delete(m.sessions, userID)
	m.mu.Unlock()
	if ok {
		s.cancel()
	}
}

// Get returns the user's active session.
func (m *Manager) Get(userID int64) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[userID]
	return s, ok
}

// Cancel stops a user's running turn, reporting whether there was one.
func (m *Manager) Cancel(userID int64) bool {
	m.mu.Lock()
	s, ok := m.sessions[userID]
	m.mu.Unlock()
	if !ok {
		return false
	}
	s.Cancel()
	return true
}

// Active returns the number of running turns.
func (m *Manager) Active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}
