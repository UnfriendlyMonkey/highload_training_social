package broker

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/outbox"
	"github.com/google/uuid"
)

// TEST_FEED_AMQP_URL must point to an isolated broker.
func TestConsumerRetriesFailedDelivery(t *testing.T) {
	url := os.Getenv("TEST_FEED_AMQP_URL")
	if url == "" {
		t.Skip("TEST_FEED_AMQP_URL is not set")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	event := outbox.Event{ID: uuid.New(), Type: PostCreatedRoutingKey, Payload: []byte(`{"post_id":"retry"}`)}
	if err := NewPublisher(url).Publish(ctx, event); err != nil {
		close(done)
		t.Fatal(err)
	}
	attempts := make(chan string, 2)
	go func() {
		defer close(done)
		count := 0
		RunConsumer(ctx, url, func(_ context.Context, payload []byte) error {
			count++
			attempts <- string(payload)
			if count == 1 {
				return errors.New("temporary error")
			}
			return nil
		}, nil)
	}()
	for i := 0; i < 2; i++ {
		select {
		case got := <-attempts:
			if got != string(event.Payload) {
				t.Fatalf("attempt %d: %s", i, got)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("message was not retried")
		}
	}
}
