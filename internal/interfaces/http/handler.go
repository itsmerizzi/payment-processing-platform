// Package http exposes the payment use cases as a REST API.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
)

type Handler struct {
	create  *application.CreatePayment
	get     *application.GetPayment
	metrics Metrics
	ready   func(context.Context) error
}

type Option func(*Handler)

func WithMetrics(m Metrics) Option { return func(h *Handler) { h.metrics = m } }

// WithReadiness sets the check behind /readyz (e.g. a database ping).
func WithReadiness(f func(context.Context) error) Option { return func(h *Handler) { h.ready = f } }

// NewHandler serves /payments* behind API-key authentication; the probes stay open.
func NewHandler(create *application.CreatePayment, get *application.GetPayment, auth application.Authenticator, opts ...Option) http.Handler {
	h := &Handler{create: create, get: get, metrics: nopMetrics{}}
	for _, o := range opts {
		o(h)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /payments", requireAuth(auth, h.createPayment))
	mux.HandleFunc("GET /payments/{id}", requireAuth(auth, h.getPayment))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", h.readyz)
	return mux
}

func (h *Handler) readyz(w http.ResponseWriter, r *http.Request) {
	if h.ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := h.ready(ctx); err != nil {
			logger(r.Context()).Warn("not ready", "error", err)
			writeError(w, http.StatusServiceUnavailable, "not_ready", "dependencies unavailable")
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

type createRequest struct {
	Amount      int64  `json:"amount"`
	Currency    string `json:"currency"`
	CallbackURL string `json:"callback_url"`
}

type paymentResponse struct {
	ID          string    `json:"id"`
	Amount      int64     `json:"amount"`
	Currency    string    `json:"currency"`
	Status      string    `json:"status"`
	CallbackURL string    `json:"callback_url,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func toResponse(p *domain.Payment) paymentResponse {
	return paymentResponse{p.ID, p.AmountCents, p.Currency, string(p.Status), p.CallbackURL, p.CreatedAt, p.UpdatedAt}
}

func (h *Handler) createPayment(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createRequest
	if err := dec.Decode(&req); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_body", "body must be a single JSON object with amount (integer cents) and currency")
		return
	}
	p, created, err := h.create.Execute(r.Context(), application.CreatePaymentInput{
		MerchantID:     merchantID(r.Context()),
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		AmountCents:    req.Amount,
		Currency:       req.Currency,
		CallbackURL:    req.CallbackURL,
	})
	if err != nil {
		if errors.Is(err, application.ErrIdempotencyConflict) {
			h.metrics.IdempotencyConflict()
			logger(r.Context()).Warn("idempotency key reused with a different body")
		}
		handleError(w, r, err)
		return
	}
	status := http.StatusOK // replay of an earlier request
	if created {
		status = http.StatusCreated
		logger(r.Context()).Info("payment created", "payment_id", p.ID)
	} else {
		h.metrics.IdempotencyReplay()
		logger(r.Context()).Info("idempotent replay", "payment_id", p.ID)
	}
	writeJSON(w, status, toResponse(p))
}

func (h *Handler) getPayment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "id must be a UUID")
		return
	}
	p, err := h.get.Execute(r.Context(), merchantID(r.Context()), id)
	if err != nil {
		handleError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toResponse(p))
}

func handleError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, application.ErrInvalidIdempotencyKey):
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", err.Error())
	case errors.Is(err, domain.ErrInvalidAmount), errors.Is(err, domain.ErrInvalidCurrency), errors.Is(err, domain.ErrInvalidCallbackURL):
		writeError(w, http.StatusBadRequest, "validation_error", err.Error())
	case errors.Is(err, application.ErrIdempotencyConflict):
		writeError(w, http.StatusUnprocessableEntity, "idempotency_conflict", err.Error())
	case errors.Is(err, application.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		logger(r.Context()).Error("unexpected error", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
