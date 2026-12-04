package http

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Metrics is what the API reports; the Prometheus implementation lives in the
// infrastructure layer.
type Metrics interface {
	Request(method, route string, status int, d time.Duration)
	IdempotencyReplay()
	IdempotencyConflict()
}

type nopMetrics struct{}

func (nopMetrics) Request(string, string, int, time.Duration) {}
func (nopMetrics) IdempotencyReplay()                         {}
func (nopMetrics) IdempotencyConflict()                       {}

const HeaderRequestID = "X-Request-Id"

type ctxKey struct{}

// logger returns the request's logger (it carries request_id), or the default.
func logger(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(ctxKey{}).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}

// validRequestID accepts the caller's X-Request-Id only when it is short and
// printable, so it is safe to log and echo.
func validRequestID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Middleware assigns a request_id (the caller's X-Request-Id or a new one, also
// returned in the response header), logs one line per request and records the
// request metrics. It never logs headers or bodies. Probes are logged at debug
// level and left out of the metrics.
func Middleware(next http.Handler, log *slog.Logger, m Metrics) http.Handler {
	if m == nil {
		m = nopMetrics{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(HeaderRequestID)
		if !validRequestID(id) {
			id = uuid.NewString()
		}
		w.Header().Set(HeaderRequestID, id)
		rl := log.With("request_id", id)
		info := &reqInfo{}
		r = r.WithContext(context.WithValue(context.WithValue(r.Context(), ctxKey{}, rl), infoKey{}, info))
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}

		start := time.Now()
		next.ServeHTTP(sw, r)
		took := time.Since(start)

		// The mux fills r.Pattern ("GET /payments/{id}"); unmatched requests
		// share one label so scanners cannot create endless series.
		route := "unmatched"
		if _, p, ok := strings.Cut(r.Pattern, " "); ok {
			route = p
		}
		attrs := []any{"method", r.Method, "route", route, "status", sw.status, "duration_ms", took.Milliseconds()}
		if info.merchantID != "" {
			attrs = append(attrs, "merchant_id", info.merchantID, "key_prefix", info.keyPrefix)
		}
		if id := r.PathValue("id"); id != "" {
			attrs = append(attrs, "payment_id", id)
		}
		if route == "/healthz" || route == "/readyz" {
			rl.Debug("request", attrs...)
			return
		}
		m.Request(r.Method, route, sw.status, took)
		rl.Info("request", attrs...)
	})
}
