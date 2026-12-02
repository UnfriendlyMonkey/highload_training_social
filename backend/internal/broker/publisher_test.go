package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/UnfriendlyMonkey/hsn/internal/api/http/dto"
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

func TestNotifyPostRabbitMQ(t *testing.T) {
	url := os.Getenv("TEST_OUTBOX_AMQP_URL")
	if url == "" {
		t.Skip("TEST_OUTBOX_AMQP_URL is not set")
	}
	if err := Initialize(url); err != nil {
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
	recipient, other := uuid.New(), uuid.New()
	var queues []string
	for _, key := range []uuid.UUID{recipient, recipient, other} {
		q, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ch.QueueBind(q.Name, key.String(), NotificationsExchange, false, nil); err != nil {
			t.Fatal(err)
		}
		queues = append(queues, q.Name)
	}
	post := dto.PostPosted{PostID: uuid.NewString(), PostText: "hello", AuthorUserID: uuid.NewString()}
	publisher := NewPublisher(url)
	if err := publisher.NotifyPost(context.Background(), recipient, post); err != nil {
		t.Fatal(err)
	}
	for i, queue := range queues {
		message, ok, err := ch.Get(queue, true)
		if err != nil || ok != (i < 2) {
			t.Fatalf("queue %d: ok=%v err=%v", i, ok, err)
		}
		if !ok {
			continue
		}
		var got dto.PostPosted
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(message.Body, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(message.Body, &fields); err != nil {
			t.Fatal(err)
		}
		if got != post || len(fields) != 3 || message.RoutingKey != recipient.String() || message.ContentType != "application/json" {
			t.Fatalf("unexpected notification: %s (%s)", message.Body, message.RoutingKey)
		}
	}
	if err := publisher.NotifyPost(context.Background(), uuid.New(), post); err != nil {
		t.Fatalf("offline recipient: %v", err)
	}
}
