package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"telegram-pc-ai/internal/protocol"
)

// Runner dispatches a tool call to a PC agent. The hub implements it.
type Runner interface {
	Call(ctx context.Context, agentID string, req *protocol.ToolRequest, onProgress func(*protocol.Progress)) (*protocol.ToolResult, error)
	Online(agentID string) bool
}

// Analyst turns a raw tool result into something worth reading. The AI
// orchestrator implements it, using the job's own conversation thread.
//
// It is optional: without one, the user still gets the result, just unanalysed.
type Analyst interface {
	SummarizeJob(ctx context.Context, job *Job, result *protocol.ToolResult) (string, error)
}

// summarisable reports whether there is enough to explain. A job that never
// reached the machine has nothing to analyse; one that ran and failed does.
func summarisable(result *protocol.ToolResult) bool {
	return result != nil
}

// Notifier delivers job progress and outcomes to the user. Telegram implements it.
type Notifier interface {
	JobStarted(ctx context.Context, job *Job)
	JobProgress(ctx context.Context, job *Job, message string, elapsed time.Duration)
	JobFinished(ctx context.Context, job *Job)
}

// Auditor records job lifecycle events.
type Auditor interface {
	JobEvent(ctx context.Context, job *Job, event string)
}

// WorkerOptions configures the worker pool.
type WorkerOptions struct {
	Queue    Queue
	Store    Store
	Runner   Runner
	Analyst  Analyst
	Notifier Notifier
	Auditor  Auditor
	Logger   *slog.Logger
	// MaxConcurrent bounds how many jobs run at once across this process.
	MaxConcurrent int
	// ProgressInterval throttles how often progress reaches the user.
	ProgressInterval time.Duration
	// RedactResult trims and de-secrets a tool result before it is stored.
	RedactResult func(json.RawMessage) string
}

// Worker consumes job IDs and executes them.
type Worker struct {
	opts WorkerOptions
	log  *slog.Logger

	slots chan struct{}

	mu      sync.Mutex
	running map[string]context.CancelFunc
}

// NewWorker builds the worker.
func NewWorker(opts WorkerOptions) *Worker {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 2
	}
	if opts.ProgressInterval <= 0 {
		opts.ProgressInterval = 20 * time.Second
	}
	return &Worker{
		opts:    opts,
		log:     opts.Logger,
		slots:   make(chan struct{}, opts.MaxConcurrent),
		running: map[string]context.CancelFunc{},
	}
}

// Run consumes the queue until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) error {
	return w.opts.Queue.Consume(ctx, func(ctx context.Context, jobID string) error {
		select {
		case w.slots <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		defer func() { <-w.slots }()
		return w.execute(ctx, jobID)
	})
}

// Cancel stops a running job. It reports ErrNotActive when the job is not
// currently executing on this process.
func (w *Worker) Cancel(jobID string) error {
	w.mu.Lock()
	cancel, ok := w.running[jobID]
	w.mu.Unlock()
	if !ok {
		return ErrNotActive
	}
	cancel()
	return nil
}

