//go:build integration

package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
	"payment-processing-platform/internal/infrastructure/apikey"
)

// newMerchant creates a merchant with one key and returns its id and the key.
func newMerchant(t *testing.T, m *Merchants, name string) (string, apikey.Key) {
	t.Helper()
	id, _ := uuid.NewV7()
	kid, _ := uuid.NewV7()
	k, err := apikey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	mer, err := domain.NewMerchant(id.String(), name, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.CreateMerchant(context.Background(), mer, "secret-"+name, kid.String(), k); err != nil {
		t.Fatal(err)
	}
	return id.String(), k
}

func TestAuthenticate(t *testing.T) {
	_, pool := newRepo(t)
	m := NewMerchants(pool)
	ctx := context.Background()
	id, k := newMerchant(t, m, "shop")

	p, err := m.Authenticate(ctx, k.Plain)
	if err != nil || p.MerchantID != id || p.KeyPrefix != k.Prefix {
		t.Fatalf("p=%+v err=%v", p, err)
	}

	other, _ := apikey.Generate()
	for name, key := range map[string]string{
		"unknown":         other.Plain,
		"malformed":       "ppp_sk_short",
		"empty":           "",
		"same prefix":     k.Plain[:len(k.Plain)-3] + "AAA", // right prefix, wrong rest
		"hash as a key":   k.Hash,
		"prefix as a key": k.Prefix,
	} {
		if _, err := m.Authenticate(ctx, key); !errors.Is(err, application.ErrUnauthorized) {
			t.Errorf("%s: err = %v, want ErrUnauthorized", name, err)
		}
	}

	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE key_hash = $1 AND key_prefix = $2 AND $3 NOT IN (key_hash, key_prefix)`, k.Hash, k.Prefix, k.Plain).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("only the hash may be stored: %d %v", stored, err)
	}
}

func TestRevokedKeyIsRefused(t *testing.T) {
	_, pool := newRepo(t)
	m := NewMerchants(pool)
	ctx := context.Background()
	_, k := newMerchant(t, m, "shop")

	if err := m.RevokeKey(ctx, k.Prefix, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Authenticate(ctx, k.Plain); !errors.Is(err, application.ErrUnauthorized) {
		t.Fatalf("revoked key: err = %v, want ErrUnauthorized", err)
	}
	if err := m.RevokeKey(ctx, k.Prefix, time.Now()); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("revoking twice: err = %v, want ErrKeyNotFound", err)
	}
}

func TestSecondKeyAndRevokeByID(t *testing.T) {
	_, pool := newRepo(t)
	m := NewMerchants(pool)
	ctx := context.Background()
	id, k1 := newMerchant(t, m, "shop")

	k2, _ := apikey.Generate()
	kid, _ := uuid.NewV7()
	if err := m.CreateKey(ctx, id, kid.String(), k2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := m.RevokeKey(ctx, kid.String(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Authenticate(ctx, k2.Plain); !errors.Is(err, application.ErrUnauthorized) {
		t.Fatalf("revoked second key still works: %v", err)
	}
	if _, err := m.Authenticate(ctx, k1.Plain); err != nil {
		t.Fatalf("first key must keep working: %v", err)
	}

	ghost, _ := uuid.NewV7()
	k3, _ := apikey.Generate()
	if err := m.CreateKey(ctx, ghost.String(), ghost.String(), k3, time.Now()); !errors.Is(err, ErrMerchantNotFound) {
		t.Fatalf("key for a missing merchant: %v", err)
	}
}

func TestSameIdempotencyKeyInTwoMerchantsCreatesTwoPayments(t *testing.T) {
	repo, pool := newRepo(t)
	m := NewMerchants(pool)
	ctx := context.Background()
	a, _ := newMerchant(t, m, "a")
	b, _ := newMerchant(t, m, "b")

	pa, pb := newPayment(t), newPayment(t)
	if _, _, created, err := repo.CreateIdempotent(ctx, a, pa, "same-key", "h"); err != nil || !created {
		t.Fatalf("a: created=%v err=%v", created, err)
	}
	if _, _, created, err := repo.CreateIdempotent(ctx, b, pb, "same-key", "h"); err != nil || !created {
		t.Fatalf("b: created=%v err=%v", created, err)
	}
	// A replay inside one merchant still returns that merchant's payment.
	stored, _, created, err := repo.CreateIdempotent(ctx, a, newPayment(t), "same-key", "h")
	if err != nil || created || stored.ID != pa.ID {
		t.Fatalf("replay: stored=%+v created=%v err=%v", stored, created, err)
	}
}

func TestMerchantCannotReadAnotherMerchantsPayment(t *testing.T) {
	repo, pool := newRepo(t)
	m := NewMerchants(pool)
	ctx := context.Background()
	a, _ := newMerchant(t, m, "a")
	b, _ := newMerchant(t, m, "b")
	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(ctx, a, p, "k", "h"); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.Get(ctx, b, p.ID); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("b reads a's payment: err = %v, want ErrNotFound", err)
	}
	if got, err := repo.Get(ctx, a, p.ID); err != nil || got.ID != p.ID {
		t.Fatalf("owner: %+v %v", got, err)
	}
}

func TestWebhookIsSignedWithTheOwnersSecret(t *testing.T) {
	repo, pool := newRepo(t)
	m := NewMerchants(pool)
	ctx := context.Background()
	a, _ := newMerchant(t, m, "a") // webhook secret "secret-a"

	p := newPayment(t)
	p.CallbackURL = "http://example.invalid/x"
	if _, _, _, err := repo.CreateIdempotent(ctx, a, p, "k", "h"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := p.StartProcessing(now); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.UpdateStatus(ctx, p, domain.StatusPending); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := p.Approve(now); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.Finalize(ctx, p, domain.StatusProcessing, &application.WebhookDelivery{
		ID: uuid.NewString(), PaymentID: p.ID, Type: "payment.approved", URL: p.CallbackURL, Payload: []byte("{}"), NextAttemptAt: now,
	}); err != nil || !ok {
		t.Fatal(ok, err)
	}

	var secret string
	if _, err := NewWebhooks(pool).ProcessDue(ctx, now, 10, func(_ context.Context, d application.WebhookDelivery) application.WebhookResult {
		secret = d.Secret
		return application.WebhookResult{Status: application.WebhookDelivered}
	}); err != nil {
		t.Fatal(err)
	}
	if secret != "secret-a" {
		t.Fatalf("delivery secret = %q, want the owner's", secret)
	}
}

// TestMigrationWithLegacyData rolls migration 6 back by hand, inserts a payment
// the way an old dev volume has it, applies migration 6 again and checks the
// payment went to the "legacy" merchant and that uniqueness is now per merchant.
func TestMigrationWithLegacyData(t *testing.T) {
	_, pool := newRepo(t) // also guards: the database name must end in _test
	ctx := context.Background()
	run := func(file string) {
		t.Helper()
		sql, err := os.ReadFile("../../../migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil { // no arguments: simple protocol, several statements
			t.Fatalf("%s: %v", file, err)
		}
	}
	if _, err := pool.Exec(ctx, `TRUNCATE payments, outbox, webhook_deliveries, api_keys, merchants`); err != nil {
		t.Fatal(err)
	}
	run("000006_create_merchants.down.sql")
	t.Cleanup(func() { // leave the schema as the other tests expect it, even if this one fails
		if _, err := pool.Exec(context.Background(), `SELECT 1 FROM merchants LIMIT 0`); err != nil {
			run("000006_create_merchants.up.sql")
		}
	})

	old := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO payments (id, idempotency_key, request_hash, amount_cents, currency, status, created_at, updated_at)
		VALUES ($1, 'old-key', 'h', 100, 'BRL', 'APPROVED', now(), now())`, old); err != nil {
		t.Fatal(err)
	}
	run("000006_create_merchants.up.sql")

	var merchant, name, secret string
	if err := pool.QueryRow(ctx, `SELECT m.id::text, m.name, m.webhook_secret FROM payments p JOIN merchants m ON m.id = p.merchant_id WHERE p.id = $1`, old).Scan(&merchant, &name, &secret); err != nil {
		t.Fatalf("old payment lost its merchant: %v", err)
	}
	if name != "legacy" || len(secret) < 32 {
		t.Fatalf("merchant = %q, secret length %d", name, len(secret))
	}
	// The key is taken for the legacy merchant only.
	r := NewRepository(pool)
	if _, _, created, err := r.CreateIdempotent(ctx, merchant, newPayment(t), "old-key", "h"); err != nil || created {
		t.Fatalf("legacy replay: created=%v err=%v", created, err)
	}
	other, _ := uuid.NewV7()
	if _, err := pool.Exec(ctx, `INSERT INTO merchants (id, name, webhook_secret, created_at) VALUES ($1, 'other', 's', now())`, other.String()); err != nil {
		t.Fatal(err)
	}
	if _, _, created, err := r.CreateIdempotent(ctx, other.String(), newPayment(t), "old-key", "h"); err != nil || !created {
		t.Fatalf("same key, other merchant: created=%v err=%v", created, err)
	}
}
