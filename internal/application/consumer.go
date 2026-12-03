package application

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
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
	metrics WorkerMetrics
}

func NewConsumer(uc *ProcessPayment, queue WorkQueue, backoff Backoff, log *slog.Logger) *Consumer {
	return &Consumer{uc: uc, queue: queue, backoff: backoff, log: log, metrics: NopMetrics{}}
}

func (c *Consumer) WithMetrics(m WorkerMetrics) *Consumer {
	c.metrics = m
	return c
}

func (c *Consumer) Handle(ctx context.Context, m Message) {
	var ev PaymentEvent
	_ = json.Unmarshal(m.Body, &ev) // only for logging; Execute validates the body
	log := c.log.With("payment_id", ev.PaymentID, "attempt", m.ReceiveCount)
	c.metrics.Attempt()
	start := time.Now()

	err := c.uc.Execute(ctx, m)
	switch {
	case err == nil:
		log.Info("message processed", "duration_ms", time.Since(start).Milliseconds())
	case errors.Is(err, ErrUnprocessable):
		if derr := c.queue.DeadLetter(ctx, m, err.Error()); derr != nil {
			// Not deleted: it is redelivered and, failing that too, redriven.
			log.Error("could not send message to DLQ", "error", derr, "reason", err.Error())
			return
		}
		c.metrics.Processed(ResultDLQ)
		log.Error("message sent to DLQ", "reason", err.Error())
	default:
		c.metrics.Processed(ResultRetry)
		delay := c.backoff.Delay(m.ReceiveCount)
		if verr := c.queue.ChangeVisibility(ctx, m, delay); verr != nil {
			// The queue's default visibility timeout still redelivers it.
			log.Error("could not apply backoff", "error", verr, "delay", delay)
		}
		log.Warn("processing failed, will retry", "error", err, "retry_in", delay)
		return
	}
	if err := c.queue.Delete(ctx, m); err != nil {
		log.Error("delete failed", "error", err)
	}
}
