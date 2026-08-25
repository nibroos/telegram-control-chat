package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"telegram-pc-ai/internal/protocol"
)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// memStore is an in-memory Store for testing the worker and manager without a
// database.
type memStore struct {
	mu     sync.Mutex
	jobs   map[string]*Job
	nextNo int64
}

func newMemStore() *memStore { return &memStore{jobs: map[string]*Job{}} }

func (s *memStore) CreateJob(_ context.Context, job *Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextNo++
	job.Number = s.nextNo
	copy := *job
	s.jobs[job.ID] = &copy
	return nil
}

func (s *memStore) LoadJob(_ context.Context, id string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return nil, ErrNotFound
	}
	copy := *job
	return &copy, nil
}

func (s *memStore) LoadJobByNumber(_ context.Context, userID, number int64) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, job := range s.jobs {
		if job.UserID == userID && job.Number == number {
			copy := *job
			return &copy, nil
		}
	}
	return nil, ErrNotFound
}

func (s *memStore) UpdateJob(_ context.Context, job *Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	copy := *job
	s.jobs[job.ID] = &copy
	return nil
}

func (s *memStore) ListJobs(_ context.Context, userID int64, includeFinished bool, _ int) ([]*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Job
	for _, job := range s.jobs {
		if job.UserID != userID {
			continue
		}
		if !includeFinished && Terminal(job.Status) {
			continue
		}
		copy := *job
		out = append(out, &copy)
	}
	return out, nil
}

func (s *memStore) ResetRunningJobs(_ context.Context) ([]*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Job
	for _, job := range s.jobs {
		if job.Status == StatusRunning {
			job.Status = StatusInterrupted
			copy := *job
			out = append(out, &copy)
		}
	}
	return out, nil
}

// stubRunner stands in for the PC agent.
type stubRunner struct {
	mu      sync.Mutex
	online  bool
	calls   int
	respond func(ctx context.Context, req *protocol.ToolRequest, onProgress func(*protocol.Progress)) (*protocol.ToolResult, error)
}

func (r *stubRunner) Online(string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.online
}

func (r *stubRunner) Call(ctx context.Context, _ string, req *protocol.ToolRequest, onProgress func(*protocol.Progress)) (*protocol.ToolResult, error) {
	r.mu.Lock()
	r.calls++
	respond := r.respond
	r.mu.Unlock()
	if respond != nil {
		return respond(ctx, req, onProgress)
	}
	return &protocol.ToolResult{
		Type: protocol.TypeToolResult, RequestID: req.RequestID,
		Success: true, Result: json.RawMessage(`{"exit_code":0,"stdout":"ok"}`),
	}, nil
}

