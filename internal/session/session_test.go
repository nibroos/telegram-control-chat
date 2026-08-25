package session

import (
	"context"
	"testing"
)

// One turn per user: a burst of messages must not fan out into parallel work on
// the same machine.
func TestBeginIsExclusivePerUser(t *testing.T) {
	m := NewManager()

	if _, _, ok := m.Begin(context.Background(), 1); !ok {
		t.Fatal("the first turn was refused")
	}
	if _, _, ok := m.Begin(context.Background(), 1); ok {
		t.Fatal("a second turn started while the first was running")
	}
	if _, _, ok := m.Begin(context.Background(), 2); !ok {
		t.Fatal("one user's turn blocked another user")
	}
	if m.Active() != 2 {
		t.Fatalf("active = %d, want 2", m.Active())
	}
}

func TestEndReleasesTheSlotAndCancelsTheContext(t *testing.T) {
	m := NewManager()

	_, ctx, _ := m.Begin(context.Background(), 1)
	m.End(1)

	if ctx.Err() == nil {
		t.Fatal("ending the turn did not cancel its context")
	}
	if _, _, ok := m.Begin(context.Background(), 1); !ok {
		t.Fatal("the slot was not released")
	}
}

func TestCancelStopsARunningTurn(t *testing.T) {
	m := NewManager()

	if m.Cancel(1) {
		t.Fatal("cancelling an idle user reported success")
	}
	_, ctx, _ := m.Begin(context.Background(), 1)
	if !m.Cancel(1) {
		t.Fatal("cancelling a running turn reported failure")
	}
	if ctx.Err() == nil {
		t.Fatal("the turn's context was not cancelled")
	}
}

func TestGetReturnsTheActiveSession(t *testing.T) {
	m := NewManager()

	if _, ok := m.Get(1); ok {
		t.Fatal("an idle user has a session")
	}
	sess, _, _ := m.Begin(context.Background(), 1)
	sess.StatusMessageID = 99

	got, ok := m.Get(1)
	if !ok || got.StatusMessageID != 99 {
		t.Fatalf("got %+v, ok = %v", got, ok)
	}
}
