package application_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/application/fakes"
	"payment-processing-platform/internal/domain"
)

const maxAttempts = 3

func workerSetup(t *testing.T, prov *fakes.Provider) (*application.ProcessPayment, *fakes.Repo, string) {
	t.Helper()
	repo := fakes.NewRepo()
	clock := fakes.FixedClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	create := application.NewCreatePayment(repo, &fakes.SeqIDs{}, clock)
	p, _, err := create.Execute(context.Background(), application.CreatePaymentInput{MerchantID: "m1", IdempotencyKey: "k", AmountCents: 1000, Currency: "BRL"})
	if err != nil {
		t.Fatal(err)
	}
	return application.NewProcessPayment(repo, prov, &fakes.SeqIDs{}, clock, maxAttempts), repo, p.ID
}

func msg(id string, receiveCount int) application.Message {
	body, _ := json.Marshal(application.PaymentEvent{PaymentID: id})
	return application.Message{Body: body, ReceiveCount: receiveCount}
}

func statusOf(t *testing.T, repo *fakes.Repo, id string) domain.Status {
	t.Helper()
	p, err := repo.GetByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.Status
}

func TestProcessPaymentOutcomes(t *testing.T) {
	tests := []struct {
		name         string
		prov         fakes.Provider
		receiveCount int
		wantErr      bool // message must stay in the queue
		want         domain.Status
	}{
		{"approved", fakes.Provider{Result: application.ProviderApproved}, 1, false, domain.StatusApproved},
		{"declined", fakes.Provider{Result: application.ProviderDeclined}, 1, false, domain.StatusDeclined},
		{"transient failure is retried", fakes.Provider{Err: fmt.Errorf("%w: down", application.ErrProviderTransient)}, 1, true, domain.StatusProcessing},
		{"transient failure before the limit", fakes.Provider{Err: application.ErrProviderTransient}, maxAttempts - 1, true, domain.StatusProcessing},
		{"attempt limit reached marks FAILED", fakes.Provider{Err: application.ErrProviderTransient}, maxAttempts, false, domain.StatusFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uc, repo, id := workerSetup(t, &tc.prov)
			err := uc.Execute(context.Background(), msg(id, tc.receiveCount))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got := statusOf(t, repo, id); got != tc.want {
				t.Fatalf("status = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestProcessPaymentRetryAfterTransientFailure(t *testing.T) {
	prov := &fakes.Provider{Err: application.ErrProviderTransient}
	uc, repo, id := workerSetup(t, prov)
	ctx := context.Background()

	if err := uc.Execute(ctx, msg(id, 1)); err == nil {
		t.Fatal("want error on the first delivery")
	}
	prov.Err, prov.Result = nil, application.ProviderApproved
	if err := uc.Execute(ctx, msg(id, 2)); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(t, repo, id); got != domain.StatusApproved {
		t.Fatalf("status = %s", got)
	}
}

func TestProcessPaymentDuplicateMessageHasNoEffect(t *testing.T) {
	for _, final := range []application.ProviderResult{application.ProviderApproved, application.ProviderDeclined} {
		prov := &fakes.Provider{Result: final}
		uc, repo, id := workerSetup(t, prov)
		ctx := context.Background()
		if err := uc.Execute(ctx, msg(id, 1)); err != nil {
			t.Fatal(err)
		}
		before := statusOf(t, repo, id)

		// Same message delivered again: a reprocessing would hit this failing provider.
		prov.Err = application.ErrProviderTransient
		if err := uc.Execute(ctx, msg(id, 2)); err != nil {
			t.Fatalf("duplicate must be deleted without error, got %v", err)
		}
		if prov.Calls != 1 || statusOf(t, repo, id) != before {
			t.Fatalf("calls = %d, status = %s (was %s)", prov.Calls, statusOf(t, repo, id), before)
		}
	}
}

func TestProcessPaymentUnprocessable(t *testing.T) {
	uc, _, _ := workerSetup(t, &fakes.Provider{Result: application.ProviderApproved})
	for name, m := range map[string]application.Message{
		"malformed body":  {Body: []byte("not json"), ReceiveCount: 1},
		"empty id":        {Body: []byte(`{}`), ReceiveCount: 1},
		"unknown payment": msg("nope", 1),
	} {
		if err := uc.Execute(context.Background(), m); !errors.Is(err, application.ErrUnprocessable) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
