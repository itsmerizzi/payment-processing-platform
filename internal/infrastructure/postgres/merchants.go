package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
	"payment-processing-platform/internal/infrastructure/apikey"
)

var (
	ErrMerchantNotFound = errors.New("merchant not found")
	ErrKeyNotFound      = errors.New("no active API key matches")
	ErrKeyAmbiguous     = errors.New("more than one active API key matches; use the key id")
)

// Merchants implements application.Authenticator and the admin operations
// (create merchant, issue and revoke keys).
type Merchants struct {
	pool *pgxpool.Pool
}

func NewMerchants(pool *pgxpool.Pool) *Merchants { return &Merchants{pool: pool} }

// Authenticate finds the active keys with the same visible prefix and compares
// the stored hash with the hash of the presented key in constant time. A
// revoked key never matches.
func (m *Merchants) Authenticate(ctx context.Context, key string) (application.Principal, error) {
	if !apikey.WellFormed(key) {
		return application.Principal{}, application.ErrUnauthorized
	}
	prefix, hash := apikey.Prefix(key), apikey.Hash(key)
	rows, err := m.pool.Query(ctx,
		`SELECT merchant_id::text, key_hash FROM api_keys WHERE key_prefix = $1 AND revoked_at IS NULL`, prefix)
	if err != nil {
		return application.Principal{}, err
	}
	defer rows.Close()
	found := ""
	for rows.Next() {
		var merchantID, stored string
		if err := rows.Scan(&merchantID, &stored); err != nil {
			return application.Principal{}, err
		}
		if apikey.Equal(stored, hash) {
			found = merchantID
		}
	}
	if err := rows.Err(); err != nil {
		return application.Principal{}, err
	}
	if found == "" {
		return application.Principal{}, application.ErrUnauthorized
	}
	return application.Principal{MerchantID: found, KeyPrefix: prefix}, nil
}

// CreateMerchant stores the merchant and its first key in one transaction.
func (m *Merchants) CreateMerchant(ctx context.Context, mer *domain.Merchant, webhookSecret, keyID string, k apikey.Key) error {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx,
		`INSERT INTO merchants (id, name, webhook_secret, created_at) VALUES ($1, $2, $3, $4)`,
		mer.ID, mer.Name, webhookSecret, mer.CreatedAt); err != nil {
		return err
	}
	if err := insertKey(ctx, tx, mer.ID, keyID, k, mer.CreatedAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CreateKey adds a key to an existing merchant (ErrMerchantNotFound otherwise).
func (m *Merchants) CreateKey(ctx context.Context, merchantID, keyID string, k apikey.Key, now time.Time) error {
	return insertKey(ctx, m.pool, merchantID, keyID, k, now)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func insertKey(ctx context.Context, db execer, merchantID, keyID string, k apikey.Key, now time.Time) error {
	_, err := db.Exec(ctx,
		`INSERT INTO api_keys (id, merchant_id, key_prefix, key_hash, created_at) VALUES ($1, $2, $3, $4, $5)`,
		keyID, merchantID, k.Prefix, k.Hash, now)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" { // foreign_key_violation
		return ErrMerchantNotFound
	}
	return err
}

// RevokeKey revokes the active key whose id or visible prefix is ref.
func (m *Merchants) RevokeKey(ctx context.Context, ref string, now time.Time) error {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	tag, err := tx.Exec(ctx,
		`UPDATE api_keys SET revoked_at = $2 WHERE revoked_at IS NULL AND (id::text = $1 OR key_prefix = $1)`, ref, now)
	if err != nil {
		return err
	}
	switch tag.RowsAffected() {
	case 0:
		return ErrKeyNotFound
	case 1:
		return tx.Commit(ctx)
	default:
		return fmt.Errorf("%w (%d keys)", ErrKeyAmbiguous, tag.RowsAffected())
	}
}
