//go:build integration

package postgres

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
	"payment-processing-platform/internal/infrastructure/system"
	"payment-processing-platform/internal/infrastructure/webhook"
)

const testSecret = "integration-secret"

// seedFinal creates a payment with a callback_url, walks it to APPROVED and
// records its webhook delivery through Finalize.
func seedFinal(t *testing.T, repo *Repository, url string) (*domain.Payment, application.WebhookDelivery) {
	t.Helper()
	ctx := context.Background()
	p := newPayment(t)
	p.CallbackURL = url
	if _, _, created, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := p.StartProcessing(now); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.UpdateStatus(ctx, p, domain.StatusPending); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if err := p.Approve(now); err != nil {
		t.Fatal(err)
	}
	id, _ := uuid.NewV7()
	d := application.WebhookDelivery{
		ID: id.String(), PaymentID: p.ID, Type: "payment.approved", URL: url,
		Payload: []byte(`{"id":"` + id.String() + `",  "type":"payment.approved"}`), NextAttemptAt: now.Add(-time.Second),
	}
	if ok, err := repo.Finalize(ctx, p, domain.StatusProcessing, &d); err != nil || !ok {
		t.Fatalf("finalize ok=%v err=%v", ok, err)
	}
	return p, d
}

type deliveryRow struct {
	status, payload, url string
	attempts             int
	lastStatus           *int
	lastError            *string
	deliveredAt          *time.Time
	nextAttemptAt        time.Time
}

