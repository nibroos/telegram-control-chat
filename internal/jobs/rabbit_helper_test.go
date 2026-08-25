package jobs

import amqp "github.com/rabbitmq/amqp091-go"

// amqpPublishing builds a raw message, used by tests to inject a body the
// consumer is expected to reject.
func amqpPublishing(body string) amqp.Publishing {
	return amqp.Publishing{ContentType: "application/json", Body: []byte(body)}
}
