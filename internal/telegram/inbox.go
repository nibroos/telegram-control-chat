package telegram

import (
	"context"
	"fmt"
	"time"
)

// Turns are serialised per user, because a conversation is one linear
// transcript: two turns appending to it at once would interleave an assistant's
// tool calls with another turn's messages, which gateways reject outright.
//
// Serialised does not have to mean "lost", though. Each user gets a small
// mailbox, and a message that arrives mid-turn waits its place instead of being
// thrown away with an apology.
type turnRequest struct {
	chatID   int64
	userID   int64
	text     string
	queuedAt time.Time
}

const (
	// defaultQueueDepth is how many messages may wait behind the running turn.
	defaultQueueDepth = 4
	// defaultQueueTTL drops a message that waited too long. A request typed ten
	// minutes ago firing without warning is worse than never running it.
	defaultQueueTTL = 10 * time.Minute
)

// submitTurn queues a message for the user's serial worker, starting one if
// this is their first message. It reports whether the message was accepted.
func (b *Bot) submitTurn(ctx context.Context, req turnRequest) bool {
	b.inboxMu.Lock()
	inbox, ok := b.inboxes[req.userID]
	if !ok {
		inbox = make(chan turnRequest, defaultQueueDepth)
		b.inboxes[req.userID] = inbox
		go b.serveInbox(req.userID, inbox)
	}
	b.inboxMu.Unlock()

	// Whether the user has to wait is decided before enqueueing, so the reply
	// describes the state they are actually in.
	_, busy := b.sessions.Get(req.userID)

	select {
	case inbox <- req:
	default:
		b.replyHTML(ctx, req.chatID, fmt.Sprintf(
			"I already have %d messages waiting behind the one I'm working on.\n\n"+
				"Send %s to clear them, or wait for one to finish.",
			defaultQueueDepth, code("/cancel")))
		return false
	}

	if waiting := len(inbox); busy || waiting > 1 {
		b.replyHTML(ctx, req.chatID, fmt.Sprintf(
			"📥 Queued — I'll get to this next (%d waiting). Send %s to stop what I'm doing now.",
			waiting, code("/cancel")))
	}
	return true
}

// serveInbox runs one user's turns, strictly one at a time.
func (b *Bot) serveInbox(userID int64, inbox chan turnRequest) {
	for req := range inbox {
		root := b.rootContext()
		if root.Err() != nil {
			return
		}
		if age := time.Since(req.queuedAt); age > defaultQueueTTL {
			b.replyHTML(root, req.chatID, fmt.Sprintf(
				"⏳ Skipped a message that waited %s without running:\n\n%s\n\nSend it again if you still want it.",
				humanDuration(int(age.Seconds())), escapeHTML(truncateRunes(req.text, 200))))
			continue
		}
		b.handleConversation(root, req)
	}
}

// drainInbox discards a user's queued messages, telling them what was dropped.
func (b *Bot) drainInbox(_ context.Context, userID, _ int64) int {
	b.inboxMu.Lock()
	inbox, ok := b.inboxes[userID]
	b.inboxMu.Unlock()
	if !ok {
		return 0
	}
	dropped := 0
	for {
		select {
		case <-inbox:
			dropped++
		default:
			return dropped
		}
	}
}

// rootContext returns the long-lived context the inbox workers run under. It
// outlives any single Telegram update, since a queued turn may start long after
// the update that carried it was handled.
func (b *Bot) rootContext() context.Context {
	b.inboxMu.Lock()
	defer b.inboxMu.Unlock()
	if b.rootCtx == nil {
		return context.Background()
	}
	return b.rootCtx
}

// setRootContext is called once when polling starts.
func (b *Bot) setRootContext(ctx context.Context) {
	b.inboxMu.Lock()
	b.rootCtx = ctx
	b.inboxMu.Unlock()
}
