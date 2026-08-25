package telegram

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/security"
	"telegram-pc-ai/internal/session"
)

// progressInterval is how often the status message is refreshed while a tool
// runs. Telegram rate-limits edits, so this stays comfortably slow.
const progressInterval = 4 * time.Second

// turnUI is the Telegram implementation of ai.UI for one turn.
//
// A long operation must not look like a hung bot, so a single status message is
// edited in place with the current step and the elapsed time rather than a new
// message being sent for each step (specification section 27).
type turnUI struct {
	bot     *Bot
	chatID  int64
	userID  int64
	session *session.Session
	started time.Time

	mu      sync.Mutex
	current string
	stopped bool

	ticker   *time.Ticker
	done     chan struct{}
	stopOnce sync.Once
}

func newTurnUI(b *Bot, chatID, userID int64, sess *session.Session) *turnUI {
	ui := &turnUI{
		bot: b, chatID: chatID, userID: userID, session: sess,
		started: time.Now(), current: "Thinking…",
		ticker: time.NewTicker(progressInterval), done: make(chan struct{}),
	}
	go ui.refreshLoop()
	return ui
}

func (u *turnUI) refreshLoop() {
	for {
		select {
		case <-u.done:
			return
		case <-u.ticker.C:
			u.render(context.Background())
		}
	}
}

func (u *turnUI) stop() {
	u.stopOnce.Do(func() {
		u.mu.Lock()
		u.stopped = true
		u.mu.Unlock()
		u.ticker.Stop()
		close(u.done)
	})
}

// Progress records the current step and refreshes the status message.
func (u *turnUI) Progress(ctx context.Context, text string) {
	u.mu.Lock()
	u.current = strings.TrimSpace(text)
	u.mu.Unlock()
	u.render(ctx)
}

func (u *turnUI) render(ctx context.Context) {
	u.mu.Lock()
	text, stopped := u.current, u.stopped
	u.mu.Unlock()
	if stopped || u.session.StatusMessageID == 0 {
		return
	}
	elapsed := int(time.Since(u.started).Seconds())
	body := "🔄 " + truncateRunes(text, 300)
	if elapsed >= 5 {
		body += "\n\nElapsed: " + humanDuration(elapsed)
	}
	if err := u.bot.api.EditMessageText(ctx, u.chatID, u.session.StatusMessageID, body, nil); err != nil {
		u.bot.log.Debug("cannot update progress", "error", err)
	}
}

// AskApproval renders the confirmation prompt with its buttons.
func (u *turnUI) AskApproval(ctx context.Context, a *security.Approval) error {
	// Pause the progress ticker: the prompt is the thing the user should be
	// reading, and a status message updating underneath it is noise.
	u.mu.Lock()
	u.current = "Waiting for your approval…"
	u.mu.Unlock()
	u.render(ctx)

	msg, err := u.bot.api.SendMessage(ctx, u.chatID, approvalText(a), &SendOptions{
		ParseMode:   "HTML",
		ReplyMarkup: approvalKeyboard(a.ID),
	})
	if err != nil {
		return err
	}
	u.bot.promptMu.Lock()
	u.bot.prompts[a.ID] = promptRef{ChatID: u.chatID, MessageID: msg.MessageID}
	u.bot.promptMu.Unlock()
	return nil
}

// ApprovalSettled retires the prompt so a stale set of buttons cannot be
// pressed later. Only inline approvals reach here; a background job's prompt is
// retired by the bot's settled hook, because its turn has already ended.
func (u *turnUI) ApprovalSettled(ctx context.Context, a *security.Approval, d security.Decision) {
	u.bot.retireApprovalPrompt(ctx, a, d)
}

// retireApprovalPrompt replaces a prompt with its outcome and removes the
// buttons.
func (b *Bot) retireApprovalPrompt(ctx context.Context, a *security.Approval, d security.Decision) {
	b.promptMu.Lock()
	ref, ok := b.prompts[a.ID]
	delete(b.prompts, a.ID)
	b.promptMu.Unlock()
	if !ok {
		return
	}

	var header string
	switch d.Status {
	case security.StatusApproved:
		header = "✅ " + bold("Approved")
	case security.StatusRejected:
		header = "❌ " + bold("Rejected")
	case security.StatusExpired:
		header = "⏳ " + bold("Expired") + " — no answer within " + humanDuration(int(b.approval.TTL().Seconds()))
	case security.StatusCancelled:
		header = "🚫 " + bold("Cancelled")
	default:
		header = bold("Closed")
	}
	body := header + "\n\n" + approvalSummary(a)
	if err := b.api.EditMessageText(ctx, ref.ChatID, ref.MessageID, body,
		&SendOptions{ParseMode: "HTML"}); err != nil {
		// Even if the edit fails, the buttons must go: an approval ID is
		// single-use, but a lingering button invites a confusing second press.
		_ = b.api.EditMessageReplyMarkup(ctx, ref.ChatID, ref.MessageID, nil)
	}
}

