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
	"sync"
	"syscall"
	"time"

	"payment-processing-platform/internal/config"
	"payment-processing-platform/internal/infrastructure/webhook"
)

func main() {
	if err := run(); err != nil {
		slog.Error("webhook receiver stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	secret := os.Getenv("WEBHOOK_SECRET")
	if secret == "" {
		return errors.New("WEBHOOK_SECRET is required")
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

	r := &receiver{secret: secret, tolerance: tolerance, failFirst: failFirst, seen: map[string]*event{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks", r.handle)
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
	requests int
	accepted bool
}

type receiver struct {
	secret    string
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
	if err := webhook.Verify(rc.secret, req.Header.Get(webhook.HeaderTimestamp), req.Header.Get(webhook.HeaderSignature), body, time.Now(), rc.tolerance); err != nil {
		slog.Warn("webhook rejected", "event_id", id, "reason", err)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	var ev struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(body, &ev)

	rc.mu.Lock()
	e := rc.seen[id]
	if e == nil {
		e = &event{}
		rc.seen[id] = e
	}
	e.requests++
	attempt, duplicate, fail := e.requests, e.accepted, e.requests <= rc.failFirst && !e.accepted
	if !fail {
		e.accepted = true
	}
	rc.mu.Unlock()

	log := slog.With("event_id", id, "type", ev.Type, "attempt", attempt, "signature", "valid")
	switch {
	case fail:
		log.Warn("webhook received, failing on purpose")
		http.Error(w, "simulated failure", http.StatusServiceUnavailable)
	case duplicate:
		log.Info("webhook duplicate ignored")
		w.WriteHeader(http.StatusOK)
	default:
		log.Info("webhook accepted", "body", string(body))
		w.WriteHeader(http.StatusOK)
	}
}
