package application_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"payment-processing-platform/internal/application"
)

// flakyStore fails its first `failures` calls, then reports one event published
// per call and cancels the context after `stopAfter` successes.
type flakyStore struct {
	failures, stopAfter int
	calls, ok           int
	cancel              context.CancelFunc
}

func (s *flakyStore) PublishPending(context.Context, int, func(context.Context, application.OutboxEvent) error) (int, error) {
	s.calls++
	if s.calls <= s.failures {
		return 0, errors.New("queue down")
	}
	s.ok++
	if s.ok >= s.stopAfter {
		s.cancel()
	}
	return 1, nil
}

func (s *flakyStore) DeletePublished(context.Context, time.Time, int) (int, error) { return 0, nil }

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, application.OutboxEvent) error { return nil }

func TestPublishOutboxRunSurvivesFailuresAndRecovers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := &flakyStore{failures: 3, stopAfter: 2, cancel: cancel}
	uc := application.NewPublishOutbox(store, nopPublisher{}, 10)

	uc.Run(ctx, time.Millisecond, application.Backoff{Base: time.Millisecond, Max: 4 * time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if store.ok < 2 || store.calls != 5 {
		t.Fatalf("calls=%d ok=%d: want to keep retrying after 3 failures and then publish", store.calls, store.ok)
	}
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatal("run did not stop on cancel")
	}
}
