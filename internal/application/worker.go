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
	metrics     WorkerMetrics
}

func NewProcessPayment(repo PaymentRepository, provider PaymentProvider, ids IDGenerator, clock Clock, maxAttempts int) *ProcessPayment {
	return &ProcessPayment{repo: repo, provider: provider, ids: ids, clock: clock, maxAttempts: maxAttempts, metrics: NopMetrics{}}
}

func (uc *ProcessPayment) WithMetrics(m WorkerMetrics) *ProcessPayment {
	uc.metrics = m
	return uc
}

// truncate keeps log lines and error messages short for untrusted input.
func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}

func (uc *ProcessPayment) Execute(ctx context.Context, msg Message) error {
	var ev PaymentEvent
	if err := json.Unmarshal(msg.Body, &ev); err != nil || ev.PaymentID == "" {
		return fmt.Errorf("%w: bad body %q", ErrUnprocessable, truncate(msg.Body, 100))
	}
	p, err := uc.repo.GetByID(ctx, ev.PaymentID)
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

	start := time.Now()
	result, err := uc.provider.Charge(ctx, p)
	took := time.Since(start)
	log := slog.With("payment_id", p.ID, "attempt", msg.ReceiveCount)
	switch {
	case errors.Is(err, ErrProviderTransient):
		uc.metrics.ProviderCall("error", took)
		log.Warn("provider call failed", "error", err, "duration_ms", took.Milliseconds())
		if msg.ReceiveCount < uc.maxAttempts {
			return err
		}
		log.Warn("attempts exhausted, marking payment FAILED")
		return uc.finish(ctx, p, ResultFailed, p.Fail, msg.ReceiveCount)
	case err != nil:
		uc.metrics.ProviderCall("error", took)
		return err
	case result == ProviderApproved:
		uc.metrics.ProviderCall(ResultApproved, took)
		log.Info("provider responded", "result", ResultApproved, "duration_ms", took.Milliseconds())
		return uc.finish(ctx, p, ResultApproved, p.Approve, msg.ReceiveCount)
	default:
		uc.metrics.ProviderCall(ResultDeclined, took)
		log.Info("provider responded", "result", ResultDeclined, "duration_ms", took.Milliseconds())
		return uc.finish(ctx, p, ResultDeclined, p.Decline, msg.ReceiveCount)
	}
}

func (uc *ProcessPayment) finish(ctx context.Context, p *domain.Payment, result string, transition func(time.Time) error, attempt int) error {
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
	ok, err := uc.repo.Finalize(ctx, p, domain.StatusProcessing, delivery)
	if err == nil && ok {
		uc.metrics.Processed(result)
		slog.Info("payment finalized", "payment_id", p.ID, "attempt", attempt, "status", string(p.Status),
			"event_id", deliveryID(delivery))
	}
	return err
}

func deliveryID(d *WebhookDelivery) string {
	if d == nil {
		return ""
	}
	return d.ID
}
