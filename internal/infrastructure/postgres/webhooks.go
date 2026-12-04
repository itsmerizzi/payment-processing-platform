package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
)

type Webhooks struct {
	pool *pgxpool.Pool
}

func NewWebhooks(pool *pgxpool.Pool) *Webhooks {
	return &Webhooks{pool: pool}
}

// CountPending feeds the webhook_deliveries_pending gauge.
func (w *Webhooks) CountPending(ctx context.Context) (int64, error) {
	var n int64
	err := w.pool.QueryRow(ctx, `SELECT count(*) FROM webhook_deliveries WHERE status = 'pending'`).Scan(&n)
	return n, err
}

// ProcessDue locks the due rows with FOR UPDATE SKIP LOCKED, like the outbox:
// several dispatchers can run at once and each skips what the others hold. The
// locks last until commit, so a crashed dispatcher releases its rows and they
// are sent again (at-least-once). Deliveries run one after the other inside the
// transaction, so a batch lasts at most limit times the sender's timeout.
func (w *Webhooks) ProcessDue(ctx context.Context, now time.Time, limit int, handle func(context.Context, application.WebhookDelivery) application.WebhookResult) (int, error) {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	rows, err := tx.Query(ctx, `
		SELECT d.id::text, d.payment_id::text, d.event_type, d.url, d.payload, d.attempts, d.next_attempt_at, m.webhook_secret
		FROM webhook_deliveries d
		JOIN payments p ON p.id = d.payment_id
		JOIN merchants m ON m.id = p.merchant_id
		WHERE d.status = 'pending' AND d.next_attempt_at <= $1
		ORDER BY d.next_attempt_at, d.id
		LIMIT $2
		FOR UPDATE OF d SKIP LOCKED`, now, limit)
	if err != nil {
		return 0, err
	}
	var due []application.WebhookDelivery
	for rows.Next() {
		var d application.WebhookDelivery
		var payload string
		if err := rows.Scan(&d.ID, &d.PaymentID, &d.Type, &d.URL, &payload, &d.Attempts, &d.NextAttemptAt, &d.Secret); err != nil {
			rows.Close()
			return 0, err
		}
		d.Payload = []byte(payload)
		due = append(due, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, d := range due {
		res := handle(ctx, d)
		next := res.NextAttemptAt
		if res.Status != application.WebhookPending {
			next = d.NextAttemptAt // unused once the row leaves the pending index
		}
		if _, err := tx.Exec(ctx, `
			UPDATE webhook_deliveries SET
				status = $2, attempts = attempts + 1, next_attempt_at = $3,
				last_status = NULLIF($4, 0), last_error = NULLIF($5, ''),
				delivered_at = CASE WHEN $2 = 'delivered' THEN $6::timestamptz END
			WHERE id = $1`,
			d.ID, res.Status, next, res.HTTPStatus, res.Error, now); err != nil {
			return 0, err
		}
	}
	return len(due), tx.Commit(ctx)
}
