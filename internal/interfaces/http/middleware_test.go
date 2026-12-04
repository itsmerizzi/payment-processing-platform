package http_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/application/fakes"
	apihttp "payment-processing-platform/internal/interfaces/http"
)

type recorder struct {
	requests           []string
	replays, conflicts int
}

func (r *recorder) Request(method, route string, status int, _ time.Duration) {
	r.requests = append(r.requests, method+" "+route+" "+http.StatusText(status))
}
func (r *recorder) IdempotencyReplay()   { r.replays++ }
func (r *recorder) IdempotencyConflict() { r.conflicts++ }

func instrumented(rec *recorder, ready func(context.Context) error) (http.Handler, *bytes.Buffer) {
	repo := fakes.NewRepo()
	clock := fakes.FixedClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	api := apihttp.NewHandler(application.NewCreatePayment(repo, &fakes.SeqIDs{}, clock), application.NewGetPayment(repo), fakeAuth{},
		apihttp.WithMetrics(rec), apihttp.WithReadiness(ready))
	logs := &bytes.Buffer{}
	return apihttp.Middleware(api, slog.New(slog.NewJSONHandler(logs, nil)), rec), logs
}

func TestMiddlewareRequestID(t *testing.T) {
	h, logs := instrumented(&recorder{}, nil)

	req := httptest.NewRequest("GET", "/payments/not-a-uuid", nil)
	req.Header.Set("X-Request-Id", "abc-123")
	req.Header.Set("Authorization", "Bearer key-a")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-Id"); got != "abc-123" {
		t.Fatalf("X-Request-Id = %q, want the caller's", got)
	}
	if out := logs.String(); !strings.Contains(out, `"request_id":"abc-123"`) || !strings.Contains(out, `"status":400`) {
		t.Fatalf("log = %s", out)
	}

	// A missing or unsafe id is replaced by a generated one.
	for _, bad := range []string{"", "has space", strings.Repeat("x", 129)} {
		req := httptest.NewRequest("GET", "/healthz", nil)
		if bad != "" {
			req.Header.Set("X-Request-Id", bad)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("X-Request-Id"); got == bad || len(got) != 36 {
			t.Fatalf("for %q got X-Request-Id %q, want a generated UUID", bad, got)
		}
	}
}

func TestMiddlewareMetricsAndNoSecretsInLogs(t *testing.T) {
	m := &recorder{}
	h, logs := instrumented(m, nil)
	body := `{"amount": 1000, "currency": "BRL", "callback_url": "https://client.example/hook"}`

	do(h, "POST", "/payments", "k1", body)
	do(h, "POST", "/payments", "k1", body)                                 // replay
	do(h, "POST", "/payments", "k1", `{"amount": 999, "currency": "BRL"}`) // conflict
	do(h, "GET", "/nope", "", "")                                          // unmatched
	do(h, "GET", "/healthz", "", "")                                       // probes are not counted

	want := []string{"POST /payments Created", "POST /payments OK", "POST /payments Unprocessable Entity", "GET unmatched Not Found"}
	if strings.Join(m.requests, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %v, want %v", m.requests, want)
	}
	if m.replays != 1 || m.conflicts != 1 {
		t.Fatalf("replays=%d conflicts=%d, want 1 and 1", m.replays, m.conflicts)
	}
	for _, leaked := range []string{"client.example", "k1", "amount"} {
		if strings.Contains(logs.String(), leaked) {
			t.Fatalf("logs contain %q: %s", leaked, logs)
		}
	}
	if !strings.Contains(logs.String(), `"msg":"payment created"`) || !strings.Contains(logs.String(), `"payment_id"`) {
		t.Fatalf("logs lack the payment_id of the created payment: %s", logs)
	}
}

func TestReadyz(t *testing.T) {
	var down error
	h, _ := instrumented(&recorder{}, func(context.Context) error { return down })
	if rec := do(h, "GET", "/readyz", "", ""); rec.Code != 200 {
		t.Fatalf("ready = %d", rec.Code)
	}
	down = errors.New("db down")
	if rec := do(h, "GET", "/readyz", "", ""); rec.Code != 503 {
		t.Fatalf("not ready = %d, want 503", rec.Code)
	}
}
