package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"telegram-pc-ai/internal/agent"
	"telegram-pc-ai/internal/ai"
	"telegram-pc-ai/internal/audit"
	"telegram-pc-ai/internal/config"
	"telegram-pc-ai/internal/jobs"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/session"
	"telegram-pc-ai/internal/storage"
	"telegram-pc-ai/internal/telemetry"
)

// Bot is the Telegram front end.
type Bot struct {
	cfg      *config.Bot
	api      *Client
	auth     *security.Authorizer
	limiter  *security.RateLimiter
	pairing  *security.AttemptLimiter
	approval *security.ApprovalManager
	perms    *security.Permissions
	hub      *agent.Hub
	store    *storage.Store
	orch     *ai.Orchestrator
	sessions *session.Manager
	audit    *audit.Logger
	tracer   *telemetry.Tracer
	jobs     *jobs.Manager
	// worker cancels a job that is currently running in this process.
	worker interface{ Cancel(string) error }
	log    *slog.Logger

	me *User

	// prompts maps an approval ID to the message showing its buttons, so the
	// prompt can be retired once the user has answered.
	promptMu sync.Mutex
	prompts  map[string]promptRef

	// chats remembers where to reach each user for unsolicited messages such as
	// a pairing request.
	chatMu sync.Mutex
	chats  map[int64]int64

	// inboxes serialise each user's turns without discarding what they typed.
	inboxMu sync.Mutex
	inboxes map[int64]chan turnRequest
	rootCtx context.Context
}

type promptRef struct {
	ChatID    int64
	MessageID int
}

// Options assembles the bot's dependencies.
type Options struct {
	Config    *config.Bot
	Auth      *security.Authorizer
	Approvals *security.ApprovalManager
	Perms     *security.Permissions
	Hub       *agent.Hub
	Store     *storage.Store
	Orch      *ai.Orchestrator
	Audit     *audit.Logger
	Tracer    *telemetry.Tracer
	Jobs      *jobs.Manager
	Worker    interface{ Cancel(string) error }
	Logger    *slog.Logger
}

// New creates the Telegram bot.
func New(opts Options) *Bot {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Bot{
		cfg:      opts.Config,
		api:      NewClient(opts.Config.Telegram.Token),
		auth:     opts.Auth,
		limiter:  security.NewRateLimiter(opts.Config.Security.RateLimitPerMinute),
		pairing:  security.NewAttemptLimiter(opts.Config.Security.PairingMaxAttempts, 15*time.Minute),
		approval: opts.Approvals,
		perms:    opts.Perms,
		hub:      opts.Hub,
		store:    opts.Store,
		orch:     opts.Orch,
		sessions: session.NewManager(),
		audit:    opts.Audit,
		tracer:   opts.Tracer,
		jobs:     opts.Jobs,
		worker:   opts.Worker,
		log:      opts.Logger,
		prompts:  map[string]promptRef{},
		chats:    map[int64]int64{},
		inboxes:  map[int64]chan turnRequest{},
	}
}

// SetWorker supplies the worker used to abort a running job. It is set after
// construction because the worker needs the bot as its notifier.
func (b *Bot) SetWorker(w interface{ Cancel(string) error }) { b.worker = w }

// Run starts long polling and blocks until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) error {
	b.setRootContext(ctx)

	me, err := b.api.GetMe(ctx)
	if err != nil {
		return err
	}
	b.me = me
	b.log.Info("telegram bot ready", "username", me.Username, "authorised_users", b.auth.Count())

	// Long polling and a webhook are mutually exclusive; clear any stale one.
	if err := b.api.DeleteWebhook(ctx); err != nil {
		b.log.Warn("could not clear webhook", "error", err)
	}

	offset := 0
	failures := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		updates, err := b.api.GetUpdates(ctx, offset, b.cfg.Telegram.PollTimeout.D())
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			failures++
			// Back off so a Telegram outage does not become a tight retry loop.
			delay := time.Duration(min(failures, 6)) * 5 * time.Second
			b.log.Warn("getUpdates failed", "error", err, "retry_in", delay)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
			continue
		}
		failures = 0
		for _, update := range updates {
			if update.UpdateID >= offset {
				offset = update.UpdateID + 1
			}
			// Each update is handled on its own goroutine so a long-running
			// turn does not stall the poll loop; per-user serialisation is the
			// session manager's job.
			go b.handleUpdate(context.WithoutCancel(ctx), update)
		}
	}
}

// handleUpdate authenticates and dispatches one update.
func (b *Bot) handleUpdate(ctx context.Context, update Update) {
	defer func() {
		if r := recover(); r != nil {
			// Without the stack this is nearly undiagnosable after the fact:
			// the panic value alone says "nil pointer" and nothing about where.
			b.log.Error("panic while handling update",
				"update_id", update.UpdateID, "panic", r,
				"stack", string(debug.Stack()))
			// A panic is the one failure the user never sees an explanation
			// for, so it must always reach APM.
			b.tracer.CaptureError(ctx, fmt.Errorf("panic handling update: %v", r), map[string]string{
				"stage": "handle_update",
			})
		}
	}()

	switch {
	case update.CallbackQuery != nil:
		b.handleCallback(ctx, update.CallbackQuery)
	case update.Message != nil:
		b.handleMessage(ctx, update.Message)
	}
}

