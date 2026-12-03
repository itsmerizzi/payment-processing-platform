package application

import (
	"context"
	"log/slog"
	"time"
)

const cleanupBatch = 100

// PublishOutbox sends one batch of pending outbox events to the queue and,
// when a retention is set, deletes old published rows.
type PublishOutbox struct {
	store     OutboxStore
	publisher EventPublisher
	batchSize int
	metrics   OutboxMetrics

	retention    time.Duration // 0 disables the cleanup
	cleanupEvery time.Duration
}

func NewPublishOutbox(store OutboxStore, publisher EventPublisher, batchSize int) *PublishOutbox {
	return &PublishOutbox{store: store, publisher: publisher, batchSize: batchSize, metrics: NopMetrics{}}
}

func (uc *PublishOutbox) WithMetrics(m OutboxMetrics) *PublishOutbox {
	uc.metrics = m
	return uc
}

// WithRetention makes Run delete, every `every`, the events published more than
// retention ago.
func (uc *PublishOutbox) WithRetention(retention, every time.Duration) *PublishOutbox {
	uc.retention, uc.cleanupEvery = retention, every
	return uc
}

// Execute returns how many events were published and whether the batch was full
// (more may be waiting).
func (uc *PublishOutbox) Execute(ctx context.Context) (n int, full bool, err error) {
	return uc.execute(ctx, slog.Default())
}

func (uc *PublishOutbox) execute(ctx context.Context, log *slog.Logger) (n int, full bool, err error) {
	publish := func(ctx context.Context, ev OutboxEvent) error {
		l := log.With("event_id", ev.ID, "payment_id", ev.AggregateID, "type", ev.Type)
		start := time.Now()
		if err := uc.publisher.Publish(ctx, ev); err != nil {
			uc.metrics.PublishFailed()
			l.Warn("event publish failed", "error", err, "duration_ms", time.Since(start).Milliseconds())
			return err
		}
		l.Info("event published", "duration_ms", time.Since(start).Milliseconds())
		return nil
	}
	n, err = uc.store.PublishPending(ctx, uc.batchSize, publish)
	if n > 0 {
		uc.metrics.Published(n)
	}
	return n, n == uc.batchSize, err
}

// cleanup deletes published events older than the retention, a small batch at a
// time so it never holds locks for long.
func (uc *PublishOutbox) cleanup(ctx context.Context, log *slog.Logger) {
	total := 0
	for ctx.Err() == nil {
		n, err := uc.store.DeletePublished(ctx, time.Now().Add(-uc.retention), cleanupBatch)
		total += n
		if err != nil {
			log.Error("outbox cleanup failed", "error", err)
			break
		}
		if n < cleanupBatch {
			break
		}
	}
	if total > 0 {
		uc.metrics.Cleaned(total)
		log.Info("old outbox events deleted", "count", total)
	}
}

// Run publishes until ctx is cancelled. A failure (queue or database down) never
// stops it: events stay pending in the outbox and the next attempt comes after
// an exponential backoff that resets on the first success.
func (uc *PublishOutbox) Run(ctx context.Context, interval time.Duration, backoff Backoff, log *slog.Logger) {
	failures := 0
	var lastCleanup time.Time
	for ctx.Err() == nil {
		_, full, err := uc.execute(ctx, log)
		wait := interval
		switch {
		case err != nil:
			failures++
			wait = backoff.Delay(failures)
			if ctx.Err() == nil {
				log.Error("publish failed, will retry", "error", err, "consecutive_failures", failures, "retry_in", wait)
			}
		case full:
			failures, wait = 0, 0 // more may be waiting
		default:
			failures = 0
		}
		if uc.retention > 0 && time.Since(lastCleanup) >= uc.cleanupEvery {
			lastCleanup = time.Now()
			uc.cleanup(ctx, log)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}
