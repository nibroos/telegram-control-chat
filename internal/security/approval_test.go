package security

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"telegram-pc-ai/internal/catalog"
)

func newApproval(m *ApprovalManager, userID int64, tool, args string) *Approval {
	return m.Create(context.Background(), &Approval{
		ConversationID: "conv_test",
		UserID:         userID,
		AgentID:        "agent_test",
		Tool:           tool,
		Arguments:      json.RawMessage(args),
		Permission:     catalog.PermApproval,
		Reason:         "test",
	})
}

func TestApprovalApprovedPathReleasesWaiter(t *testing.T) {
	m := NewApprovalManager(time.Minute, nil)
	a := newApproval(m, 1, "write_file", `{"path":"/x"}`)

	go func() {
		if _, err := m.Decide(context.Background(), a.ID, 1, true); err != nil {
			t.Errorf("Decide returned %v", err)
		}
	}()

	d := m.Wait(context.Background(), a)
	if !d.Approved() {
		t.Fatalf("decision = %q, want approved", d.Status)
	}
}

func TestApprovalRejectionIsReported(t *testing.T) {
	m := NewApprovalManager(time.Minute, nil)
	a := newApproval(m, 1, "delete_file", `{"path":"/x"}`)

	go func() { _, _ = m.Decide(context.Background(), a.ID, 1, false) }()

	if d := m.Wait(context.Background(), a); d.Approved() {
		t.Fatal("a rejected approval reported as approved")
	}
}

func TestApprovalExpires(t *testing.T) {
	m := NewApprovalManager(30*time.Millisecond, nil)
	a := newApproval(m, 1, "run_command", `{"command":"go test"}`)

	d := m.Wait(context.Background(), a)
	if d.Status != StatusExpired {
		t.Fatalf("status = %q, want expired", d.Status)
	}
	// An expired approval must be gone, so a late button press cannot revive it.
	if _, err := m.Decide(context.Background(), a.ID, 1, true); err == nil {
		t.Fatal("an expired approval was still decidable")
	}
}

// Specification section 20: an approval is single-use. A second press, or a
// press after the decision, must not authorise anything.
func TestApprovalCannotBeDecidedTwice(t *testing.T) {
	m := NewApprovalManager(time.Minute, nil)
	a := newApproval(m, 1, "write_file", `{"path":"/x"}`)

	if _, err := m.Decide(context.Background(), a.ID, 1, true); err != nil {
		t.Fatalf("first decision failed: %v", err)
	}
	if _, err := m.Decide(context.Background(), a.ID, 1, true); err == nil {
		t.Fatal("the same approval was decided twice")
	}
	if d := m.Wait(context.Background(), a); !d.Approved() {
		t.Fatalf("the waiter saw %q, want the first decision", d.Status)
	}
}

func TestApprovalRejectsForeignUser(t *testing.T) {
	m := NewApprovalManager(time.Minute, nil)
	a := newApproval(m, 1, "write_file", `{"path":"/x"}`)

	if _, err := m.Decide(context.Background(), a.ID, 999, true); err != ErrNotOwner {
		t.Fatalf("got %v, want ErrNotOwner: another user approved someone else's action", err)
	}
	// The approval must still be pending for its rightful owner.
	if len(m.PendingForUser(1)) != 1 {
		t.Fatal("the approval was consumed by the failed attempt")
	}
}

func TestApprovalCancelledByContext(t *testing.T) {
	m := NewApprovalManager(time.Minute, nil)
	a := newApproval(m, 1, "run_command", `{"command":"go test"}`)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	if d := m.Wait(ctx, a); d.Status != StatusCancelled {
		t.Fatalf("status = %q, want cancelled", d.Status)
	}
}

func TestCancelAllForUserLeavesOtherUsersAlone(t *testing.T) {
	m := NewApprovalManager(time.Minute, nil)
	newApproval(m, 1, "write_file", `{"path":"/a"}`)
	newApproval(m, 1, "write_file", `{"path":"/b"}`)
	newApproval(m, 2, "write_file", `{"path":"/c"}`)

	if n := m.CancelAllForUser(context.Background(), 1); n != 2 {
		t.Fatalf("cancelled %d, want 2", n)
	}
	if len(m.PendingForUser(2)) != 1 {
		t.Fatal("another user's approval was cancelled")
	}
}

// The fingerprint is what stops a decision being replayed against a different
// call: same tool and same arguments, or it is a different approval.
func TestFingerprintBindsToolAndArguments(t *testing.T) {
	base := Fingerprint("run_command", json.RawMessage(`{"command":"go test","working_directory":"/p"}`))

	sameReordered := Fingerprint("run_command", json.RawMessage(`{"working_directory":"/p","command":"go test"}`))
	if base != sameReordered {
		t.Fatal("key order changed the fingerprint")
	}
	if base == Fingerprint("run_command", json.RawMessage(`{"command":"rm -rf /","working_directory":"/p"}`)) {
		t.Fatal("a different command produced the same fingerprint")
	}
	if base == Fingerprint("delete_file", json.RawMessage(`{"command":"go test","working_directory":"/p"}`)) {
		t.Fatal("a different tool produced the same fingerprint")
	}
}
