package jobs

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"telegram-pc-ai/internal/protocol"
)

// DefaultBackgroundTools are the calls that are worth detaching. They are the
// ones that routinely outlast a person's patience: a test run, a build, a
// dependency install, a pull from a slow remote.
var DefaultBackgroundTools = []string{"run_command", "git_pull"}

// Spec describes a job at submission time.
type Spec struct {
	UserID    int64
	ChatID    int64
	AgentID   string
	AgentName string
	// ParentConversationID is the chat that asked for the work.
	ParentConversationID string
	// ConversationID is the job's own thread.
	ConversationID string
	Request        string
	Description    string
	Tool           string
	Arguments      json.RawMessage
	TimeoutMS      int64
}

// Manager owns the lifecycle of background jobs.
type Manager struct {
	store      Store
	queue      Queue
	background map[string]bool
	log        *slog.Logger
	// MaxOutstanding caps how many jobs a user may have awaiting approval or
	// running at once, so a burst cannot turn into a wall of prompts.
	maxOutstanding int
}

// ManagerOptions configures the manager.
type ManagerOptions struct {
	Store           Store
	Queue           Queue
	BackgroundTools []string
	MaxOutstanding  int
	Logger          *slog.Logger
}

// NewManager builds the job manager.
func NewManager(opts ManagerOptions) *Manager {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	tools := opts.BackgroundTools
	if len(tools) == 0 {
		tools = DefaultBackgroundTools
	}
	set := make(map[string]bool, len(tools))
	for _, name := range tools {
		set[name] = true
	}
	if opts.MaxOutstanding <= 0 {
		opts.MaxOutstanding = 5
	}
	return &Manager{
		store: opts.Store, queue: opts.Queue, background: set,
		log: opts.Logger, maxOutstanding: opts.MaxOutstanding,
	}
}

// ShouldBackground reports whether a tool runs as a detached job.
func (m *Manager) ShouldBackground(tool string) bool {
	return m != nil && m.background[tool]
}

// BackgroundTools lists the detached tools, for /help and the system prompt.
func (m *Manager) BackgroundTools() []string {
	if m == nil {
		return nil
	}
	out := make([]string, 0, len(m.background))
	for name := range m.background {
		out = append(out, name)
	}
	return out
}

// Create records a job awaiting the user's approval.
func (m *Manager) Create(ctx context.Context, spec Spec) (*Job, error) {
	outstanding, err := m.store.ListJobs(ctx, spec.UserID, false, m.maxOutstanding+1)
	if err != nil {
		return nil, err
	}
	if len(outstanding) >= m.maxOutstanding {
		return nil, protocol.Errorf(protocol.ErrPermissionDenied,
			"you already have %d jobs waiting or running; finish or cancel one first", len(outstanding))
	}

	job := &Job{
		ID:                   protocol.NewID("job"),
		UserID:               spec.UserID,
		ChatID:               spec.ChatID,
		AgentID:              spec.AgentID,
		AgentName:            spec.AgentName,
		ParentConversationID: spec.ParentConversationID,
		ConversationID:       spec.ConversationID,
		Request:              spec.Request,
		Description:          spec.Description,
		Tool:                 spec.Tool,
		Arguments:            spec.Arguments,
		TimeoutMS:            spec.TimeoutMS,
		Status:               StatusPendingApproval,
		CreatedAt:            time.Now(),
	}
	if err := m.store.CreateJob(ctx, job); err != nil {
		return nil, err
	}
	return job, nil
}

// Enqueue marks an approved job queued and publishes it.
//
// The status is written before publishing: if the publish fails, the job is
// visible as failed rather than silently lost.
func (m *Manager) Enqueue(ctx context.Context, job *Job, approvalID string) error {
	job.Status = StatusQueued
	job.ApprovalID = approvalID
	if err := m.store.UpdateJob(ctx, job); err != nil {
		return err
	}
	if err := m.queue.Publish(ctx, job.ID); err != nil {
		job.Status = StatusFailed
		job.ErrorCode = protocol.ErrInternal
		job.ErrorText = "could not be queued: " + err.Error()
		job.FinishedAt = time.Now()
		_ = m.store.UpdateJob(ctx, job)
		return err
	}
	m.log.Info("job queued", "job_id", job.ID, "number", job.Number, "tool", job.Tool)
	return nil
}

// Attach persists a change made to a job before it is queued, such as the
// approval that gates it.
func (m *Manager) Attach(ctx context.Context, job *Job) error {
	return m.store.UpdateJob(ctx, job)
}

// Settle closes a job that never ran, such as one the user rejected.
func (m *Manager) Settle(ctx context.Context, job *Job, status, reason string) error {
	job.Status = status
	job.ErrorText = reason
	job.FinishedAt = time.Now()
	return m.store.UpdateJob(ctx, job)
}

// List returns a user's jobs.
func (m *Manager) List(ctx context.Context, userID int64, includeFinished bool, limit int) ([]*Job, error) {
	return m.store.ListJobs(ctx, userID, includeFinished, limit)
}

// Get resolves the short number a user typed into a job they own.
func (m *Manager) Get(ctx context.Context, userID, number int64) (*Job, error) {
	job, err := m.store.LoadJobByNumber(ctx, userID, number)
	if err != nil {
		return nil, err
	}
	if job.UserID != userID {
		return nil, ErrNotOwner
	}
	return job, nil
}

// Cancel stops a job. A queued job is marked cancelled so the worker skips it
// when it arrives; a running job is aborted through the canceller.
func (m *Manager) Cancel(ctx context.Context, userID, number int64, canceller interface{ Cancel(string) error }) (*Job, error) {
	job, err := m.Get(ctx, userID, number)
	if err != nil {
		return nil, err
	}
	if Terminal(job.Status) {
		return job, ErrNotActive
	}
	if job.Status == StatusRunning && canceller != nil {
		if err := canceller.Cancel(job.ID); err != nil {
			m.log.Warn("cannot signal running job", "job_id", job.ID, "error", err)
		}
	}
	if err := m.Settle(ctx, job, StatusCancelled, "cancelled by the user"); err != nil {
		return nil, err
	}
	return job, nil
}

// RecoverInterrupted marks jobs stranded by a restart and returns them.
func (m *Manager) RecoverInterrupted(ctx context.Context) ([]*Job, error) {
	return m.store.ResetRunningJobs(ctx)
}
