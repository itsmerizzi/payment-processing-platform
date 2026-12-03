package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"payment-processing-platform/internal/domain"
)

const EventPaymentCreated = "payment.created"

// PaymentEvent is the body of the queue messages.
type PaymentEvent struct {
	PaymentID string `json:"payment_id"`
}

// ProcessPayment handles one queue message. A nil return means the message can
// be deleted; any other error means it must stay in the queue to be redelivered
// (except ErrUnprocessable, which the caller sends to the DLQ).
type ProcessPayment struct {
	repo        PaymentRepository
	provider    PaymentProvider
	ids         IDGenerator
	clock       Clock
	maxAttempts int
}

func NewProcessPayment(repo PaymentRepository, provider PaymentProvider, ids IDGenerator, clock Clock, maxAttempts int) *ProcessPayment {
	return &ProcessPayment{repo: repo, provider: provider, ids: ids, clock: clock, maxAttempts: maxAttempts}
}

func (uc *ProcessPayment) Execute(ctx context.Context, msg Message) error {
	var ev PaymentEvent
	if err := json.Unmarshal(msg.Body, &ev); err != nil || ev.PaymentID == "" {
		return fmt.Errorf("%w: bad body %q", ErrUnprocessable, msg.Body)
	}
	p, err := uc.repo.Get(ctx, ev.PaymentID)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: payment %s not found", ErrUnprocessable, ev.PaymentID)
	}
	if err != nil {
		return err
	}
	// Duplicate delivery: the work is already done, only the message is left.
	if p.Status.IsFinal() {
		return nil
	}

	from := p.Status
	if err := p.StartProcessing(uc.clock.Now()); err != nil {
		return err
	}
	if ok, err := uc.repo.UpdateStatus(ctx, p, from); err != nil {
		return err
	} else if !ok {
		return ErrConcurrentUpdate // retry later; by then the other worker has probably finished
	}

	result, err := uc.provider.Charge(ctx, p)
	switch {
	case errors.Is(err, ErrProviderTransient):
		if msg.ReceiveCount < uc.maxAttempts {
			return err
		}
		slog.Warn("attempts exhausted, marking payment FAILED", "payment_id", p.ID, "attempt", msg.ReceiveCount)
		return uc.finish(ctx, p, p.Fail)
	case err != nil:
		return err
	case result == ProviderApproved:
		return uc.finish(ctx, p, p.Approve)
	default:
		return uc.finish(ctx, p, p.Decline)
	}
}

func (uc *ProcessPayment) finish(ctx context.Context, p *domain.Payment, transition func(time.Time) error) error {
	if err := transition(uc.clock.Now()); err != nil {
		return err
	}
	id, err := uc.ids.NewID()
	if err != nil {
		return err
	}
	delivery, err := newWebhookDelivery(id, p, uc.clock.Now())
	if err != nil {
		return err
	}
	// ok=false means another worker already finished it: nothing left to do.
	_, err = uc.repo.Finalize(ctx, p, domain.StatusProcessing, delivery)
	return err
}
