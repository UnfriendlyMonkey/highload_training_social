package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/UnfriendlyMonkey/hsn/internal/outbox"
)

type OutboxRepo struct{ cluster *Cluster }

func NewOutboxRepo(cluster *Cluster) *OutboxRepo { return &OutboxRepo{cluster: cluster} }

// PublishNext holds a row lock through the broker confirmation. A crash after
// confirmation but before commit can result in a duplicate with the same ID.
func (r *OutboxRepo) PublishNext(ctx context.Context, publish func(context.Context, outbox.Event) error) (bool, error) {
	tx, err := r.cluster.Master().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var event outbox.Event
	err = tx.QueryRowContext(ctx, `SELECT id, event_type, payload FROM outbox_events
		WHERE published_at IS NULL ORDER BY created_at, id FOR UPDATE SKIP LOCKED LIMIT 1`).Scan(&event.ID, &event.Type, &event.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("select outbox event: %w", err)
	}
	if err = publish(ctx, event); err != nil {
		return false, fmt.Errorf("publish outbox event %s: %w", event.ID, err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE outbox_events SET published_at = now() WHERE id = $1`, event.ID); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