func (r *stubRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// recordingNotifier captures what the user would have been told.
type recordingNotifier struct {
	mu       sync.Mutex
	started  []*Job
	finished chan *Job
	progress int
}

func newNotifier() *recordingNotifier {
	return &recordingNotifier{finished: make(chan *Job, 8)}
}

func (n *recordingNotifier) JobStarted(_ context.Context, job *Job) {
	n.mu.Lock()
	n.started = append(n.started, job)
	n.mu.Unlock()
}

func (n *recordingNotifier) JobProgress(_ context.Context, _ *Job, _ string, _ time.Duration) {
	n.mu.Lock()
	n.progress++
	n.mu.Unlock()
}

func (n *recordingNotifier) JobFinished(_ context.Context, job *Job) { n.finished <- job }

func (n *recordingNotifier) await(t *testing.T) *Job {
	t.Helper()
	select {
	case job := <-n.finished:
		return job
	case <-time.After(5 * time.Second):
		t.Fatal("the job never finished")
		return nil
	}
}

type stubAnalyst struct{ summary string }

func (a stubAnalyst) SummarizeJob(context.Context, *Job, *protocol.ToolResult) (string, error) {
	return a.summary, nil
}

// harness wires a manager, queue and worker over the in-memory store.
type harness struct {
	store    *memStore
	queue    *MemoryQueue
	manager  *Manager
	worker   *Worker
	runner   *stubRunner
	notifier *recordingNotifier
	cancel   context.CancelFunc
}

func newHarness(t *testing.T, analyst Analyst) *harness {
	t.Helper()
	h := &harness{
		store: newMemStore(), queue: NewMemoryQueue(16),
		runner: &stubRunner{online: true}, notifier: newNotifier(),
	}
	h.manager = NewManager(ManagerOptions{
		Store: h.store, Queue: h.queue, MaxOutstanding: 3, Logger: quietLogger(),
	})
	h.worker = NewWorker(WorkerOptions{
		Queue: h.queue, Store: h.store, Runner: h.runner, Analyst: analyst,
		Notifier: h.notifier, Logger: quietLogger(), MaxConcurrent: 2,
		ProgressInterval: time.Millisecond,
		RedactResult:     func(raw json.RawMessage) string { return string(raw) },
	})
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { _ = h.worker.Run(ctx) }()
	t.Cleanup(func() { cancel(); h.queue.Close() })
	return h
}

func (h *harness) submit(t *testing.T, tool string) *Job {
	t.Helper()
	job, err := h.manager.Create(context.Background(), Spec{
		UserID: 42, ChatID: 42, AgentID: "agent_1", AgentName: "DEV-PC",
		Request: "run the tests", Description: "Running `go test ./...`",
		Tool: tool, Arguments: json.RawMessage(`{"command":"go test ./..."}`),
		TimeoutMS: 5000,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestShouldBackgroundUsesTheConfiguredSet(t *testing.T) {
	m := NewManager(ManagerOptions{Store: newMemStore(), Queue: NewMemoryQueue(1),
		BackgroundTools: []string{"run_command"}, Logger: quietLogger()})

	if !m.ShouldBackground("run_command") {
		t.Error("run_command should be backgrounded")
	}
	if m.ShouldBackground("read_file") {
		t.Error("a fast read was backgrounded")
	}
	// A nil manager means the feature is off; nothing may be diverted.
	var off *Manager
	if off.ShouldBackground("run_command") {
		t.Error("a nil manager backgrounded a tool")
	}
}

// A job must not run until it has been approved and enqueued.
func TestJobRunsOnlyAfterEnqueue(t *testing.T) {
	h := newHarness(t, nil)
	job := h.submit(t, "run_command")

	if job.Status != StatusPendingApproval {
		t.Fatalf("status = %q, want pending_approval", job.Status)
	}
	time.Sleep(100 * time.Millisecond)
	if h.runner.callCount() != 0 {
		t.Fatal("an unapproved job reached the PC")
	}

	if err := h.manager.Enqueue(context.Background(), job, "approval_1"); err != nil {
		t.Fatal(err)
	}
	done := h.notifier.await(t)
	if done.Status != StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", done.Status)
	}
	if h.runner.callCount() != 1 {
		t.Fatalf("the PC was called %d times", h.runner.callCount())
	}
}

// A rejected job is settled without ever being published, so the worker never
// sees it.
func TestRejectedJobNeverRuns(t *testing.T) {
	h := newHarness(t, nil)
	job := h.submit(t, "run_command")

	if err := h.manager.Settle(context.Background(), job, StatusRejected, "declined"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if h.runner.callCount() != 0 {
		t.Fatal("a rejected job ran")
	}
}

// Cancelling between approval and delivery must stop the job: the worker
// re-checks status when the message arrives.
func TestCancelledJobIsSkippedOnDelivery(t *testing.T) {
	h := newHarness(t, nil)
	h.cancel() // stop the worker so the message sits in the queue
	time.Sleep(50 * time.Millisecond)

	job := h.submit(t, "run_command")
	if err := h.manager.Enqueue(context.Background(), job, "approval_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.manager.Cancel(context.Background(), 42, job.Number, nil); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.worker.Run(ctx) }()
	time.Sleep(300 * time.Millisecond)

	if h.runner.callCount() != 0 {
		t.Fatal("a cancelled job was executed after delivery")
	}
	stored, _ := h.store.LoadJob(ctx, job.ID)
	if stored.Status != StatusCancelled {
		t.Fatalf("status = %q, want cancelled", stored.Status)
	}
}

func TestOfflineAgentFailsTheJobWithoutRunningIt(t *testing.T) {
	h := newHarness(t, nil)
	h.runner.mu.Lock()
	h.runner.online = false
	h.runner.mu.Unlock()

	job := h.submit(t, "run_command")
	if err := h.manager.Enqueue(context.Background(), job, "approval_1"); err != nil {
		t.Fatal(err)
	}
	done := h.notifier.await(t)
	if done.Status != StatusFailed {
		t.Fatalf("status = %q, want failed", done.Status)
	}
	if done.ErrorCode != protocol.ErrAgentOffline {
		t.Fatalf("error code = %q, want AGENT_OFFLINE", done.ErrorCode)
	}
	if h.runner.callCount() != 0 {
		t.Fatal("the tool ran despite the agent being offline")
	}
}

func TestFailedToolIsReportedWithItsErrorCode(t *testing.T) {
	h := newHarness(t, nil)
	h.runner.respond = func(_ context.Context, req *protocol.ToolRequest, _ func(*protocol.Progress)) (*protocol.ToolResult, error) {
		return &protocol.ToolResult{
			Type: protocol.TypeToolResult, RequestID: req.RequestID, Success: false,
			Error: protocol.Errorf(protocol.ErrCommandTimeout, "command exceeded 300s"),
		}, nil
	}

	job := h.submit(t, "run_command")
	if err := h.manager.Enqueue(context.Background(), job, "approval_1"); err != nil {
		t.Fatal(err)
	}
	done := h.notifier.await(t)
	if done.Status != StatusFailed || done.ErrorCode != protocol.ErrCommandTimeout {
		t.Fatalf("job = %+v", done)
	}
}

// The analysis is what makes a job result readable; it must reach the user.
func TestSummaryFromTheAnalystIsAttached(t *testing.T) {
	h := newHarness(t, stubAnalyst{summary: "127 passed, 2 failed."})

	job := h.submit(t, "run_command")
	if err := h.manager.Enqueue(context.Background(), job, "approval_1"); err != nil {
		t.Fatal(err)
	}
	done := h.notifier.await(t)
	if done.Summary != "127 passed, 2 failed." {
		t.Fatalf("summary = %q", done.Summary)
	}
}

// Backpressure: a burst of submissions must not become a wall of prompts.
func TestOutstandingJobsAreCapped(t *testing.T) {
	h := newHarness(t, nil)
	for i := 0; i < 3; i++ {
		h.submit(t, "run_command")
	}
	_, err := h.manager.Create(context.Background(), Spec{
		UserID: 42, ChatID: 42, AgentID: "agent_1", Tool: "run_command",
		Arguments: json.RawMessage(`{}`),
	})
	if err == nil {
		t.Fatal("the outstanding-job cap was not enforced")
	}
	var perr *protocol.Error
	if !errors.As(err, &perr) || perr.Code != protocol.ErrPermissionDenied {
		t.Fatalf("error = %v, want PERMISSION_DENIED", err)
	}
}

func TestJobNumbersArePerUserAndSequential(t *testing.T) {
	h := newHarness(t, nil)
	first := h.submit(t, "run_command")
	second := h.submit(t, "run_command")

	if first.Number != 1 || second.Number != 2 {
		t.Fatalf("numbers = %d, %d", first.Number, second.Number)
	}
	got, err := h.manager.Get(context.Background(), 42, 2)
	if err != nil || got.ID != second.ID {
		t.Fatalf("lookup by number returned %+v, %v", got, err)
	}
	if _, err := h.manager.Get(context.Background(), 99, 2); !errors.Is(err, ErrNotFound) {
		t.Fatal("another user's job was reachable by number")
	}
}

// A job stranded by a restart is reported, never silently retried.
func TestInterruptedJobsAreReportedNotRetried(t *testing.T) {
	h := newHarness(t, nil)
	job := h.submit(t, "run_command")
	job.Status = StatusRunning
	if err := h.store.UpdateJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}

	stranded, err := h.manager.RecoverInterrupted(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stranded) != 1 || stranded[0].Status != StatusInterrupted {
		t.Fatalf("recovered %+v", stranded)
	}
	time.Sleep(100 * time.Millisecond)
	if h.runner.callCount() != 0 {
		t.Fatal("an interrupted job was retried")
	}
}

func TestTerminalStatuses(t *testing.T) {
	for _, status := range []string{StatusSucceeded, StatusFailed, StatusRejected,
		StatusCancelled, StatusExpired, StatusInterrupted} {
		if !Terminal(status) {
			t.Errorf("%s should be terminal", status)
		}
	}
	for _, status := range []string{StatusPendingApproval, StatusQueued, StatusRunning} {
		if Terminal(status) {
			t.Errorf("%s should not be terminal", status)
		}
	}
}
