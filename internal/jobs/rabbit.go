package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// RabbitConfig describes the broker connection.
type RabbitConfig struct {
	URL string
	// Queue is the work queue; DeadLetter receives messages that fail.
	Queue      string
	DeadLetter string
	// Prefetch bounds how many jobs one worker takes at a time.
	Prefetch int
	Logger   *slog.Logger
}

// RabbitQueue is a RabbitMQ-backed Queue.
//
// The queue and its dead-letter partner are declared durable, and messages are
// persistent, so a broker restart does not lose queued work.
type RabbitQueue struct {
	cfg RabbitConfig
	log *slog.Logger

	mu      sync.Mutex
	conn    *amqp.Connection
	channel *amqp.Channel
	closed  bool
}

// NewRabbitQueue connects and declares the topology.
func NewRabbitQueue(cfg RabbitConfig) (*RabbitQueue, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Queue == "" {
		cfg.Queue = "telegram_pc_jobs_queue"
	}
	if cfg.DeadLetter == "" {
		cfg.DeadLetter = cfg.Queue + "_dlq"
	}
	if cfg.Prefetch <= 0 {
		cfg.Prefetch = 1
	}
	q := &RabbitQueue{cfg: cfg, log: cfg.Logger}
	if err := q.connect(); err != nil {
		return nil, err
	}
	return q, nil
}

func (q *RabbitQueue) connect() error {
	conn, err := amqp.DialConfig(q.cfg.URL, amqp.Config{
		Heartbeat: 10 * time.Second,
		Locale:    "en_US",
	})
	if err != nil {
		return fmt.Errorf("connect to RabbitMQ: %w", err)
	}
	channel, err := conn.Channel()
	if err != nil {
		conn.Close()
		return fmt.Errorf("open channel: %w", err)
	}
	if _, err := channel.QueueDeclare(q.cfg.DeadLetter, true, false, false, false, nil); err != nil {
		conn.Close()
		return fmt.Errorf("declare dead letter queue: %w", err)
	}
	if _, err := channel.QueueDeclare(q.cfg.Queue, true, false, false, false, amqp.Table{
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": q.cfg.DeadLetter,
	}); err != nil {
		conn.Close()
		return fmt.Errorf("declare queue %q: %w", q.cfg.Queue, err)
	}
	if err := channel.Qos(q.cfg.Prefetch, 0, false); err != nil {
		conn.Close()
		return fmt.Errorf("set prefetch: %w", err)
	}

	q.mu.Lock()
	q.conn, q.channel = conn, channel
	q.mu.Unlock()
	q.log.Info("connected to RabbitMQ", "queue", q.cfg.Queue, "dead_letter", q.cfg.DeadLetter)
	return nil
}

type message struct {
	JobID string `json:"job_id"`
}

// Publish enqueues a job ID as a persistent message.
func (q *RabbitQueue) Publish(ctx context.Context, jobID string) error {
	body, err := json.Marshal(message{JobID: jobID})
	if err != nil {
		return err
	}
	q.mu.Lock()
	channel := q.channel
	q.mu.Unlock()
	if channel == nil {
		return fmt.Errorf("RabbitMQ channel is not open")
	}
	return channel.PublishWithContext(ctx, "", q.cfg.Queue, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    jobID,
		Timestamp:    time.Now(),
		Body:         body,
	})
}

// Consume delivers job IDs until ctx is cancelled, reconnecting if the broker
// drops the connection.
func (q *RabbitQueue) Consume(ctx context.Context, handler func(context.Context, string) error) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := q.consumeOnce(ctx, handler); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			q.log.Warn("RabbitMQ consumer stopped; reconnecting", "error", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
			}
			if err := q.connect(); err != nil {
				q.log.Warn("cannot reconnect to RabbitMQ", "error", err)
			}
		}
	}
}

func (q *RabbitQueue) consumeOnce(ctx context.Context, handler func(context.Context, string) error) error {
	q.mu.Lock()
	channel := q.channel
	q.mu.Unlock()
	if channel == nil {
		return fmt.Errorf("RabbitMQ channel is not open")
	}

	deliveries, err := channel.Consume(q.cfg.Queue, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume: %w", err)
	}
	closed := channel.NotifyClose(make(chan *amqp.Error, 1))

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-closed:
			return fmt.Errorf("channel closed: %v", err)
		case delivery, ok := <-deliveries:
			if !ok {
				return fmt.Errorf("delivery channel closed")
			}
			var msg message
			if err := json.Unmarshal(delivery.Body, &msg); err != nil || msg.JobID == "" {
				q.log.Warn("discarding malformed job message", "error", err)
				_ = delivery.Nack(false, false) // straight to the dead letter queue
				continue
			}
			// Acknowledge before running. These jobs execute real commands on
			// a real machine, so at-most-once is the safe choice: a redelivery
			// after a crash could run `npm install` or a migration twice.
			if err := delivery.Ack(false); err != nil {
				q.log.Warn("cannot acknowledge job", "job_id", msg.JobID, "error", err)
			}
			if err := handler(ctx, msg.JobID); err != nil {
				q.log.Error("job handler failed", "job_id", msg.JobID, "error", err)
			}
		}
	}
}

// Close shuts the connection down.
func (q *RabbitQueue) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil
	}
	q.closed = true
	if q.channel != nil {
		_ = q.channel.Close()
	}
	if q.conn != nil {
		return q.conn.Close()
	}
	return nil
}
