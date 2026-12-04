package application_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/application/fakes"
	"payment-processing-platform/internal/domain"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Jitter 0 makes the delay exactly half the ceiling: 1s, 2s, 4s, ... halved.
func dispatcher(store *fakes.WebhookStore, sender *fakes.WebhookSender, maxAttempts int) *application.DispatchWebhooks {
	backoff := application.Backoff{Base: 2 * time.Second, Max: time.Minute, Jitter: func() float64 { return 0 }}
	return application.NewDispatchWebhooks(store, sender, fakes.FixedClock(t0), backoff, maxAttempts, 10, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func delivery() application.WebhookDelivery {
	return application.WebhookDelivery{ID: "evt-1", PaymentID: "p1", Type: "payment.approved", URL: "http://x", Payload: []byte("{}"), NextAttemptAt: t0}
}

func TestDispatchSuccessOn2xx(t *testing.T) {
	for _, code := range []int{200, 201, 204} {
		store := fakes.NewWebhookStore(delivery())
		n, _, err := dispatcher(store, &fakes.WebhookSender{Statuses: []int{code}}, 3).Execute(context.Background())
		if err != nil || n != 1 || store.Status[0] != application.WebhookDelivered || store.Results[0].HTTPStatus != code {
			t.Fatalf("code %d: n=%d err=%v status=%s", code, n, err, store.Status[0])
		}
	}
}

func TestDispatchNon2xxReschedulesWithBackoff(t *testing.T) {
	store := fakes.NewWebhookStore(delivery())
	sender := &fakes.WebhookSender{Statuses: []int{500, 503, 200}}
	uc := dispatcher(store, sender, 5)
	ctx := context.Background()

	// 1st failure: retry in 1s (ceiling 2s, jitter 0 -> half).
	uc.Execute(ctx) //nolint:errcheck
	if store.Status[0] != application.WebhookPending || store.Results[0].HTTPStatus != 500 || store.Results[0].Error == "" {
		t.Fatalf("after 1st: %+v", store.Results[0])
	}
	if got := store.Deliveries[0].NextAttemptAt.Sub(t0); got != time.Second {
		t.Fatalf("1st delay = %v, want 1s", got)
	}

	// The clock is fixed, so make the delivery due again by hand.
	store.Deliveries[0].NextAttemptAt = t0
	uc.Execute(ctx) //nolint:errcheck
	if got := store.Deliveries[0].NextAttemptAt.Sub(t0); got != 2*time.Second {
		t.Fatalf("2nd delay = %v, want 2s (backoff grows)", got)
	}

	store.Deliveries[0].NextAttemptAt = t0
	uc.Execute(ctx) //nolint:errcheck
	if store.Status[0] != application.WebhookDelivered || store.Deliveries[0].Attempts != 3 {
		t.Fatalf("status=%s attempts=%d", store.Status[0], store.Deliveries[0].Attempts)
	}
	for _, d := range sender.Sent {
		if d.ID != "evt-1" {
			t.Fatalf("event id changed between attempts: %s", d.ID)
		}
	}
}

func TestDispatchNotDueIsSkipped(t *testing.T) {
	d := delivery()
	d.NextAttemptAt = t0.Add(time.Hour)
	store := fakes.NewWebhookStore(d)
	sender := &fakes.WebhookSender{Statuses: []int{200}}
	if n, _, _ := dispatcher(store, sender, 3).Execute(context.Background()); n != 0 || len(sender.Sent) != 0 {
		t.Fatalf("n=%d sent=%d", n, len(sender.Sent))
	}
}

func TestDispatchExhaustedMarksFailed(t *testing.T) {
	cases := map[string]*fakes.WebhookSender{
		"non-2xx":       {Statuses: []int{500}},
		"network error": {Err: errors.New("connection refused")},
	}
	for name, sender := range cases {
		t.Run(name, func(t *testing.T) {
			store := fakes.NewWebhookStore(delivery())
			uc := dispatcher(store, sender, 3)
			for i := 0; i < 3; i++ {
				store.Deliveries[0].NextAttemptAt = t0
				uc.Execute(context.Background()) //nolint:errcheck
			}
			if store.Status[0] != application.WebhookFailed || store.Deliveries[0].Attempts != 3 || len(sender.Sent) != 3 {
				t.Fatalf("status=%s attempts=%d sent=%d", store.Status[0], store.Deliveries[0].Attempts, len(sender.Sent))
			}
			// A failed delivery is never picked again.
			uc.Execute(context.Background()) //nolint:errcheck
			if len(sender.Sent) != 3 {
				t.Fatalf("sent after failed = %d", len(sender.Sent))
			}
		})
	}
}

func TestDispatchRedirectCountsAsFailure(t *testing.T) {
	store := fakes.NewWebhookStore(delivery())
	dispatcher(store, &fakes.WebhookSender{Statuses: []int{302}}, 3).Execute(context.Background()) //nolint:errcheck
	if store.Status[0] != application.WebhookPending {
		t.Fatalf("status = %s", store.Status[0])
	}
}

func TestWorkerRecordsWebhookWithFinalState(t *testing.T) {
	tests := []struct {
		name     string
		prov     fakes.Provider
		attempt  int
		callback string
		wantType string // empty: no delivery
	}{
		{"approved", fakes.Provider{Result: application.ProviderApproved}, 1, "http://cb/x", "payment.approved"},
		{"declined", fakes.Provider{Result: application.ProviderDeclined}, 1, "http://cb/x", "payment.declined"},
		{"failed after retries", fakes.Provider{Err: application.ErrProviderTransient}, maxAttempts, "http://cb/x", "payment.failed"},
		{"transient failure is not final", fakes.Provider{Err: application.ErrProviderTransient}, 1, "http://cb/x", ""},
		{"no callback_url", fakes.Provider{Result: application.ProviderApproved}, 1, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := fakes.NewRepo()
			clock := fakes.FixedClock(t0)
			ids := &fakes.SeqIDs{}
			p, _, err := application.NewCreatePayment(repo, ids, clock).Execute(context.Background(),
				application.CreatePaymentInput{MerchantID: "m1", IdempotencyKey: "k", AmountCents: 1000, Currency: "BRL", CallbackURL: tc.callback})
			if err != nil {
				t.Fatal(err)
			}
			uc := application.NewProcessPayment(repo, &tc.prov, ids, clock, maxAttempts)
			_ = uc.Execute(context.Background(), msg(p.ID, tc.attempt))

			if tc.wantType == "" {
				if len(repo.Deliveries) != 0 {
					t.Fatalf("deliveries = %+v", repo.Deliveries)
				}
				return
			}
			if len(repo.Deliveries) != 1 {
				t.Fatalf("deliveries = %d, want 1", len(repo.Deliveries))
			}
			d := repo.Deliveries[0]
			if d.Type != tc.wantType || d.URL != tc.callback || d.PaymentID != p.ID || d.ID == "" {
				t.Fatalf("delivery = %+v", d)
			}
			var body struct {
				ID, Type string
				Data     struct {
					PaymentID string `json:"payment_id"`
					Amount    int64
					Status    string
				}
			}
			if err := json.Unmarshal(d.Payload, &body); err != nil {
				t.Fatal(err)
			}
			if body.ID != d.ID || body.Type != tc.wantType || body.Data.PaymentID != p.ID || body.Data.Amount != 1000 || body.Data.Status != string(statusOf(t, repo, p.ID)) {
				t.Fatalf("payload = %s", d.Payload)
			}
		})
	}
}

func TestWorkerDuplicateMessageDoesNotDuplicateWebhook(t *testing.T) {
	repo := fakes.NewRepo()
	clock := fakes.FixedClock(t0)
	ids := &fakes.SeqIDs{}
	p, _, _ := application.NewCreatePayment(repo, ids, clock).Execute(context.Background(),
		application.CreatePaymentInput{MerchantID: "m1", IdempotencyKey: "k", AmountCents: 1000, Currency: "BRL", CallbackURL: "http://cb/x"})
	uc := application.NewProcessPayment(repo, &fakes.Provider{Result: application.ProviderApproved}, ids, clock, maxAttempts)
	for i := 1; i <= 3; i++ {
		if err := uc.Execute(context.Background(), msg(p.ID, i)); err != nil {
			t.Fatal(err)
		}
	}
	if len(repo.Deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(repo.Deliveries))
	}
}

func TestCallbackURLEntersIdempotencyHash(t *testing.T) {
	create, _, _ := setup()
	in := application.CreatePaymentInput{MerchantID: "m1", IdempotencyKey: "k", AmountCents: 1000, Currency: "BRL", CallbackURL: "http://a/x"}
	if _, created, err := create.Execute(context.Background(), in); err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if _, created, err := create.Execute(context.Background(), in); err != nil || created {
		t.Fatalf("replay created=%v err=%v", created, err)
	}
	for _, other := range []string{"http://b/x", ""} {
		in.CallbackURL = other
		if _, _, err := create.Execute(context.Background(), in); !errors.Is(err, application.ErrIdempotencyConflict) {
			t.Fatalf("callback %q: err = %v, want conflict", other, err)
		}
	}
	in.CallbackURL = "ftp://a/x"
	in.IdempotencyKey = "k2"
	if _, _, err := create.Execute(context.Background(), in); !errors.Is(err, domain.ErrInvalidCallbackURL) {
		t.Fatalf("err = %v", err)
	}
}