func rowOf(t *testing.T, pool *pgxpool.Pool, id string) deliveryRow {
	t.Helper()
	var r deliveryRow
	err := pool.QueryRow(context.Background(), `
		SELECT status, payload, url, attempts, last_status, last_error, delivered_at, next_attempt_at
		FROM webhook_deliveries WHERE id = $1`, id).
		Scan(&r.status, &r.payload, &r.url, &r.attempts, &r.lastStatus, &r.lastError, &r.deliveredAt, &r.nextAttemptAt)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func countFor(t *testing.T, pool *pgxpool.Pool, paymentID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM webhook_deliveries WHERE payment_id = $1`, paymentID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFinalizeWritesStateAndDeliveryTogether(t *testing.T) {
	repo, pool := newRepo(t)
	ctx := context.Background()
	p, d := seedFinal(t, repo, "http://receiver.test/hook")

	got, err := repo.GetByID(ctx, p.ID)
	if err != nil || got.Status != domain.StatusApproved || got.CallbackURL != "http://receiver.test/hook" {
		t.Fatalf("payment = %+v err=%v", got, err)
	}
	r := rowOf(t, pool, d.ID)
	// The payload is stored byte for byte (odd spacing included): the signature covers it.
	if r.status != "pending" || r.attempts != 0 || r.payload != string(d.Payload) || r.url != d.URL {
		t.Fatalf("row = %+v", r)
	}
}

func TestCreateWithoutCallbackStoresNull(t *testing.T) {
	repo, pool := newRepo(t)
	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(context.Background(), testMerchant, p, uuid.NewString(), "h"); err != nil {
		t.Fatal(err)
	}
	var isNull bool
	if err := pool.QueryRow(context.Background(), `SELECT callback_url IS NULL FROM payments WHERE id = $1`, p.ID).Scan(&isNull); err != nil || !isNull {
		t.Fatalf("isNull=%v err=%v", isNull, err)
	}
}

// If the delivery insert fails, the status change must roll back with it.
func TestFinalizeIsAtomicWithDelivery(t *testing.T) {
	repo, pool := newRepo(t)
	ctx := context.Background()
	p := newPayment(t)
	p.CallbackURL = "http://receiver.test/hook"
	if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p.StartProcessing(now) //nolint:errcheck
	if _, err := repo.UpdateStatus(ctx, p, domain.StatusPending); err != nil {
		t.Fatal(err)
	}

	for _, stmt := range []string{
		`CREATE FUNCTION test_webhook_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom'; END $$`,
		`CREATE TRIGGER test_webhook_fail BEFORE INSERT ON webhook_deliveries FOR EACH ROW EXECUTE FUNCTION test_webhook_fail()`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	dropped := false
	drop := func() {
		if !dropped {
			dropped = true
			pool.Exec(ctx, `DROP TRIGGER test_webhook_fail ON webhook_deliveries`) //nolint:errcheck
			pool.Exec(ctx, `DROP FUNCTION test_webhook_fail()`)                    //nolint:errcheck
		}
	}
	t.Cleanup(drop)

	p.Approve(now) //nolint:errcheck
	id, _ := uuid.NewV7()
	_, err := repo.Finalize(ctx, p, domain.StatusProcessing, &application.WebhookDelivery{
		ID: id.String(), PaymentID: p.ID, Type: "payment.approved", URL: p.CallbackURL, Payload: []byte("{}"), NextAttemptAt: now})
	if err == nil {
		t.Fatal("want the trigger's error")
	}
	drop()
	if got, _ := repo.GetByID(ctx, p.ID); got.Status != domain.StatusProcessing {
		t.Fatalf("status = %s, want PROCESSING (rolled back)", got.Status)
	}
	if n := countFor(t, pool, p.ID); n != 0 {
		t.Fatalf("deliveries = %d", n)
	}
}

func TestReprocessingDoesNotDuplicateDelivery(t *testing.T) {
	repo, pool := newRepo(t)
	ctx := context.Background()
	p, d := seedFinal(t, repo, "http://receiver.test/hook")

	// Same transition again: the compare-and-set fails and nothing is written.
	id2, _ := uuid.NewV7()
	d2 := d
	d2.ID = id2.String()
	if ok, err := repo.Finalize(ctx, p, domain.StatusProcessing, &d2); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	// Even if the payment were forced back to PROCESSING, the unique
	// (payment, type) constraint keeps a single event, with the original id.
	if _, err := pool.Exec(ctx, `UPDATE payments SET status = 'PROCESSING' WHERE id = $1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.Finalize(ctx, p, domain.StatusProcessing, &d2); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if n := countFor(t, pool, p.ID); n != 1 {
		t.Fatalf("deliveries = %d, want 1", n)
	}
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM webhook_deliveries WHERE payment_id = $1`, p.ID).Scan(&id); err != nil || id != d.ID {
		t.Fatalf("id = %s, want the original %s (err=%v)", id, d.ID, err)
	}
}

func newDispatcher(pool *pgxpool.Pool, maxAttempts int, backoffBase time.Duration) *application.DispatchWebhooks {
	return application.NewDispatchWebhooks(NewWebhooks(pool), webhook.NewSender(2*time.Second), system.Clock{},
		application.Backoff{Base: backoffBase, Max: backoffBase}, maxAttempts, 1000, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

type hit struct {
	id, ts, sig string
	body        []byte
}

func TestDispatcherDeliversAndMarksDelivered(t *testing.T) {
	repo, pool := newRepo(t)
	var mu sync.Mutex
	var hits []hit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, hit{r.Header.Get(webhook.HeaderID), r.Header.Get(webhook.HeaderTimestamp), r.Header.Get(webhook.HeaderSignature), body})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	_, d := seedFinal(t, repo, srv.URL)
	uc := newDispatcher(pool, 3, time.Hour)

	for i := 0; i < 2; i++ { // the second run must find nothing left to send
		if _, _, err := uc.Execute(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 1 {
		t.Fatalf("requests = %d, want 1", len(hits))
	}
	h := hits[0]
	if h.id != d.ID || string(h.body) != string(d.Payload) {
		t.Fatalf("id=%s body=%s", h.id, h.body)
	}
	if err := webhook.Verify(testSecret, h.ts, h.sig, h.body, time.Now(), time.Minute); err != nil {
		t.Fatalf("signature: %v", err)
	}
	r := rowOf(t, pool, d.ID)
	if r.status != "delivered" || r.attempts != 1 || r.deliveredAt == nil || r.lastStatus == nil || *r.lastStatus != 204 || r.lastError != nil {
		t.Fatalf("row = %+v", r)
	}
}

func TestDispatcherRetriesThenFails(t *testing.T) {
	repo, pool := newRepo(t)
	var calls atomic.Int32
	var ids sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		ids.Store(r.Header.Get(webhook.HeaderID), true)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, d := seedFinal(t, repo, srv.URL)
	uc := newDispatcher(pool, 2, time.Hour)
	ctx := context.Background()

	if _, _, err := uc.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, pool, d.ID)
	if r.status != "pending" || r.attempts != 1 || r.lastStatus == nil || *r.lastStatus != 500 || r.lastError == nil || !r.nextAttemptAt.After(time.Now()) {
		t.Fatalf("after 1st failure: %+v", r)
	}
	// Not due: a new run leaves it alone.
	if _, _, err := uc.Execute(ctx); err != nil || calls.Load() != 1 {
		t.Fatalf("calls = %d err=%v", calls.Load(), err)
	}

	if _, err := pool.Exec(ctx, `UPDATE webhook_deliveries SET next_attempt_at = now() - interval '1 second' WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := uc.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if r := rowOf(t, pool, d.ID); r.status != "failed" || r.attempts != 2 {
		t.Fatalf("after exhaustion: %+v", r)
	}
	n := 0
	ids.Range(func(_, _ any) bool { n++; return true })
	if calls.Load() != 2 || n != 1 {
		t.Fatalf("calls = %d, distinct Webhook-Id = %d (want 2 and 1)", calls.Load(), n)
	}
}

func TestTwoDispatchersDoNotTakeTheSameDelivery(t *testing.T) {
	repo, pool := newRepo(t)
	_, d := seedFinal(t, repo, "http://receiver.test/hook")
	store := NewWebhooks(pool)
	ctx := context.Background()

	holding, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var once sync.Once
		store.ProcessDue(ctx, time.Now(), 1000, func(_ context.Context, got application.WebhookDelivery) application.WebhookResult { //nolint:errcheck
			if got.ID == d.ID {
				once.Do(func() { close(holding) })
				<-release // keep the transaction (and the row lock) open
			}
			return application.WebhookResult{Status: application.WebhookDelivered, HTTPStatus: 200}
		})
	}()
	<-holding

	if _, err := store.ProcessDue(ctx, time.Now(), 1000, func(_ context.Context, got application.WebhookDelivery) application.WebhookResult {
		if got.ID == d.ID {
			t.Errorf("second dispatcher received a locked delivery")
		}
		return application.WebhookResult{Status: application.WebhookDelivered, HTTPStatus: 200}
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	wg.Wait()
	if r := rowOf(t, pool, d.ID); r.status != "delivered" || r.attempts != 1 {
		t.Fatalf("row = %+v", r)
	}
}
