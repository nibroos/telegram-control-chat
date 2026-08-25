package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "test.db"), "test-pepper-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestAuthenticateAgentAcceptsOnlyTheIssuedToken(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	token, err := security.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	record := &Agent{ID: "agent_1", Name: "DEV-PC", OS: "linux"}
	if err := store.CreateAgent(ctx, record, token); err != nil {
		t.Fatal(err)
	}

	if _, err := store.AuthenticateAgent(ctx, "agent_1", token); err != nil {
		t.Fatalf("the issued token was rejected: %v", err)
	}
	for _, attempt := range []struct{ id, token string }{
		{"agent_1", token + "x"},
		{"agent_1", ""},
		{"agent_unknown", token},
	} {
		_, err := store.AuthenticateAgent(ctx, attempt.id, attempt.token)
		if err == nil {
			t.Errorf("authentication succeeded for %+v", attempt)
			continue
		}
		var perr *protocol.Error
		if !errors.As(err, &perr) || perr.Code != protocol.ErrUnauthorized {
			t.Errorf("%+v: got %v, want UNAUTHORIZED", attempt, err)
		}
	}
}

func TestRevokedAgentCannotAuthenticate(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	token, _ := security.GenerateToken()
	if err := store.CreateAgent(ctx, &Agent{ID: "agent_1", Name: "DEV-PC"}, token); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeAgent(ctx, "agent_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthenticateAgent(ctx, "agent_1", token); err == nil {
		t.Fatal("a revoked agent authenticated")
	}
}

// Specification section 45: a pairing code is single-use and expires.
func TestPairingIsSingleUse(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	pairing := &Pairing{
		ID: "pair_1", Code: "847291", Name: "DEV-PC",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	if err := store.CreatePairing(ctx, pairing); err != nil {
		t.Fatal(err)
	}

	found, err := store.FindPendingPairingByCode(ctx, "847291")
	if err != nil {
		t.Fatalf("the pending code was not found: %v", err)
	}
	if found.ID != "pair_1" {
		t.Fatalf("found %q", found.ID)
	}

	token, _ := security.GenerateToken()
	if err := store.ApprovePairing(ctx, "pair_1", "agent_1", token); err != nil {
		t.Fatal(err)
	}
	// A second approval of the same pairing must fail.
	if err := store.ApprovePairing(ctx, "pair_1", "agent_2", token); err == nil {
		t.Fatal("the same pairing was approved twice")
	}

	gotID, gotToken, err := store.ClaimPairing(ctx, "pair_1")
	if err != nil {
		t.Fatal(err)
	}
	if gotID != "agent_1" || gotToken != token {
		t.Fatalf("claimed %q/%q", gotID, gotToken)
	}
	// The credentials must not be handed out a second time.
	if _, _, err := store.ClaimPairing(ctx, "pair_1"); err == nil {
		t.Fatal("credentials were issued twice for one pairing")
	}
	// And the code must no longer match anything pending.
	if _, err := store.FindPendingPairingByCode(ctx, "847291"); !errors.Is(err, ErrNotFound) {
		t.Fatal("a claimed pairing code is still pending")
	}
}

func TestExpiredPairingCodeIsRefused(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	if err := store.CreatePairing(ctx, &Pairing{
		ID: "pair_old", Code: "111111", Name: "OLD-PC",
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FindPendingPairingByCode(ctx, "111111"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an expired code was accepted: %v", err)
	}
	if _, _, err := store.ClaimPairing(ctx, "pair_old"); err == nil {
		t.Fatal("an expired pairing yielded credentials")
	}
}

func TestWrongPairingCodeFindsNothing(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	if err := store.CreatePairing(ctx, &Pairing{
		ID: "pair_1", Code: "847291", Name: "DEV-PC", ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"847290", "", "84729", "8472911"} {
		if _, err := store.FindPendingPairingByCode(ctx, code); !errors.Is(err, ErrNotFound) {
			t.Errorf("code %q matched", code)
		}
	}
}

func TestConversationLifecycle(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	if err := store.UpsertUser(ctx, 42, "someone"); err != nil {
		t.Fatal(err)
	}
	first, err := store.ActiveConversation(ctx, 42, "agent_1")
	if err != nil {
		t.Fatal(err)
	}
	again, err := store.ActiveConversation(ctx, 42, "agent_1")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != again.ID {
		t.Fatal("a second call created a new conversation instead of reusing the active one")
	}

	for i, text := range []string{"first", "second", "third"} {
		if err := store.AppendMessage(ctx, first.ID, "user", text,
			map[string]any{"role": "user", "content": text}); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	messages, err := store.LoadMessages(ctx, first.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 3 {
		t.Fatalf("loaded %d messages, want 3", len(messages))
	}
	// Order must be chronological, or the transcript replays scrambled.
	if string(messages[0]) == "" || !contains(string(messages[0]), "first") {
		t.Fatalf("first message is %s", messages[0])
	}
	if !contains(string(messages[2]), "third") {
		t.Fatalf("last message is %s", messages[2])
	}

	if err := store.CloseConversation(ctx, 42); err != nil {
		t.Fatal(err)
	}
	fresh, err := store.ActiveConversation(ctx, 42, "agent_1")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID == first.ID {
		t.Fatal("/clear did not start a new conversation")
	}
}

func TestLoadMessagesReturnsTheMostRecentWindow(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	conv, err := store.ActiveConversation(ctx, 7, "agent_1")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if err := store.AppendMessage(ctx, conv.ID, "user", "m",
			map[string]any{"role": "user", "content": "message-" + string(rune('0'+i))}); err != nil {
			t.Fatal(err)
		}
	}
	messages, err := store.LoadMessages(ctx, conv.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 3 {
		t.Fatalf("loaded %d, want 3", len(messages))
	}
	if !contains(string(messages[2]), "message-9") {
		t.Fatalf("the newest message is missing: %s", messages[2])
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
