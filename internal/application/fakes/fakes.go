// Package fakes has in-memory test doubles for the application ports.
package fakes

import (
	"context"
	"fmt"
	"sync"
	"time"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
)

type entry struct {
	p    *domain.Payment
	hash string
}

type Repo struct {
	mu    sync.Mutex
	byKey map[[2]string]entry // (merchant, idempotency key)
	byID  map[string]*domain.Payment
	owner map[string]string // payment id -> merchant id

	Deliveries []application.WebhookDelivery // recorded by Finalize
}

func NewRepo() *Repo {
	return &Repo{byKey: map[[2]string]entry{}, byID: map[string]*domain.Payment{}, owner: map[string]string{}}
}

func (r *Repo) CreateIdempotent(_ context.Context, merchantID string, p *domain.Payment, key, hash string) (*domain.Payment, string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.byKey[[2]string{merchantID, key}]; ok {
		return e.p, e.hash, false, nil
	}
	r.byKey[[2]string{merchantID, key}] = entry{p, hash}
	r.owner[p.ID] = merchantID
	r.byID[p.ID] = p
	return p, hash, true, nil
}

// Get hides payments of other merchants, like the database implementation.
func (r *Repo) Get(ctx context.Context, merchantID, id string) (*domain.Payment, error) {
	r.mu.Lock()
	own := r.owner[id]
	r.mu.Unlock()
	if own != merchantID {
		return nil, application.ErrNotFound
	}
	return r.GetByID(ctx, id)
}

func (r *Repo) GetByID(_ context.Context, id string) (*domain.Payment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.byID[id]; ok {
		cp := *p // a copy, like a database read: callers must not mutate stored state
		return &cp, nil
	}
	return nil, application.ErrNotFound
}

func (r *Repo) UpdateStatus(_ context.Context, p *domain.Payment, from domain.Status) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, ok := r.byID[p.ID]
	if !ok || stored.Status != from {
		return false, nil
	}
	stored.Status, stored.UpdatedAt = p.Status, p.UpdatedAt
	return true, nil
}

// Finalize is UpdateStatus plus recording the delivery, keyed like the table's
// unique constraint (payment, type).
func (r *Repo) Finalize(ctx context.Context, p *domain.Payment, from domain.Status, d *application.WebhookDelivery) (bool, error) {
	ok, err := r.UpdateStatus(ctx, p, from)
	if err != nil || !ok || d == nil {
		return ok, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.Deliveries {
		if e.PaymentID == d.PaymentID && e.Type == d.Type {
			return true, nil
		}
	}
	r.Deliveries = append(r.Deliveries, *d)
	return true, nil
}

// WebhookStore keeps deliveries in memory and applies results like the
// database store does.
type WebhookStore struct {
	Deliveries []application.WebhookDelivery
	Status     []string // parallel to Deliveries
	Results    []application.WebhookResult
}

func NewWebhookStore(ds ...application.WebhookDelivery) *WebhookStore {
	s := &WebhookStore{Deliveries: ds, Status: make([]string, len(ds)), Results: make([]application.WebhookResult, len(ds))}
	for i := range s.Status {
		s.Status[i] = application.WebhookPending
	}
	return s
}

func (s *WebhookStore) ProcessDue(ctx context.Context, now time.Time, limit int, handle func(context.Context, application.WebhookDelivery) application.WebhookResult) (int, error) {
	n := 0
	for i, d := range s.Deliveries {
		if n == limit {
			break
		}
		if s.Status[i] != application.WebhookPending || d.NextAttemptAt.After(now) {
			continue
		}
		res := handle(ctx, d)
		s.Status[i], s.Results[i] = res.Status, res
		s.Deliveries[i].Attempts++
		if res.Status == application.WebhookPending {
			s.Deliveries[i].NextAttemptAt = res.NextAttemptAt
		}
		n++
	}
	return n, nil
}

// WebhookSender answers with Statuses in order (the last one repeats) and
// records the deliveries it was given.
type WebhookSender struct {
	Statuses []int
	Err      error
	Sent     []application.WebhookDelivery
}

func (s *WebhookSender) Send(_ context.Context, d application.WebhookDelivery) (int, error) {
	s.Sent = append(s.Sent, d)
	if s.Err != nil {
		return 0, s.Err
	}
	return s.Statuses[min(len(s.Sent), len(s.Statuses))-1], nil
}

// Provider returns Result, or Err when set, and counts the calls.
type Provider struct {
	Result application.ProviderResult
	Err    error
	Calls  int
}

func (f *Provider) Charge(context.Context, *domain.Payment) (application.ProviderResult, error) {
	f.Calls++
	return f.Result, f.Err
}

// Queue records how messages were settled.
type Queue struct {
	Deleted      int
	Visibility   []time.Duration
	DeadLettered []string // reasons
	DLQErr       error
}

func (q *Queue) Delete(context.Context, application.Message) error { q.Deleted++; return nil }

func (q *Queue) ChangeVisibility(_ context.Context, _ application.Message, d time.Duration) error {
	q.Visibility = append(q.Visibility, d)
	return nil
}

func (q *Queue) DeadLetter(_ context.Context, _ application.Message, reason string) error {
	if q.DLQErr != nil {
		return q.DLQErr
	}
	q.DeadLettered = append(q.DeadLettered, reason)
	return nil
}

// Len is the number of stored payments.
func (r *Repo) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byID)
}

// SeqIDs returns "id-1", "id-2", ...
type SeqIDs struct {
	mu sync.Mutex
	n  int
}

func (s *SeqIDs) NewID() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return fmt.Sprintf("id-%d", s.n), nil
}

type FixedClock time.Time

func (c FixedClock) Now() time.Time { return time.Time(c) }
