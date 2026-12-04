// Command webhook-receiver is a development service that plays the client side
// of the webhooks: it verifies the signature, logs each delivery and can fail
// the first WEBHOOK_RECEIVER_FAIL_FIRST requests of every event to show retries.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"payment-processing-platform/internal/config"
	"payment-processing-platform/internal/infrastructure/observability"
	"payment-processing-platform/internal/infrastructure/webhook"
)

func main() {
	observability.SetupLogger("webhook-receiver")
	if err := run(); err != nil {
		slog.Error("webhook receiver stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	secrets, err := parseSecrets(os.Getenv("WEBHOOK_SECRETS"))
	if err != nil {
		return err
	}
	tolerance, err := config.Duration("WEBHOOK_TOLERANCE", 5*time.Minute)
	if err != nil {
		return err
	}
	failFirst := 0
	if v := os.Getenv("WEBHOOK_RECEIVER_FAIL_FIRST"); v != "" {
		if failFirst, err = strconv.Atoi(v); err != nil || failFirst < 0 {
			return errors.New("WEBHOOK_RECEIVER_FAIL_FIRST must be a non-negative integer")
		}
	}

	r := &receiver{secrets: secrets, tolerance: tolerance, failFirst: failFirst, seen: map[string]*event{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks", r.handle)
	mux.HandleFunc("GET /events", r.events)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := &http.Server{Addr: config.String("HTTP_ADDR", ":9000"), Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	slog.Info("webhook receiver started", "addr", srv.Addr, "fail_first", failFirst, "tolerance", tolerance)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type event struct {
	ID        string `json:"id"`
	Merchant  string `json:"merchant"` // label of the secret that verified the signature
	Type      string `json:"type"`
	PaymentID string `json:"payment_id"`
	Status    string `json:"status"`
	Requests  int    `json:"requests"`
	accepted  bool
}

// events lists the accepted events of a payment (?payment_id=), so the end-to-end
// test can check what the client received.
func (rc *receiver) events(w http.ResponseWriter, req *http.Request) {
	pid := req.URL.Query().Get("payment_id")
	rc.mu.Lock()
	out := []event{}
	for _, e := range rc.seen {
		if e.accepted && (pid == "" || e.PaymentID == pid) {
			out = append(out, *e)
		}
	}
	rc.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

type receiver struct {
	secrets   []labeledSecret
	tolerance time.Duration
	failFirst int

	mu   sync.Mutex
	seen map[string]*event // shortcut: grows forever, fine for a dev service
}

func (rc *receiver) handle(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	id := req.Header.Get(webhook.HeaderID)
	merchant, err := rc.verify(req, body)
	if err != nil {
		slog.Warn("webhook rejected", "event_id", id, "reason", err)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	var ev struct {
		Type string `json:"type"`
		Data struct {
			PaymentID string `json:"payment_id"`
			Status    string `json:"status"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &ev)

	rc.mu.Lock()
	e := rc.seen[id]
	if e == nil {
		e = &event{ID: id, Merchant: merchant, Type: ev.Type, PaymentID: ev.Data.PaymentID, Status: ev.Data.Status}
		rc.seen[id] = e
	}
	e.Requests++
	attempt, duplicate, fail := e.Requests, e.accepted, e.Requests <= rc.failFirst && !e.accepted
	if !fail {
		e.accepted = true
	}
	rc.mu.Unlock()

	log := slog.With("event_id", id, "type", ev.Type, "payment_id", ev.Data.PaymentID, "attempt", attempt, "signature", "valid", "merchant", merchant)
	switch {
	case fail:
		log.Warn("webhook received, failing on purpose")
		http.Error(w, "simulated failure", http.StatusServiceUnavailable)
	case duplicate:
		log.Info("webhook duplicate ignored")
		w.WriteHeader(http.StatusOK)
	default:
		log.Info("webhook accepted")
		w.WriteHeader(http.StatusOK)
	}
}

// labeledSecret is the webhook secret of one merchant, named so the tests and
// the logs can tell which merchant a delivery was signed for.
type labeledSecret struct{ label, secret string }

// parseSecrets reads "label=secret,label=secret".
func parseSecrets(s string) ([]labeledSecret, error) {
	var out []labeledSecret
	for _, part := range strings.Split(s, ",") {
		label, secret, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || label == "" || secret == "" {
			return nil, errors.New("WEBHOOK_SECRETS is required, as label=secret[,label=secret...]")
		}
		out = append(out, labeledSecret{label, secret})
	}
	return out, nil
}

// verify tries each secret; the first that validates the signature names the
// merchant. A bad timestamp (stale) is final: it is not retried with another secret.
func (rc *receiver) verify(req *http.Request, body []byte) (string, error) {
	var last error
	for _, s := range rc.secrets {
		err := webhook.Verify(s.secret, req.Header.Get(webhook.HeaderTimestamp), req.Header.Get(webhook.HeaderSignature), body, time.Now(), rc.tolerance)
		if err == nil {
			return s.label, nil
		}
		if !errors.Is(err, webhook.ErrBadSignature) {
			return "", err
		}
		last = err
	}
	return "", last
}
