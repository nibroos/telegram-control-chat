package telegram

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"telegram-pc-ai/internal/audit"
	"telegram-pc-ai/internal/jobs"
	"telegram-pc-ai/internal/security"
)

// The Telegram side of background jobs: the /jobs listing, cancellation, and
// the notifications a job sends as it starts, runs and finishes.

// JobStarted tells the user a queued job has begun. It implements jobs.Notifier.
func (b *Bot) JobStarted(ctx context.Context, job *jobs.Job) {
	b.replyHTML(ctx, job.ChatID, fmt.Sprintf("🔄 %s\n\n%s\n\nOn %s. Send %s to stop it.",
		bold(fmt.Sprintf("Job %d started", job.Number)),
		escapeHTML(job.Description),
		escapeHTML(job.AgentName),
		code(fmt.Sprintf("/cancel %d", job.Number))))
}

// JobProgress reports that a long job is still working.
func (b *Bot) JobProgress(ctx context.Context, job *jobs.Job, message string, elapsed time.Duration) {
	b.replyHTML(ctx, job.ChatID, fmt.Sprintf("⏳ %s — %s (%s)",
		bold(fmt.Sprintf("Job %d", job.Number)),
		escapeHTML(message),
		humanDuration(int(elapsed.Seconds()))))
}

// JobFinished reports the outcome, leading with the assistant's analysis when
// there is one and falling back to the raw result when there is not.
func (b *Bot) JobFinished(ctx context.Context, job *jobs.Job) {
	icon, headline := "✅", "finished"
	switch job.Status {
	case jobs.StatusFailed:
		icon, headline = "❌", "failed"
	case jobs.StatusCancelled:
		icon, headline = "🚫", "cancelled"
	case jobs.StatusInterrupted:
		icon, headline = "⚠️", "was interrupted"
	}

	header := fmt.Sprintf("%s %s %s", icon,
		bold(fmt.Sprintf("Job %d", job.Number)), headline)
	if d := job.Duration(); d > time.Second {
		header += fmt.Sprintf(" after %s", humanDuration(int(d.Seconds())))
	}

	lines := []string{header, "", escapeHTML(job.Description)}
	if job.ErrorText != "" {
		lines = append(lines, "", bold("Reason"), escapeHTML(job.ErrorText))
	}
	b.replyHTML(ctx, job.ChatID, strings.Join(lines, "\n"))

	// The analysis is plain assistant prose, so it goes out unformatted and
	// chunked, exactly like a normal reply.
	if job.Summary != "" {
		b.sendAnswer(ctx, job.ChatID, job.Summary)
	}

	b.audit.Record(ctx, audit.Event{
		UserID: job.UserID, AgentID: job.AgentID, ConversationID: job.ParentConversationID,
		Event: "job_reported", Tool: job.Tool, Status: job.Status,
		ErrorCode: job.ErrorCode, Duration: job.Duration(),
	})
}

// JobEvent records a job lifecycle transition. It implements jobs.Auditor.
func (b *Bot) JobEvent(ctx context.Context, job *jobs.Job, event string) {
	b.audit.Record(ctx, audit.Event{
		UserID: job.UserID, AgentID: job.AgentID, ConversationID: job.ParentConversationID,
		Event: event, Tool: job.Tool, Arguments: job.Arguments,
		Status: job.Status, ErrorCode: job.ErrorCode,
	})
}

// AnnounceInterrupted tells users about jobs stranded by a restart. They are
// never retried, so the only honest thing to do is say what happened.
func (b *Bot) AnnounceInterrupted(ctx context.Context, stranded []*jobs.Job) {
	for _, job := range stranded {
		b.replyHTML(ctx, b.chatFor(job.UserID), strings.Join([]string{
			"⚠️ " + bold(fmt.Sprintf("Job %d was interrupted", job.Number)),
			"",
			escapeHTML(job.Description),
			"",
			"The bot restarted while it was running. It was not retried, because " +
				"repeating it could redo work that already happened. Ask again if you still need it.",
		}, "\n"))
	}
}

// cmdJobs lists a user's jobs.
func (b *Bot) cmdJobs(ctx context.Context, chatID, userID int64, rest string) {
	if b.jobs == nil {
		b.reply(ctx, chatID, "Background jobs are not enabled on this deployment.")
		return
	}
	includeFinished := strings.EqualFold(strings.TrimSpace(rest), "all")

	list, err := b.jobs.List(ctx, userID, includeFinished, 20)
	if err != nil {
		b.reply(ctx, chatID, "I could not read the job list.")
		return
	}
	if len(list) == 0 {
		if includeFinished {
			b.reply(ctx, chatID, "No jobs yet.")
		} else {
			b.replyHTML(ctx, chatID, "Nothing running.\n\nSend "+code("/jobs all")+" to see finished ones.")
		}
		return
	}

	lines := []string{"⚙️ " + bold("Jobs"), ""}
	for _, job := range list {
		lines = append(lines, fmt.Sprintf("%s %s — %s",
			jobIcon(job.Status),
			bold(fmt.Sprintf("%d", job.Number)),
			escapeHTML(job.Description)))
		detail := job.Status
		if d := job.Duration(); d > time.Second {
			detail += fmt.Sprintf(" · %s", humanDuration(int(d.Seconds())))
		}
		lines = append(lines, "    "+escapeHTML(detail))
	}
	lines = append(lines, "", "Stop one with "+code("/cancel <number>")+".")
	b.replyHTML(ctx, chatID, strings.Join(lines, "\n"))
}

