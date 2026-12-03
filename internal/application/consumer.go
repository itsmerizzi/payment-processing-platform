package application

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
)

// Consumer settles each queue message according to the outcome of ProcessPayment:
//   - success: delete;
//   - ErrUnprocessable (malformed, unknown payment): copy to the DLQ with the
//     reason, then delete, so nothing is dropped silently and nothing retries
//     in vain;
//   - any other error: keep it and set the next delivery after an exponential
//     backoff. If the failures never stop (or the worker keeps crashing), the
//     queue's redrive policy moves it to the DLQ at maxReceiveCount.
type Consumer struct {
	uc      *ProcessPayment
	queue   WorkQueue
	backoff Backoff
	log     *slog.Logger
}

func NewConsumer(uc *ProcessPayment, queue WorkQueue, backoff Backoff, log *slog.Logger) *Consumer {
	return &Consumer{uc: uc, queue: queue, backoff: backoff, log: log}
}

func (c *Consumer) Handle(ctx context.Context, m Message) {
	var ev PaymentEvent
	_ = json.Unmarshal(m.Body, &ev) // only for logging; Execute validates the body
	log := c.log.With("payment_id", ev.PaymentID, "attempt", m.ReceiveCount)

	err := c.uc.Execute(ctx, m)
	switch {
	case err == nil:
		log.Info("message processed")
	case errors.Is(err, ErrUnprocessable):
		if derr := c.queue.DeadLetter(ctx, m, err.Error()); derr != nil {
			// Not deleted: it is redelivered and, failing that too, redriven.
			log.Error("could not send message to DLQ", "err", derr, "reason", err.Error())
			return
		}
		log.Error("message sent to DLQ", "reason", err.Error(), "body", string(m.Body))
	default:
		delay := c.backoff.Delay(m.ReceiveCount)
		if verr := c.queue.ChangeVisibility(ctx, m, delay); verr != nil {
			// The queue's default visibility timeout still redelivers it.
			log.Error("could not apply backoff", "err", verr, "delay", delay)
		}
		log.Warn("processing failed, will retry", "err", err, "retry_in", delay)
		return
	}
	if err := c.queue.Delete(ctx, m); err != nil {
		log.Error("delete failed", "err", err)
	}
}
