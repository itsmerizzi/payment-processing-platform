// Package postgres implements application.PaymentRepository with pgx.
package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
)

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

const selectCols = `id::text, amount_cents, currency, status, callback_url, created_at, updated_at`

func scan(row pgx.Row, extra ...any) (*domain.Payment, error) {
	var p domain.Payment
	var status string
	var callback *string // NULL when there is no webhook
	dest := append([]any{&p.ID, &p.AmountCents, &p.Currency, &status, &callback, &p.CreatedAt, &p.UpdatedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	p.Status = domain.Status(status)
	if callback != nil {
		p.CallbackURL = *callback
	}
	return &p, nil
}

// CreateIdempotent relies on the UNIQUE constraint on (merchant_id, idempotency_key): concurrent
// inserts with the same key serialize in the database and only one inserts a row.
// The payment.created outbox event is written in the same transaction, and only
// when this call created the payment.
func (r *Repository) CreateIdempotent(ctx context.Context, merchantID string, p *domain.Payment, key, requestHash string) (*domain.Payment, string, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, "", false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	tag, err := tx.Exec(ctx, `
		INSERT INTO payments (id, merchant_id, idempotency_key, request_hash, amount_cents, currency, status, callback_url, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10)
		ON CONFLICT (merchant_id, idempotency_key) DO NOTHING`,
		p.ID, merchantID, key, requestHash, p.AmountCents, p.Currency, string(p.Status), p.CallbackURL, p.CreatedAt, p.UpdatedAt)
	if err != nil {
		return nil, "", false, err
	}
	if tag.RowsAffected() == 1 {
		payload, err := json.Marshal(application.PaymentEvent{PaymentID: p.ID})
		if err != nil {
			return nil, "", false, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO outbox (aggregate_id, event_type, payload, created_at)
			VALUES ($1, $2, $3, $4)`,
			p.ID, application.EventPaymentCreated, payload, p.CreatedAt); err != nil {
			return nil, "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, "", false, err
		}
		return p, requestHash, true, nil
	}
	var storedHash string
	stored, err := scan(tx.QueryRow(ctx,
		`SELECT `+selectCols+`, request_hash FROM payments WHERE merchant_id = $1 AND idempotency_key = $2`, merchantID, key), &storedHash)
	if err != nil {
		return nil, "", false, err
	}
	return stored, storedHash, false, nil
}

func (r *Repository) UpdateStatus(ctx context.Context, p *domain.Payment, from domain.Status) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE payments SET status = $1, updated_at = $2 WHERE id = $3 AND status = $4`,
		string(p.Status), p.UpdatedAt, p.ID, string(from))
	return tag.RowsAffected() == 1, err
}

// Finalize does the compare-and-set and the webhook insert in one transaction.
func (r *Repository) Finalize(ctx context.Context, p *domain.Payment, from domain.Status, d *application.WebhookDelivery) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	tag, err := tx.Exec(ctx,
		`UPDATE payments SET status = $1, updated_at = $2 WHERE id = $3 AND status = $4`,
		string(p.Status), p.UpdatedAt, p.ID, string(from))
	if err != nil || tag.RowsAffected() != 1 {
		return false, err
	}
	if d != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO webhook_deliveries (id, payment_id, event_type, payload, url, next_attempt_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $6)
			ON CONFLICT (payment_id, event_type) DO NOTHING`,
			d.ID, d.PaymentID, d.Type, string(d.Payload), d.URL, d.NextAttemptAt); err != nil {
			return false, err
		}
	}
	return true, tx.Commit(ctx)
}

// Get hides payments of other merchants behind ErrNotFound.
func (r *Repository) Get(ctx context.Context, merchantID, id string) (*domain.Payment, error) {
	return r.get(ctx, `SELECT `+selectCols+` FROM payments WHERE id = $1 AND merchant_id = $2`, id, merchantID)
}

func (r *Repository) GetByID(ctx context.Context, id string) (*domain.Payment, error) {
	return r.get(ctx, `SELECT `+selectCols+` FROM payments WHERE id = $1`, id)
}

func (r *Repository) get(ctx context.Context, query string, args ...any) (*domain.Payment, error) {
	p, err := scan(r.pool.QueryRow(ctx, query, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, application.ErrNotFound
	}
	return p, err
}
