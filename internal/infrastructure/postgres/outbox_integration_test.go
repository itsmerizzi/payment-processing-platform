//go:build integration

package postgres

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
)

func outboxCount(t *testing.T, pool *pgxpool.Pool, id string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox WHERE aggregate_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func isPublished(t *testing.T, pool *pgxpool.Pool, id string) bool {
	t.Helper()
	var published bool
	if err := pool.QueryRow(context.Background(), `SELECT bool_and(published_at IS NOT NULL) FROM outbox WHERE aggregate_id = $1`, id).Scan(&published); err != nil {
		t.Fatal(err)
	}
	return published
}

func TestCreateWritesOutboxEventOnce(t *testing.T) {
	repo, pool := newRepo(t)
	ctx := context.Background()
	key := uuid.NewString()
	p := newPayment(t)

	if _, _, created, err := repo.CreateIdempotent(ctx, testMerchant, p, key, "h"); err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	var typ, payload string
	if err := pool.QueryRow(ctx, `SELECT event_type, payload::text FROM outbox WHERE aggregate_id = $1`, p.ID).Scan(&typ, &payload); err != nil {
		t.Fatal(err)
	}
	if typ != "payment.created" || payload != `{"payment_id": "`+p.ID+`"}` {
		t.Fatalf("event = %s %s", typ, payload)
	}

	// Replay with the same key: no new payment, no new event.
	if _, _, created, err := repo.CreateIdempotent(ctx, testMerchant, newPayment(t), key, "h"); err != nil || created {
		t.Fatalf("replay created=%v err=%v", created, err)
	}
	if n := outboxCount(t, pool, p.ID); n != 1 {
		t.Fatalf("events = %d, want 1", n)
	}
}

// If the outbox insert fails, the payment insert must roll back with it.
func TestCreateIsAtomicWithOutbox(t *testing.T) {
	repo, pool := newRepo(t)
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE FUNCTION test_outbox_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom'; END $$`,
		`CREATE TRIGGER test_outbox_fail BEFORE INSERT ON outbox FOR EACH ROW EXECUTE FUNCTION test_outbox_fail()`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		pool.Exec(ctx, `DROP TRIGGER test_outbox_fail ON outbox`) //nolint:errcheck
		pool.Exec(ctx, `DROP FUNCTION test_outbox_fail()`)        //nolint:errcheck
	}
	t.Cleanup(drop)

	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err == nil {
		t.Fatal("want error from the failing outbox insert")
	}
	drop()
	if _, err := repo.GetByID(ctx, p.ID); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("payment survived the rollback: err = %v", err)
	}
}

func TestUpdateStatusIsConditional(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := context.Background()
	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
		t.Fatal(err)
	}

	// Two workers read PENDING; the first one wins.
	w1, _ := repo.GetByID(ctx, p.ID)
	w2, _ := repo.GetByID(ctx, p.ID)
	now := time.Now().UTC()
	if err := w1.StartProcessing(now); err != nil {
		t.Fatal(err)
	}
	if err := w2.StartProcessing(now); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.UpdateStatus(ctx, w1, domain.StatusPending); err != nil || !ok {
		t.Fatalf("w1 ok=%v err=%v", ok, err)
	}
	if err := w1.Approve(now); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.UpdateStatus(ctx, w1, domain.StatusProcessing); err != nil || !ok {
		t.Fatalf("w1 approve ok=%v err=%v", ok, err)
	}

	// w2 still believes it is PENDING -> PROCESSING and must not overwrite APPROVED.
	if ok, err := repo.UpdateStatus(ctx, w2, domain.StatusPending); err != nil || ok {
		t.Fatalf("w2 ok=%v err=%v, want ok=false", ok, err)
	}
	got, _ := repo.GetByID(ctx, p.ID)
	if got.Status != domain.StatusApproved {
		t.Fatalf("status = %s, want APPROVED", got.Status)
	}
}

func newOutbox(t *testing.T) (*Outbox, *Repository, *pgxpool.Pool) {
	repo, pool := newRepo(t)
	return NewOutbox(pool), repo, pool
}