// SendImage delivers a screenshot to the chat.
func (u *turnUI) SendImage(ctx context.Context, caption, filename string, data []byte) {
	if filename == "" {
		filename = "screenshot.png"
	}
	if err := u.bot.api.SendPhoto(ctx, u.chatID, filename, data, caption); err != nil {
		u.bot.log.Warn("cannot send image", "error", err)
	}
}

// approvalText renders the full confirmation prompt.
func approvalText(a *security.Approval) string {
	header := "⚠️ " + bold("Approval required")
	if a.Permission == catalog.PermDangerous {
		header = "🛑 " + bold("Dangerous operation")
	}
	// Naming the job keeps two simultaneous prompts distinguishable, which is
	// the whole reason approvals can safely fan out.
	if a.JobNumber > 0 {
		header = fmt.Sprintf("%s · %s", header, bold(fmt.Sprintf("Job %d", a.JobNumber)))
	}
	lines := []string{header, "", "Tool: " + code(a.Tool)}
	if a.JobNumber > 0 {
		lines = append(lines, "", "This runs in the background once you approve it. "+
			"You can keep chatting while it works.")
	}
	lines = append(lines, approvalDetails(a)...)
	if a.Reason != "" {
		lines = append(lines, "", bold("What this does"), escapeHTML(a.Reason))
	}
	lines = append(lines, "", "This expires in "+humanDuration(int(time.Until(a.ExpiresAt).Seconds()))+".")
	return strings.Join(lines, "\n")
}

// approvalSummary is the shorter form left behind after a decision.
func approvalSummary(a *security.Approval) string {
	lines := []string{"Tool: " + code(a.Tool)}
	lines = append(lines, approvalDetails(a)...)
	return strings.Join(lines, "\n")
}

// approvalDetails renders the arguments that matter for the decision.
//
// Every value here is model output, so all of it is HTML-escaped before it goes
// anywhere near a formatted message.
func approvalDetails(a *security.Approval) []string {
	var fields map[string]any
	_ = json.Unmarshal(a.Arguments, &fields)

	text := func(key string) string {
		if v, ok := fields[key].(string); ok {
			return v
		}
		return ""
	}

	var lines []string
	switch a.Tool {
	case catalog.RunCommand:
		if cmd := text("command"); cmd != "" {
			lines = append(lines, "", bold("Command"), pre(cmd))
		}
		if dir := text("working_directory"); dir != "" {
			lines = append(lines, bold("Directory"), code(dir))
		}
	case catalog.WriteFile:
		if path := text("path"); path != "" {
			lines = append(lines, "", bold("File"), code(path))
		}
		if content, ok := fields["content"].(string); ok {
			lines = append(lines, bold("New content"),
				fmt.Sprintf("%d bytes, %d lines", len(content), strings.Count(content, "\n")+1),
				pre(truncateRunes(content, 700)))
		}
	case catalog.DeleteFile:
		if path := text("path"); path != "" {
			lines = append(lines, "", bold("Path"), code(path))
		}
		if recursive, ok := fields["recursive"].(bool); ok && recursive {
			lines = append(lines, bold("Recursive: yes — everything inside is deleted too"))
		}
	case catalog.MoveFile:
		lines = append(lines, "", bold("From"), code(text("source")), bold("To"), code(text("destination")))
	case catalog.GitCheckout:
		lines = append(lines, "", bold("Repository"), code(text("path")), bold("Branch"), code(text("branch")))
	case catalog.GitPull:
		lines = append(lines, "", bold("Repository"), code(text("path")))
	case catalog.StopProcess:
		if pid, ok := fields["pid"].(float64); ok {
			lines = append(lines, "", bold("Process"), code(fmt.Sprintf("pid %d", int(pid))))
		}
		if force, ok := fields["force"].(bool); ok && force {
			lines = append(lines, bold("Force: yes — the process cannot save its work"))
		}
	case catalog.Screenshot:
		lines = append(lines, "", "This captures whatever is on screen right now.")
	default:
		if len(a.Arguments) > 2 {
			lines = append(lines, "", bold("Arguments"), pre(truncateRunes(string(a.Arguments), 500)))
		}
	}
	return lines
}

// decodeBase64 decodes a payload sent by the agent.
func decodeBase64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}
