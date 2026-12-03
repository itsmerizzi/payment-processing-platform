package observability

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// NewRegistry has the Go runtime and process collectors; each binary registers
// only its own metrics on top, so /metrics never shows series of other services.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return reg
}

// PendingGauge exposes a count read from the database at scrape time. If the
// database fails the gauge reports NaN, so the failure shows instead of a stale number.
func PendingGauge(reg prometheus.Registerer, name, help string, count func(context.Context) (int64, error)) {
	promauto.With(reg).NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := count(ctx)
		if err != nil {
			return math.NaN()
		}
		return float64(n)
	})
}

// APIMetrics implements the http package's Metrics.
type APIMetrics struct {
	requests  *prometheus.CounterVec
	latency   *prometheus.HistogramVec
	replays   prometheus.Counter
	conflicts prometheus.Counter
}

func NewAPIMetrics(reg prometheus.Registerer) *APIMetrics {
	f := promauto.With(reg)
	return &APIMetrics{
		requests: f.NewCounterVec(prometheus.CounterOpts{Name: "http_requests_total", Help: "HTTP requests by method, route and status."}, []string{"method", "route", "status"}),
		latency: f.NewHistogramVec(prometheus.HistogramOpts{Name: "http_request_duration_seconds", Help: "HTTP request latency by method and route.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5}}, []string{"method", "route"}),
		replays:   f.NewCounter(prometheus.CounterOpts{Name: "idempotency_replays_total", Help: "POST /payments requests answered from an earlier request with the same key."}),
		conflicts: f.NewCounter(prometheus.CounterOpts{Name: "idempotency_conflicts_total", Help: "POST /payments requests rejected: key reused with a different body."}),
	}
}

func (m *APIMetrics) Request(method, route string, status int, d time.Duration) {
	m.requests.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
	m.latency.WithLabelValues(method, route).Observe(d.Seconds())
}
func (m *APIMetrics) IdempotencyReplay()   { m.replays.Inc() }
func (m *APIMetrics) IdempotencyConflict() { m.conflicts.Inc() }

// OutboxMetrics implements application.OutboxMetrics.
type OutboxMetrics struct{ published, failed, cleaned prometheus.Counter }

func NewOutboxMetrics(reg prometheus.Registerer) *OutboxMetrics {
	f := promauto.With(reg)
	return &OutboxMetrics{
		published: f.NewCounter(prometheus.CounterOpts{Name: "outbox_events_published_total", Help: "Events sent to the queue."}),
		failed:    f.NewCounter(prometheus.CounterOpts{Name: "outbox_publish_failures_total", Help: "Failed attempts to send an event to the queue."}),
		cleaned:   f.NewCounter(prometheus.CounterOpts{Name: "outbox_events_cleaned_total", Help: "Published events deleted after the retention."}),
	}
}

func (m *OutboxMetrics) Published(n int) { m.published.Add(float64(n)) }
func (m *OutboxMetrics) PublishFailed()  { m.failed.Inc() }
func (m *OutboxMetrics) Cleaned(n int)   { m.cleaned.Add(float64(n)) }

// WorkerMetrics implements application.WorkerMetrics.
type WorkerMetrics struct {
	processed *prometheus.CounterVec
	attempts  prometheus.Counter
	provider  *prometheus.HistogramVec
}

func NewWorkerMetrics(reg prometheus.Registerer) *WorkerMetrics {
	f := promauto.With(reg)
	return &WorkerMetrics{
		processed: f.NewCounterVec(prometheus.CounterOpts{Name: "worker_messages_processed_total", Help: "Messages by result: approved, declined, failed, dlq or retry."}, []string{"result"}),
		attempts:  f.NewCounter(prometheus.CounterOpts{Name: "worker_attempts_total", Help: "Message deliveries handled, retries included."}),
		provider: f.NewHistogramVec(prometheus.HistogramOpts{Name: "worker_provider_call_duration_seconds", Help: "Duration of the provider call by result: approved, declined or error.",
			Buckets: []float64{.005, .01, .05, .1, .25, .5, 1, 2.5, 5, 10}}, []string{"result"}),
	}
}

func (m *WorkerMetrics) Processed(result string) { m.processed.WithLabelValues(result).Inc() }
func (m *WorkerMetrics) Attempt()                { m.attempts.Inc() }
func (m *WorkerMetrics) ProviderCall(result string, d time.Duration) {
	m.provider.WithLabelValues(result).Observe(d.Seconds())
}

// WebhookMetrics implements application.WebhookMetrics.
type WebhookMetrics struct {
	deliveries *prometheus.CounterVec
	attempts   prometheus.Counter
}

func NewWebhookMetrics(reg prometheus.Registerer) *WebhookMetrics {
	f := promauto.With(reg)
	return &WebhookMetrics{
		deliveries: f.NewCounterVec(prometheus.CounterOpts{Name: "webhook_deliveries_total", Help: "Delivery attempts by result: delivered, retry or failed."}, []string{"result"}),
		attempts:   f.NewCounter(prometheus.CounterOpts{Name: "webhook_attempts_total", Help: "Webhook delivery attempts."}),
	}
}

func (m *WebhookMetrics) Result(result string) { m.deliveries.WithLabelValues(result).Inc() }
func (m *WebhookMetrics) Attempt()             { m.attempts.Inc() }
