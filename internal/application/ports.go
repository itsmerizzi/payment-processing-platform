// Package application holds the use cases and the ports they depend on.
package application

import (
	"context"
	"errors"
	"time"

	"payment-processing-platform/internal/domain"
)

var (
	ErrNotFound              = errors.New("payment not found")
	ErrIdempotencyConflict   = errors.New("idempotency key already used with a different request")
	ErrInvalidIdempotencyKey = errors.New("Idempotency-Key must have between 1 and 255 characters")
)

type PaymentRepository interface {
	// CreateIdempotent stores p for the merchant under key (keys are scoped by merchant:
	// two merchants may use the same one). If the key already exists nothing is
	// written: the stored payment and its request hash come back with created=false.
	// It must be safe under concurrent calls with the same key.
	CreateIdempotent(ctx context.Context, merchantID string, p *domain.Payment, key, requestHash string) (stored *domain.Payment, storedHash string, created bool, err error)
	// Get returns ErrNotFound when the payment does not exist or belongs to
	// another merchant (the caller must not learn which).
	Get(ctx context.Context, merchantID, id string) (*domain.Payment, error)
	// GetByID is Get without the merchant check, for the background processes.
	GetByID(ctx context.Context, id string) (*domain.Payment, error)
	// UpdateStatus persists p's status and UpdatedAt only if the stored status
	// is still `from` (compare-and-set). It returns false when another writer
	// got there first, and then nothing is changed.
	UpdateStatus(ctx context.Context, p *domain.Payment, from domain.Status) (bool, error)
	// Finalize is UpdateStatus for a final state that also records delivery (when
	// not nil) in the same transaction, so a final payment never lacks its
	// webhook. The delivery is ignored if one for the same payment and type
	// already exists, and not written at all when the compare-and-set fails.
	Finalize(ctx context.Context, p *domain.Payment, from domain.Status, delivery *WebhookDelivery) (bool, error)
}

// OutboxEvent is a domain event recorded in the same transaction as the change
// that caused it.
type OutboxEvent struct {
	ID          string
	AggregateID string
	Type        string
	Payload     []byte
}

type OutboxStore interface {
	// PublishPending hands up to limit pending events to publish, in order, and
	// marks as published the ones for which publish returned nil. It stops at the
	// first error. Concurrent callers never receive the same event. Delivery is
	// at-least-once: a crash between publish and the mark resends the event.
	PublishPending(ctx context.Context, limit int, publish func(context.Context, OutboxEvent) error) (int, error)
	// DeletePublished deletes up to limit events published before the cutoff and
	// returns how many it deleted. Pending events are never touched.
	DeletePublished(ctx context.Context, before time.Time, limit int) (int, error)
}

type EventPublisher interface {
	Publish(ctx context.Context, ev OutboxEvent) error
}

// Message is one delivery from the queue. ReceiveCount is how many times the
// queue has delivered it (1 on the first delivery). Handle is the queue's opaque
// receipt handle for this delivery.
type Message struct {
	Body         []byte
	ReceiveCount int
	Handle       string
}

// WorkQueue is what the consumer needs to settle a delivered message.
type WorkQueue interface {
	Delete(ctx context.Context, m Message) error
	// ChangeVisibility makes the message invisible for d from now, i.e. it is
	// redelivered after d.
	ChangeVisibility(ctx context.Context, m Message, d time.Duration) error
	// DeadLetter copies the message to the dead-letter queue, tagged with reason.
	// It does not delete the original.
	DeadLetter(ctx context.Context, m Message, reason string) error
}

var (
	// ErrProviderTransient is a technical failure that may succeed on retry.
	ErrProviderTransient = errors.New("provider transient failure")
	// ErrUnprocessable marks a message that can never succeed (malformed or for
	// an unknown payment); retrying it would be pointless, so it goes to the DLQ.
	ErrUnprocessable = errors.New("unprocessable message")
	// ErrConcurrentUpdate means another worker changed the payment first.
	ErrConcurrentUpdate = errors.New("payment changed by another worker")
)

type ProviderResult string

const (
	ProviderApproved ProviderResult = "APPROVED"
	ProviderDeclined ProviderResult = "DECLINED"
)

type PaymentProvider interface {
	// Charge returns a business decision, or an error wrapping
	// ErrProviderTransient for a retryable technical failure.
	Charge(ctx context.Context, p *domain.Payment) (ProviderResult, error)
}

type IDGenerator interface {
	NewID() (string, error)
}

type Clock interface {
	Now() time.Time
}
