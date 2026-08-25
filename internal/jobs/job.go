// Package jobs runs long tool calls in the background so a five-minute test
// run does not hold a Telegram conversation open.
//
// The design follows three rules settled before implementation:
//
//   - Consent is given once, when the job is submitted, not part-way through.
//     Submitting the job and approving it are the same decision.
//   - Each job owns a private conversation thread. The main chat stays linear,
//     so several jobs can run without their transcripts interleaving.
//   - The queue only ever carries a job ID. The database is the single source
//     of truth for what a job is and what state it is in.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Status values a job moves through.
const (
	// StatusPendingApproval is set at submission, before the user answers.
	StatusPendingApproval = "pending_approval"
	// StatusQueued means approved and published to the queue.
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusRejected  = "rejected"
	StatusCancelled = "cancelled"
	StatusExpired   = "expired"
	// StatusInterrupted marks a job that was running when the bot stopped.
	// Delivery is at-most-once, so it is reported rather than retried: a
	// half-finished `npm install` must not silently run a second time.
	StatusInterrupted = "interrupted"
)

// Terminal reports whether a status is final.
func Terminal(status string) bool {
	switch status {
	case StatusSucceeded, StatusFailed, StatusRejected, StatusCancelled,
		StatusExpired, StatusInterrupted:
		return true
	default:
		return false
	}
}

// Job is one backgrounded tool call.
type Job struct {
	ID string
	// Number is the short handle the user types: /cancel 3.
	Number int64
	UserID int64
	ChatID int64

	AgentID   string
	AgentName string

	// ParentConversationID is the chat thread that asked for the work and that
	// the summary is posted back into.
	ParentConversationID string
	// ConversationID is the job's own transcript, kept separate so concurrent
	// jobs never interleave with each other or with the main chat.
	ConversationID string

	// Request is what the user actually asked for, in their words.
	Request string
	// Description is the one-line rendering shown in prompts and /jobs.
	Description string

	Tool      string
	Arguments json.RawMessage
	TimeoutMS int64

	Status string
	// ApprovalID links to the approval that authorised this job.
	ApprovalID string

	// Result is the redacted tool output kept for the summary.
	Result    string
	ErrorCode string
	ErrorText string
	// Summary is the assistant's analysis of the result.
	Summary string

	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
}

// Duration is how long the job ran, or has been running.
func (j *Job) Duration() time.Duration {
	if j.StartedAt.IsZero() {
		return 0
	}
	end := j.FinishedAt
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(j.StartedAt)
}

// Errors returned by the store and the queue.
var (
	ErrNotFound  = errors.New("job not found")
	ErrNotOwner  = errors.New("job belongs to a different user")
	ErrNotActive = errors.New("job is not running")
)

// Store persists jobs. The interface lives here so this package does not
// depend on the storage layer, which in turn is free to depend on this one.
type Store interface {
	CreateJob(ctx context.Context, job *Job) error
	LoadJob(ctx context.Context, id string) (*Job, error)
	LoadJobByNumber(ctx context.Context, userID, number int64) (*Job, error)
	UpdateJob(ctx context.Context, job *Job) error
	ListJobs(ctx context.Context, userID int64, includeFinished bool, limit int) ([]*Job, error)
	// ResetRunningJobs marks jobs left running by a previous process. It runs
	// once at startup and returns what it changed so the user can be told.
	ResetRunningJobs(ctx context.Context) ([]*Job, error)
}

// Queue carries job IDs from the submitting turn to a worker.
type Queue interface {
	// Publish enqueues a job ID for execution.
	Publish(ctx context.Context, jobID string) error
	// Consume delivers job IDs to handler until ctx is cancelled. A handler
	// error is logged; the message is not redelivered, because these jobs are
	// not idempotent.
	Consume(ctx context.Context, handler func(ctx context.Context, jobID string) error) error
	Close() error
}