func jobIcon(status string) string {
	switch status {
	case jobs.StatusRunning:
		return "🔄"
	case jobs.StatusQueued:
		return "⏸"
	case jobs.StatusPendingApproval:
		return "⚠️"
	case jobs.StatusSucceeded:
		return "✅"
	case jobs.StatusFailed:
		return "❌"
	case jobs.StatusInterrupted:
		return "⚠️"
	default:
		return "🚫"
	}
}

// cancelJob handles "/cancel 3", stopping one job by its number.
func (b *Bot) cancelJob(ctx context.Context, chatID, userID int64, arg string) bool {
	number, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
	if err != nil {
		return false
	}
	if b.jobs == nil {
		b.reply(ctx, chatID, "Background jobs are not enabled on this deployment.")
		return true
	}

	job, err := b.jobs.Cancel(ctx, userID, number, b.worker)
	switch {
	case errors.Is(err, jobs.ErrNotFound):
		b.reply(ctx, chatID, fmt.Sprintf("There is no job %d.", number))
	case errors.Is(err, jobs.ErrNotOwner):
		b.reply(ctx, chatID, "That job belongs to a different user.")
	case errors.Is(err, jobs.ErrNotActive):
		b.replyHTML(ctx, chatID, fmt.Sprintf("Job %d already %s.", number, escapeHTML(job.Status)))
	case err != nil:
		b.reply(ctx, chatID, "I could not cancel that job.")
	default:
		b.replyHTML(ctx, chatID, fmt.Sprintf("🚫 %s cancelled.", bold(fmt.Sprintf("Job %d", number))))
	}
	return true
}

// OnApprovalSettled handles the answer to a background job's prompt.
//
// Nothing is waiting on it: the turn that proposed the job ended as soon as the
// prompt was sent, which is what keeps the conversation usable while a job
// waits for a tap. So the queueing happens here instead.
func (b *Bot) OnApprovalSettled(a *security.Approval, d security.Decision) {
	// Inline approvals are still awaited by their turn, which retires its own
	// prompt. Only job approvals are finished off here.
	if a.JobNumber == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	b.retireApprovalPrompt(ctx, a, d)

	if b.jobs == nil {
		return
	}
	job, err := b.jobs.Get(ctx, a.UserID, a.JobNumber)
	if err != nil {
		b.log.Warn("cannot find the job for a settled approval",
			"approval_id", a.ID, "job_number", a.JobNumber, "error", err)
		return
	}
	// A job cancelled through /cancel while its prompt was open is already
	// finished; a late tap must not resurrect it.
	if jobs.Terminal(job.Status) {
		return
	}

	if !d.Approved() {
		status, reason := jobs.StatusRejected, "the user declined to start this job"
		switch d.Status {
		case security.StatusExpired:
			status, reason = jobs.StatusExpired, "the approval expired unanswered"
		case security.StatusCancelled:
			status, reason = jobs.StatusCancelled, "cancelled before starting"
		}
		if err := b.jobs.Settle(ctx, job, status, reason); err != nil {
			b.log.Warn("cannot settle a declined job", "job_id", job.ID, "error", err)
		}
		b.JobEvent(ctx, job, "job_"+status)
		if d.Status == security.StatusExpired {
			b.replyHTML(ctx, job.ChatID, fmt.Sprintf("⏳ %s expired unanswered and did not run.",
				bold(fmt.Sprintf("Job %d", job.Number))))
		}
		return
	}

	if err := b.jobs.Enqueue(ctx, job, a.ID); err != nil {
		b.log.Error("cannot queue an approved job", "job_id", job.ID, "error", err)
		b.replyHTML(ctx, job.ChatID, fmt.Sprintf("❌ %s could not be queued.\n\n%s",
			bold(fmt.Sprintf("Job %d", job.Number)), escapeHTML(err.Error())))
		return
	}
	b.JobEvent(ctx, job, "job_queued")
	b.replyHTML(ctx, job.ChatID, fmt.Sprintf("📋 %s queued — %s",
		bold(fmt.Sprintf("Job %d", job.Number)), escapeHTML(job.Description)))
}
