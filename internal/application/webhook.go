package application

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"payment-processing-platform/internal/domain"
)

const (
	WebhookPending   = "pending"
	WebhookDelivered = "delivered"
	WebhookFailed    = "failed"
)

// WebhookDelivery is one notification to send. ID is the event id: it stays
// the same on every attempt. Attempts counts the tries already made.
type WebhookDelivery struct {
	ID            string
	PaymentID     string
	Type          string
	URL           string
	Secret        string // the owning merchant's webhook secret; read by the store, never logged
	Payload       []byte
	Attempts      int
	NextAttemptAt time.Time
}

// WebhookResult is the outcome of one attempt, applied by the store.
type WebhookResult struct {
	Status        string // WebhookPending (retry at NextAttemptAt), WebhookDelivered or WebhookFailed
	NextAttemptAt time.Time
	HTTPStatus    int    // 0 when there was no response
	Error         string // empty on success
}

type WebhookStore interface {
	// ProcessDue hands up to limit pending deliveries whose time has come to
	// handle, applies each returned result (and counts the attempt), and returns
	// how many it handled. Concurrent callers never receive the same delivery.
	// A crash between the HTTP call and the commit resends it: at-least-once.
	ProcessDue(ctx context.Context, now time.Time, limit int, handle func(context.Context, WebhookDelivery) WebhookResult) (int, error)
}

// WebhookSender posts one delivery. It returns the HTTP status of the
// response, or an error when there was none (network, timeout).
type WebhookSender interface {
	Send(ctx context.Context, d WebhookDelivery) (status int, err error)
}

type webhookPayload struct {
	ID        string      `json:"id"`
	Type      string      `json:"type"`
	CreatedAt time.Time   `json:"created_at"`
	Data      webhookData `json:"data"`
}

type webhookData struct {
	PaymentID string `json:"payment_id"`
	Amount    int64  `json:"amount"`
	Currency  string `json:"currency"`
	Status    string `json:"status"`
}

// newWebhookDelivery builds the event for a payment that just reached a final
// state, or nil when there is nothing to send (no callback_url).
func newWebhookDelivery(id string, p *domain.Payment, now time.Time) (*WebhookDelivery, error) {
	if p.CallbackURL == "" {
		return nil, nil
	}
	var typ string
	switch p.Status {
	case domain.StatusApproved:
		typ = "payment.approved"
	case domain.StatusDeclined:
		typ = "payment.declined"
	case domain.StatusFailed:
		typ = "payment.failed"
	default:
		return nil, fmt.Errorf("no webhook event for status %s", p.Status)
	}
	body, err := json.Marshal(webhookPayload{
		ID: id, Type: typ, CreatedAt: now,
		Data: webhookData{PaymentID: p.ID, Amount: p.AmountCents, Currency: p.Currency, Status: string(p.Status)},
	})
	if err != nil {
		return nil, err
	}
	return &WebhookDelivery{ID: id, PaymentID: p.ID, Type: typ, URL: p.CallbackURL, Payload: body, NextAttemptAt: now}, nil
}

// DispatchWebhooks sends the due deliveries. Success is any 2xx. Anything else
// (network error, timeout, non-2xx) reschedules with exponential backoff until
// maxAttempts tries have been made, then the delivery is marked failed.
type DispatchWebhooks struct {
	store       WebhookStore
	sender      WebhookSender
	clock       Clock
	backoff     Backoff
	maxAttempts int
	batchSize   int
	log         *slog.Logger
	metrics     WebhookMetrics
}

func NewDispatchWebhooks(store WebhookStore, sender WebhookSender, clock Clock, backoff Backoff, maxAttempts, batchSize int, log *slog.Logger) *DispatchWebhooks {
	return &DispatchWebhooks{store: store, sender: sender, clock: clock, backoff: backoff, maxAttempts: maxAttempts, batchSize: batchSize, log: log, metrics: NopMetrics{}}
}

func (uc *DispatchWebhooks) WithMetrics(m WebhookMetrics) *DispatchWebhooks {
	uc.metrics = m
	return uc
}

// Deliver makes one attempt and decides what happens next.
func (uc *DispatchWebhooks) Deliver(ctx context.Context, d WebhookDelivery) WebhookResult {
	attempt := d.Attempts + 1
	start := time.Now()
	status, err := uc.sender.Send(ctx, d)
	took := time.Since(start).Milliseconds()
	log := uc.log.With("event_id", d.ID, "type", d.Type, "payment_id", d.PaymentID, "attempt", attempt, "duration_ms", took)
	uc.metrics.Attempt()

	if err == nil && status >= 200 && status < 300 {
		uc.metrics.Result(ResultDelivered)
		log.Info("webhook delivered", "http_status", status)
		return WebhookResult{Status: WebhookDelivered, HTTPStatus: status}
	}
	res := WebhookResult{HTTPStatus: status}
	if err != nil {
		res.Error = err.Error()
	} else {
		res.Error = fmt.Sprintf("unexpected HTTP status %d", status)
	}
	if attempt >= uc.maxAttempts {
		uc.metrics.Result(ResultFailed)
		log.Error("webhook delivery failed, attempts exhausted", "http_status", status, "error", res.Error)
		res.Status = WebhookFailed
		return res
	}
	delay := uc.backoff.Delay(attempt)
	uc.metrics.Result(ResultRetry)
	log.Warn("webhook delivery failed, will retry", "http_status", status, "error", res.Error, "retry_in", delay)
	res.Status, res.NextAttemptAt = WebhookPending, uc.clock.Now().Add(delay)
	return res
}

// Execute handles one batch and returns how many deliveries it attempted and
// whether the batch was full (more may be waiting).
func (uc *DispatchWebhooks) Execute(ctx context.Context) (n int, full bool, err error) {
	n, err = uc.store.ProcessDue(ctx, uc.clock.Now(), uc.batchSize, uc.Deliver)
	return n, n == uc.batchSize, err
}

// Run dispatches until ctx is cancelled. A store failure never stops it: the
// next try comes after an exponential backoff that resets on the first success.
// A batch that has started finishes even after cancellation, so a delivery is
// never recorded as failed just because the process was told to stop.
func (uc *DispatchWebhooks) Run(ctx context.Context, interval time.Duration) {
	failures := 0
	for ctx.Err() == nil {
		_, full, err := uc.Execute(context.WithoutCancel(ctx))
		wait := interval
		switch {
		case err != nil:
			failures++
			wait = uc.backoff.Delay(failures)
			uc.log.Error("dispatch failed, will retry", "error", err, "consecutive_failures", failures, "retry_in", wait)
		case full:
			failures, wait = 0, 0
		default:
			failures = 0
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}
