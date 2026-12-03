package application

import "time"

// Metrics ports: the use cases report what happened and the infrastructure
// decides how to count it (Prometheus in the binaries). Labels are low-cardinality
// result names, never ids.

// Results reported by WorkerMetrics.Processed and WebhookMetrics.Result.
const (
	ResultApproved  = "approved"
	ResultDeclined  = "declined"
	ResultFailed    = "failed"
	ResultDLQ       = "dlq"
	ResultRetry     = "retry"
	ResultDelivered = "delivered"
)

type OutboxMetrics interface {
	Published(n int)
	PublishFailed()
	Cleaned(n int)
}

type WorkerMetrics interface {
	// Processed counts a message by how it ended: approved, declined, failed,
	// dlq or retry (left in the queue for another delivery).
	Processed(result string)
	// Attempt counts every delivery handled, retries included.
	Attempt()
	// ProviderCall records one call to the provider: approved, declined or error.
	ProviderCall(result string, d time.Duration)
}

type WebhookMetrics interface {
	Attempt()
	// Result counts an attempt by outcome: delivered, retry or failed.
	Result(result string)
}

// NopMetrics is the default of every use case.
type NopMetrics struct{}

func (NopMetrics) Published(int)                      {}
func (NopMetrics) PublishFailed()                     {}
func (NopMetrics) Cleaned(int)                        {}
func (NopMetrics) Processed(string)                   {}
func (NopMetrics) Attempt()                           {}
func (NopMetrics) ProviderCall(string, time.Duration) {}
func (NopMetrics) Result(string)                      {}
