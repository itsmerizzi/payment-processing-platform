package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
)

type Outbox struct {
	pool *pgxpool.Pool
}

func NewOutbox(pool *pgxpool.Pool) *Outbox {
	return &Outbox{pool: pool}
}

// DeletePublished removes one small batch of old published rows (served by
// outbox_published_idx) so the table does not grow forever.
func (o *Outbox) DeletePublished(ctx context.Context, before time.Time, limit int) (int, error) {
	tag, err := o.pool.Exec(ctx, `
		DELETE FROM outbox WHERE id IN (
			SELECT id FROM outbox WHERE published_at < $1
			ORDER BY published_at LIMIT $2 FOR UPDATE SKIP LOCKED)`, before, limit)
	return int(tag.RowsAffected()), err
}

// CountPending feeds the outbox_pending_events gauge.
func (o *Outbox) CountPending(ctx context.Context) (int64, error) {
	var n int64
	err := o.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE published_at IS NULL`).Scan(&n)
	return n, err
}

// PublishPending locks pending rows with FOR UPDATE SKIP LOCKED, so several
// publisher instances can run at once and each skips what the others hold.
// The locks last until the transaction ends, so a crashed publisher releases
// its rows and they are sent again (at-least-once).
func (o *Outbox) PublishPending(ctx context.Context, limit int, publish func(context.Context, application.OutboxEvent) error) (int, error) {
	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	rows, err := tx.Query(ctx, `
		SELECT id::text, aggregate_id::text, event_type, payload
		FROM outbox WHERE published_at IS NULL
		ORDER BY created_at, id
		LIMIT $1
		FOR UPDATE SKIP LOCKED`, limit)
	if err != nil {
		return 0, err
	}
	var events []application.OutboxEvent
	for rows.Next() {
		var ev application.OutboxEvent
		if err := rows.Scan(&ev.ID, &ev.AggregateID, &ev.Type, &ev.Payload); err != nil {
			rows.Close()
			return 0, err
		}
		events = append(events, ev)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var sent []string
	var publishErr error
	for _, ev := range events {
		if publishErr = publish(ctx, ev); publishErr != nil {
			break
		}
		sent = append(sent, ev.ID)
	}
	if len(sent) > 0 {
		// Commit what was sent even when a later event failed.
		if _, err := tx.Exec(ctx, `UPDATE outbox SET published_at = now() WHERE id = ANY($1::uuid[])`, sent); err != nil {
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
	}
	return len(sent), publishErr
}