// authorise is the single gate every interaction passes through.
func (b *Bot) authorise(ctx context.Context, user *User, chatID int64) bool {
	if user == nil || user.IsBot {
		return false
	}
	if !b.auth.IsAuthorized(user.ID) {
		b.log.Warn("unauthorised access attempt", "user_id", user.ID, "username", user.Username)
		b.audit.Record(ctx, audit.Event{
			UserID: user.ID, Event: "unauthorised_access", Status: "denied",
		})
		// A single generic word: an unauthorised user learns nothing about the
		// machine, the bot's configuration or who is allowed to use it.
		if chatID != 0 {
			_, _ = b.api.SendMessage(ctx, chatID, "Unauthorized.", nil)
		}
		return false
	}
	return true
}

func (b *Bot) handleMessage(ctx context.Context, msg *Message) {
	if msg.Chat == nil {
		return
	}
	chatID := msg.Chat.ID
	if !b.authorise(ctx, msg.From, chatID) {
		return
	}
	b.rememberChat(msg.From.ID, chatID)

	if allowed, wait := b.limiter.Allow(msg.From.ID); !allowed {
		b.reply(ctx, chatID, "You are sending messages faster than the bot will process them. Try again in "+
			humanDuration(int(wait.Seconds())+1)+".")
		return
	}
	if err := b.store.UpsertUser(ctx, msg.From.ID, msg.From.Username); err != nil {
		b.log.Warn("cannot record user", "error", err)
	}

	text := strings.TrimSpace(msg.Text)
	if text == "" {
		b.reply(ctx, chatID, "I can only work with text messages.")
		return
	}
	if strings.HasPrefix(text, "/") {
		b.handleCommand(ctx, msg, text)
		return
	}
	b.submitTurn(ctx, turnRequest{
		chatID: chatID, userID: msg.From.ID, text: text, queuedAt: time.Now(),
	})
}

// reply sends a plain-text message, logging rather than propagating failures:
// a Telegram hiccup should not abort the work that produced the message.
func (b *Bot) reply(ctx context.Context, chatID int64, text string) {
	if _, err := b.api.SendMessage(ctx, chatID, text, nil); err != nil {
		b.log.Warn("cannot send message", "chat_id", chatID, "error", err)
	}
}

// replyHTML sends a message the bot composed itself, with HTML formatting.
func (b *Bot) replyHTML(ctx context.Context, chatID int64, text string) {
	if _, err := b.api.SendMessage(ctx, chatID, text, &SendOptions{ParseMode: "HTML"}); err != nil {
		b.log.Warn("cannot send message", "chat_id", chatID, "error", err)
		// Fall back to plain text so the user still gets the content if the
		// markup was the problem.
		b.reply(ctx, chatID, stripTags(text))
	}
}

// sendAnswer delivers assistant output, chunking it or sending it as a file
// when it is too long for a Telegram message.
func (b *Bot) sendAnswer(ctx context.Context, chatID int64, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	limit := b.cfg.Telegram.MaxMessageChars
	if TooLongForMessage(text, limit) {
		head := truncateRunes(text, limit)
		b.reply(ctx, chatID, head+"\n\n[Output is too long for a message. The full text is attached.]")
		if err := b.api.SendDocument(ctx, chatID, "response.txt", []byte(text), ""); err != nil {
			b.log.Warn("cannot send document", "error", err)
		}
		return
	}
	for _, chunk := range Chunk(text, limit) {
		b.reply(ctx, chatID, chunk)
	}
}

func (b *Bot) rememberChat(userID, chatID int64) {
	b.chatMu.Lock()
	b.chats[userID] = chatID
	b.chatMu.Unlock()
}

// chatFor returns where to reach a user. For a private chat, which is the
// intended deployment, the chat ID equals the user ID, so a user who has
// spoken to the bot at least once is always reachable.
func (b *Bot) chatFor(userID int64) int64 {
	b.chatMu.Lock()
	defer b.chatMu.Unlock()
	if id, ok := b.chats[userID]; ok {
		return id
	}
	return userID
}

// stripTags removes HTML markup for the plain-text fallback path.
func stripTags(s string) string {
	var out strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '<':
			depth++
		case r == '>' && depth > 0:
			depth--
		case depth == 0:
			out.WriteRune(r)
		}
	}
	r := strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">")
	return r.Replace(out.String())
}

// errAgentUnavailable signals that no usable PC is selected.
var errAgentUnavailable = errors.New("no PC available")
