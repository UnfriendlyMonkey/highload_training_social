package outbox

import (
	"context"
	"errors"
	"testing"
	"time"
)

type testStore struct{ event Event }

func (s testStore) PublishNext(ctx context.Context, publish func(context.Context, Event) error) (bool, error) {
	if err := publish(ctx, s.event); err != nil {
		return false, err
	}
	return true, nil
}

type retryPublisher struct{ attempts chan Event }

func (p retryPublisher) Publish(_ context.Context, event Event) error {
	p.attempts <- event
	return errors.New("unavailable")
}

func TestWorkerRetriesAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := make(chan Event, 2)
	done := make(chan struct{})
	go func() { NewWorker(testStore{}, retryPublisher{attempts}).Run(ctx, nil); close(done) }()
	for i := 0; i < 2; i++ {
		select {
		case <-attempts:
		case <-time.After(4 * time.Second):
			t.Fatal("publisher was not retried")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop")
	}
}
