package broker

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/UnfriendlyMonkey/hsn/internal/outbox"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// TEST_OUTBOX_AMQP_URL must point to an isolated broker: this consumes feed.jobs.
func TestPublishRabbitMQ(t *testing.T) {
	url := os.Getenv("TEST_OUTBOX_AMQP_URL")
	if url == "" {
		t.Skip("TEST_OUTBOX_AMQP_URL is not set")
	}
	event := outbox.Event{ID: uuid.New(), Type: PostCreatedRoutingKey, Payload: []byte(`{"post_id":"test"}`)}
	if err := NewPublisher(url).Publish(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	msg, ok, err := ch.Get(JobsQueue, false)
	if err != nil || !ok {
		t.Fatalf("get message: ok=%v err=%v", ok, err)
	}
	if msg.MessageId != event.ID.String() || msg.Type != event.Type || msg.ContentType != "application/json" || msg.DeliveryMode != amqp.Persistent || !bytes.Equal(msg.Body, event.Payload) {
		t.Fatalf("unexpected message: %+v", msg)
	}
	if err := msg.Ack(false); err != nil {
		t.Fatal(err)
	}
}
