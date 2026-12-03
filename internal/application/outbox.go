package application

import "context"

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