func TestPublishPendingMarksPublishedAt(t *testing.T) {
	outbox, repo, pool := newOutbox(t)
	ctx := context.Background()
	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
		t.Fatal(err)
	}

	var sent []application.OutboxEvent
	if _, err := outbox.PublishPending(ctx, 1000, func(_ context.Context, ev application.OutboxEvent) error {
		sent = append(sent, ev)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range sent {
		if ev.AggregateID == p.ID {
			found = true
			if ev.Type != "payment.created" || string(ev.Payload) != `{"payment_id": "`+p.ID+`"}` {
				t.Fatalf("event = %+v", ev)
			}
		}
	}
	if !found || !isPublished(t, pool, p.ID) {
		t.Fatalf("found=%v published=%v", found, isPublished(t, pool, p.ID))
	}

	// Already published: not sent again.
	if _, err := outbox.PublishPending(ctx, 1000, func(_ context.Context, ev application.OutboxEvent) error {
		if ev.AggregateID == p.ID {
			t.Errorf("event %s sent twice", ev.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPublishPendingKeepsEventWhenPublishFails(t *testing.T) {
	outbox, repo, pool := newOutbox(t)
	ctx := context.Background()
	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("queue down")
	_, err := outbox.PublishPending(ctx, 1000, func(_ context.Context, ev application.OutboxEvent) error {
		if ev.AggregateID == p.ID {
			return boom
		}
		return nil
	})
	if !errors.Is(err, boom) || isPublished(t, pool, p.ID) {
		t.Fatalf("err = %v, published = %v; the event must stay pending", err, isPublished(t, pool, p.ID))
	}
}

type flakyPublisher struct {
	failures atomic.Int32 // publishes left to fail
	attempts atomic.Int32
}

func (f *flakyPublisher) Publish(context.Context, application.OutboxEvent) error {
	f.attempts.Add(1)
	if f.failures.Add(-1) >= 0 {
		return errors.New("queue down")
	}
	return nil
}

// The queue being down must neither lose the event nor stop the publisher: it
// retries with backoff and publishes once the queue is back.
func TestPublisherRetriesUntilQueueRecovers(t *testing.T) {
	outbox, repo, pool := newOutbox(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
		t.Fatal(err)
	}
	pub := &flakyPublisher{}
	pub.failures.Store(3)

	done := make(chan struct{})
	go func() {
		defer close(done)
		application.NewPublishOutbox(outbox, pub, 1000).Run(ctx, 10*time.Millisecond,
			application.Backoff{Base: 10 * time.Millisecond, Max: 50 * time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	deadline := time.Now().Add(10 * time.Second)
	for !isPublished(t, pool, p.ID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if !isPublished(t, pool, p.ID) || pub.attempts.Load() < 4 {
		t.Fatalf("published=%v attempts=%d: want the event published after the failures", isPublished(t, pool, p.ID), pub.attempts.Load())
	}
}

// Old published rows are deleted in small batches; recent and pending ones stay.
func TestDeletePublishedKeepsRecentAndPending(t *testing.T) {
	outbox, repo, pool := newOutbox(t)
	ctx := context.Background()
	var old, recent, pending []string
	for i := 0; i < 5; i++ {
		p := newPayment(t)
		if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
			t.Fatal(err)
		}
		switch {
		case i < 3:
			old = append(old, p.ID)
		case i == 3:
			recent = append(recent, p.ID)
		default:
			pending = append(pending, p.ID)
		}
	}
	set := func(ids []string, age time.Duration) {
		if _, err := pool.Exec(ctx, `UPDATE outbox SET published_at = now() - make_interval(secs => $2) WHERE aggregate_id = ANY($1::uuid[])`,
			ids, age.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	set(old, 8*24*time.Hour)
	set(recent, time.Hour)
	cutoff := time.Now().Add(-7 * 24 * time.Hour)

	// A batch of 2 deletes 2 of the 3 old rows, the next one the last.
	for _, want := range []int{2, 1, 0} {
		if n, err := outbox.DeletePublished(ctx, cutoff, 2); err != nil || n != want {
			t.Fatalf("deleted = %d, err = %v, want %d", n, err, want)
		}
	}
	for ids, want := range map[string]int{old[0]: 0, old[2]: 0, recent[0]: 1, pending[0]: 1} {
		if n := outboxCount(t, pool, ids); n != want {
			t.Fatalf("rows for %s = %d, want %d", ids, n, want)
		}
	}
}

// The publisher itself cleans up: Run deletes old published events periodically.
func TestPublisherRunDeletesOldPublishedEvents(t *testing.T) {
	outbox, repo, pool := newOutbox(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldP, newP := newPayment(t), newPayment(t)
	for _, p := range []*domain.Payment{oldP, newP} {
		if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
			t.Fatal(err)
		}
	}
	// oldP's event was published 8 days ago; newP's is still pending (and must stay).
	if _, err := pool.Exec(ctx, `UPDATE outbox SET published_at = now() - interval '8 days' WHERE aggregate_id = $1`, oldP.ID); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		// The publisher below never publishes newP: it fails on purpose, so the row stays pending.
		application.NewPublishOutbox(outbox, failingPublisher{}, 10).WithRetention(7*24*time.Hour, 10*time.Millisecond).
			Run(ctx, 10*time.Millisecond, application.Backoff{Base: 10 * time.Millisecond, Max: 20 * time.Millisecond},
				slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	deadline := time.Now().Add(10 * time.Second)
	for outboxCount(t, pool, oldP.ID) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if outboxCount(t, pool, oldP.ID) != 0 || outboxCount(t, pool, newP.ID) != 1 {
		t.Fatalf("old rows = %d, pending rows = %d; want 0 and 1", outboxCount(t, pool, oldP.ID), outboxCount(t, pool, newP.ID))
	}
}

type failingPublisher struct{}

func (failingPublisher) Publish(context.Context, application.OutboxEvent) error {
	return errors.New("queue down")
}

// Two publishers running at once must not send the same event (SKIP LOCKED).
func TestPublishPendingSkipsLockedRows(t *testing.T) {
	outbox, repo, _ := newOutbox(t)
	ctx := context.Background()
	p := newPayment(t)
	if _, _, _, err := repo.CreateIdempotent(ctx, testMerchant, p, uuid.NewString(), "h"); err != nil {
		t.Fatal(err)
	}

	holding, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var once sync.Once
		outbox.PublishPending(ctx, 1000, func(_ context.Context, ev application.OutboxEvent) error { //nolint:errcheck
			if ev.AggregateID == p.ID {
				once.Do(func() { close(holding) })
				<-release // keep the transaction (and the row lock) open
			}
			return nil
		})
	}()
	<-holding

	if _, err := outbox.PublishPending(ctx, 1000, func(_ context.Context, ev application.OutboxEvent) error {
		if ev.AggregateID == p.ID {
			t.Errorf("second publisher received a locked event")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	wg.Wait()
}
