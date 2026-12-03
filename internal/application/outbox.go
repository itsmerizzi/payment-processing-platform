package application

import (
	"context"
	"log/slog"
	"time"
)

// PublishOutbox sends one batch of pending outbox events to the queue.
type PublishOutbox struct {
	store     OutboxStore
	publisher EventPublisher
	batchSize int
}

func NewPublishOutbox(store OutboxStore, publisher EventPublisher, batchSize int) *PublishOutbox {
	return &PublishOutbox{store: store, publisher: publisher, batchSize: batchSize}
}

// Execute returns how many events were published and whether the batch was full
// (more may be waiting).
func (uc *PublishOutbox) Execute(ctx context.Context) (n int, full bool, err error) {
	n, err = uc.store.PublishPending(ctx, uc.batchSize, uc.publisher.Publish)
	return n, n == uc.batchSize, err
}

// Run publishes until ctx is cancelled. A failure (queue or database down) never
// stops it: events stay pending in the outbox and the next attempt comes after
// an exponential backoff that resets on the first success.
func (uc *PublishOutbox) Run(ctx context.Context, interval time.Duration, backoff Backoff, log *slog.Logger) {
	failures := 0
	for ctx.Err() == nil {
		n, full, err := uc.Execute(ctx)
		if n > 0 {
			log.Info("events published", "count", n)
		}
		wait := interval
		switch {
		case err != nil:
			failures++
			wait = backoff.Delay(failures)
			if ctx.Err() == nil {
				log.Error("publish failed, will retry", "err", err, "consecutive_failures", failures, "retry_in", wait)
			}
		case full:
			failures, wait = 0, 0 // more may be waiting
		default:
			failures = 0
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}
