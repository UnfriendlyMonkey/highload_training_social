// Package outbox coordinates durable event publication.
package outbox

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type Event struct {
	ID      uuid.UUID
	Type    string
	Payload []byte
}

type Store interface {
	PublishNext(context.Context, func(context.Context, Event) error) (bool, error)
}

type Publisher interface {
	Publish(context.Context, Event) error
}

type Worker struct {
	store     Store
	publisher Publisher
}

func NewWorker(store Store, publisher Publisher) *Worker {
	return &Worker{store: store, publisher: publisher}
}

// Run retries failed publications; the store keeps the event pending on failure.
func (w *Worker) Run(ctx context.Context, reportError func(error)) {
	for ctx.Err() == nil {
		processed, err := w.store.PublishNext(ctx, w.publisher.Publish)
		if err != nil && ctx.Err() == nil && reportError != nil {
			reportError(err)
		}
		if err != nil || !processed {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}
