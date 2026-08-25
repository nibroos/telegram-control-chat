package jobs

import (
	"context"
	"sync"
)

// MemoryQueue is an in-process Queue. It backs the tests, and it is a usable
// fallback for a single-instance deployment that would rather not run a broker
// — with the caveat that anything still queued is lost on restart.
type MemoryQueue struct {
	ch        chan string
	closeOnce sync.Once
	closed    chan struct{}
}

// NewMemoryQueue creates an in-process queue with the given buffer.
func NewMemoryQueue(buffer int) *MemoryQueue {
	if buffer <= 0 {
		buffer = 64
	}
	return &MemoryQueue{ch: make(chan string, buffer), closed: make(chan struct{})}
}

// Publish enqueues a job ID.
func (q *MemoryQueue) Publish(ctx context.Context, jobID string) error {
	select {
	case q.ch <- jobID:
		return nil
	case <-q.closed:
		return context.Canceled
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Consume delivers job IDs until ctx is cancelled.
func (q *MemoryQueue) Consume(ctx context.Context, handler func(context.Context, string) error) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-q.closed:
			return nil
		case jobID := <-q.ch:
			_ = handler(ctx, jobID)
		}
	}
}

// Close stops the queue.
func (q *MemoryQueue) Close() error {
	q.closeOnce.Do(func() { close(q.closed) })
	return nil
}
