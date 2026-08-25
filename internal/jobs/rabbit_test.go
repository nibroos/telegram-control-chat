package jobs

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"telegram-pc-ai/internal/config"
)

// requireRabbit skips unless a broker is reachable, so the suite still runs on
// a machine that has no RabbitMQ.
func requireRabbit(t *testing.T) string {
	t.Helper()
	config.LoadDotEnv(".env")
	config.LoadDotEnv("../../.env")
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		t.Skip("RABBITMQ_URL is not set")
	}
	return url
}

func newTestRabbit(t *testing.T, suffix string) *RabbitQueue {
	t.Helper()
	url := requireRabbit(t)
	queue, err := NewRabbitQueue(RabbitConfig{
		URL:        url,
		Queue:      "telegram_pc_jobs_test_" + suffix + "_queue",
		DeadLetter: "telegram_pc_jobs_test_" + suffix + "_dlq",
		Prefetch:   1,
		Logger:     quietLogger(),
	})
	if err != nil {
		t.Skipf("RabbitMQ is not reachable: %v", err)
	}
	// The broker is shared with other services, so the test queues are removed
	// again rather than left accumulating.
	t.Cleanup(func() {
		queue.mu.Lock()
		channel := queue.channel
		queue.mu.Unlock()
		if channel != nil {
			_, _ = channel.QueueDelete(queue.cfg.Queue, false, false, false)
			_, _ = channel.QueueDelete(queue.cfg.DeadLetter, false, false, false)
		}
		queue.Close()
	})
	return queue
}

func TestRabbitRoundTrip(t *testing.T) {
	queue := newTestRabbit(t, "roundtrip")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	received := make(chan string, 4)
	go func() {
		_ = queue.Consume(ctx, func(_ context.Context, jobID string) error {
			received <- jobID
			return nil
		})
	}()
	// Give the consumer a moment to register before publishing.
	time.Sleep(300 * time.Millisecond)

	if err := queue.Publish(ctx, "job_roundtrip_1"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got != "job_roundtrip_1" {
			t.Fatalf("received %q", got)
		}
	case <-ctx.Done():
		t.Fatal("the published job never arrived")
	}
}

// Ordering matters for a work queue: jobs should reach a single worker in the
// order they were submitted.
func TestRabbitPreservesOrderForOneConsumer(t *testing.T) {
	queue := newTestRabbit(t, "order")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var (
		mu   sync.Mutex
		got  []string
		done = make(chan struct{})
	)
	go func() {
		_ = queue.Consume(ctx, func(_ context.Context, jobID string) error {
			mu.Lock()
			got = append(got, jobID)
			if len(got) == 3 {
				close(done)
			}
			mu.Unlock()
			return nil
		})
	}()
	time.Sleep(300 * time.Millisecond)

	want := []string{"job_a", "job_b", "job_c"}
	for _, id := range want {
		if err := queue.Publish(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("only received %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// A malformed message must land in the dead-letter queue rather than looping
// forever at the head of the work queue.
func TestRabbitSurvivesMalformedMessages(t *testing.T) {
	queue := newTestRabbit(t, "malformed")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	q := queue
	q.mu.Lock()
	channel := q.channel
	q.mu.Unlock()
	if err := channel.PublishWithContext(ctx, "", q.cfg.Queue, false, false,
		amqpPublishing("this is not json")); err != nil {
		t.Fatal(err)
	}

	received := make(chan string, 2)
	go func() {
		_ = queue.Consume(ctx, func(_ context.Context, jobID string) error {
			received <- jobID
			return nil
		})
	}()
	time.Sleep(500 * time.Millisecond)

	// A good message published afterwards must still get through.
	if err := queue.Publish(ctx, "job_after_garbage"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got != "job_after_garbage" {
			t.Fatalf("received %q; the malformed message was not discarded", got)
		}
	case <-ctx.Done():
		t.Fatal("the consumer stalled on a malformed message")
	}
}

func TestRabbitRejectsBadURL(t *testing.T) {
	if _, err := NewRabbitQueue(RabbitConfig{
		URL: "amqp://nobody:wrong@127.0.0.1:1/", Logger: quietLogger(),
	}); err == nil {
		t.Fatal("an unreachable broker was accepted")
	}
}
