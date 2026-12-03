package application_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/application/fakes"
	"payment-processing-platform/internal/domain"
)

var fixedBackoff = application.Backoff{Base: time.Second, Max: 30 * time.Second, Jitter: func() float64 { return 0 }}

func consumerSetup(t *testing.T, prov *fakes.Provider) (*application.Consumer, *fakes.Queue, *fakes.Repo, string) {
	t.Helper()
	uc, repo, id := workerSetup(t, prov)
	q := &fakes.Queue{}
	return application.NewConsumer(uc, q, fixedBackoff, slog.New(slog.NewTextHandler(io.Discard, nil))), q, repo, id
}

func TestConsumerTransientFailureBacksOffAndKeepsMessage(t *testing.T) {
	c, q, repo, id := consumerSetup(t, &fakes.Provider{Err: application.ErrProviderTransient})

	for attempt := 1; attempt < maxAttempts; attempt++ {
		c.Handle(context.Background(), msg(id, attempt))
	}
	if q.Deleted != 0 || len(q.DeadLettered) != 0 {
		t.Fatalf("deleted=%d dlq=%v, want the message kept", q.Deleted, q.DeadLettered)
	}
	want := []time.Duration{500 * time.Millisecond, time.Second}
	if len(q.Visibility) != len(want) || q.Visibility[0] != want[0] || q.Visibility[1] != want[1] {
		t.Fatalf("visibility = %v, want %v", q.Visibility, want)
	}
	if got := statusOf(t, repo, id); got != domain.StatusProcessing {
		t.Fatalf("status = %s", got)
	}
}

func TestConsumerExhaustedAttemptsMarkFailedAndDelete(t *testing.T) {
	c, q, repo, id := consumerSetup(t, &fakes.Provider{Err: application.ErrProviderTransient})

	c.Handle(context.Background(), msg(id, maxAttempts))

	if got := statusOf(t, repo, id); got != domain.StatusFailed {
		t.Fatalf("status = %s, want FAILED", got)
	}
	if q.Deleted != 1 || len(q.Visibility) != 0 || len(q.DeadLettered) != 0 {
		t.Fatalf("deleted=%d visibility=%v dlq=%v", q.Deleted, q.Visibility, q.DeadLettered)
	}
}

func TestConsumerUnprocessableGoesToDLQ(t *testing.T) {
	for name, m := range map[string]application.Message{
		"malformed":       {Body: []byte("not json"), ReceiveCount: 1},
		"unknown payment": msg("nope", 1),
	} {
		c, q, _, _ := consumerSetup(t, &fakes.Provider{Result: application.ProviderApproved})
		c.Handle(context.Background(), m)
		if len(q.DeadLettered) != 1 || q.Deleted != 1 || len(q.Visibility) != 0 {
			t.Errorf("%s: dlq=%v deleted=%d visibility=%v", name, q.DeadLettered, q.Deleted, q.Visibility)
		}
	}
}

func TestConsumerKeepsMessageWhenDLQSendFails(t *testing.T) {
	c, q, _, _ := consumerSetup(t, &fakes.Provider{})
	q.DLQErr = errors.New("dlq down")
	c.Handle(context.Background(), application.Message{Body: []byte("not json"), ReceiveCount: 1})
	if q.Deleted != 0 {
		t.Fatal("message must not be deleted when it could not reach the DLQ")
	}
}

func TestConsumerSuccessDeletes(t *testing.T) {
	c, q, repo, id := consumerSetup(t, &fakes.Provider{Result: application.ProviderApproved})
	c.Handle(context.Background(), msg(id, 1))
	if q.Deleted != 1 || statusOf(t, repo, id) != domain.StatusApproved {
		t.Fatalf("deleted=%d", q.Deleted)
	}
}