// execute runs one job end to end.
func (w *Worker) execute(ctx context.Context, jobID string) error {
	job, err := w.opts.Store.LoadJob(ctx, jobID)
	if err != nil {
		return fmt.Errorf("load job %s: %w", jobID, err)
	}
	// A job cancelled or rejected between publication and delivery must not run.
	if job.Status != StatusQueued {
		w.log.Info("skipping job that is no longer queued",
			"job_id", job.ID, "status", job.Status)
		return nil
	}
	if !w.opts.Runner.Online(job.AgentID) {
		return w.finish(ctx, job, StatusFailed, nil,
			protocol.Errorf(protocol.ErrAgentOffline,
				"%s was offline when this job reached the front of the queue", job.AgentName))
	}

	jobCtx, cancel := context.WithCancel(ctx)
	w.mu.Lock()
	w.running[job.ID] = cancel
	w.mu.Unlock()
	defer func() {
		cancel()
		w.mu.Lock()
		delete(w.running, job.ID)
		w.mu.Unlock()
	}()

	job.Status = StatusRunning
	job.StartedAt = time.Now()
	if err := w.opts.Store.UpdateJob(jobCtx, job); err != nil {
		w.log.Warn("cannot mark job running", "job_id", job.ID, "error", err)
	}
	w.audit(jobCtx, job, "job_started")
	if w.opts.Notifier != nil {
		w.opts.Notifier.JobStarted(jobCtx, job)
	}

	timeout := time.Duration(job.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	callCtx, callCancel := context.WithTimeout(jobCtx, timeout+15*time.Second)
	defer callCancel()

	var lastProgress time.Time
	result, err := w.opts.Runner.Call(callCtx, job.AgentID, &protocol.ToolRequest{
		Type:       protocol.TypeToolRequest,
		RequestID:  protocol.NewID("req"),
		Tool:       job.Tool,
		Arguments:  job.Arguments,
		TimeoutMS:  job.TimeoutMS,
		Approved:   true,
		ApprovalID: job.ApprovalID,
	}, func(p *protocol.Progress) {
		// Throttle: a five-minute build would otherwise edit the Telegram
		// message dozens of times for no added information.
		if w.opts.Notifier == nil || time.Since(lastProgress) < w.opts.ProgressInterval {
			return
		}
		lastProgress = time.Now()
		w.opts.Notifier.JobProgress(jobCtx, job, p.Message,
			time.Duration(p.ElapsedMS)*time.Millisecond)
	})

	if jobCtx.Err() != nil && ctx.Err() == nil {
		return w.finish(ctx, job, StatusCancelled, nil, nil)
	}
	if err != nil {
		return w.finish(ctx, job, StatusFailed, nil,
			protocol.Errorf(protocol.ErrExecutionFailed, "%v", err))
	}
	if !result.Success {
		toolErr := result.Error
		if toolErr == nil {
			toolErr = protocol.Errorf(protocol.ErrExecutionFailed, "the tool failed without reporting a reason")
		}
		return w.finish(ctx, job, StatusFailed, result, toolErr)
	}
	return w.finish(ctx, job, StatusSucceeded, result, nil)
}

// finish records the outcome, asks the analyst to explain it, and notifies.
func (w *Worker) finish(ctx context.Context, job *Job, status string, result *protocol.ToolResult, toolErr *protocol.Error) error {
	job.Status = status
	job.FinishedAt = time.Now()
	if job.StartedAt.IsZero() {
		job.StartedAt = job.FinishedAt
	}
	if toolErr != nil {
		job.ErrorCode = toolErr.Code
		job.ErrorText = toolErr.Message
	}
	if result != nil && w.opts.RedactResult != nil && len(result.Result) > 0 {
		job.Result = w.opts.RedactResult(result.Result)
	}

	// The analysis is the reason a job result is worth reading: "127 passed, 2
	// failed, both stale mock expectations" rather than 400 lines of output.
	if w.opts.Analyst != nil && summarisable(result) {
		summaryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		summary, err := w.opts.Analyst.SummarizeJob(summaryCtx, job, result)
		cancel()
		if err != nil {
			w.log.Warn("cannot summarise job", "job_id", job.ID, "error", err)
			// Saying so beats silence. Without this the summary just does not
			// appear, and the user cannot tell whether the job produced
			// nothing or the analysis failed.
			job.Summary = "(I could not analyse this result — the AI gateway was unavailable. " +
				"The raw outcome above is still accurate.)"
		} else {
			job.Summary = summary
		}
	}

	if err := w.opts.Store.UpdateJob(context.WithoutCancel(ctx), job); err != nil {
		w.log.Warn("cannot save job outcome", "job_id", job.ID, "error", err)
	}
	w.audit(ctx, job, "job_"+status)
	if w.opts.Notifier != nil {
		w.opts.Notifier.JobFinished(context.WithoutCancel(ctx), job)
	}
	w.log.Info("job finished", "job_id", job.ID, "number", job.Number,
		"status", status, "duration_ms", job.Duration().Milliseconds())
	return nil
}

func (w *Worker) audit(ctx context.Context, job *Job, event string) {
	if w.opts.Auditor != nil {
		w.opts.Auditor.JobEvent(ctx, job, event)
	}
}
