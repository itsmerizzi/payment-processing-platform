package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/config"
	"payment-processing-platform/internal/infrastructure/observability"
	"payment-processing-platform/internal/infrastructure/postgres"
	"payment-processing-platform/internal/infrastructure/system"
	"payment-processing-platform/internal/infrastructure/webhook"
)

func main() {
	observability.SetupLogger("webhook-dispatcher")
	if err := run(); err != nil {
		slog.Error("webhook dispatcher stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	secret := os.Getenv("WEBHOOK_SECRET")
	if secret == "" {
		return errors.New("WEBHOOK_SECRET is required")
	}
	interval, err := config.Duration("WEBHOOK_POLL_INTERVAL", time.Second)
	if err != nil {
		return err
	}
	batch, err := config.Int("WEBHOOK_BATCH_SIZE", 10)
	if err != nil {
		return err
	}
	maxAttempts, err := config.Int("WEBHOOK_MAX_ATTEMPTS", 8)
	if err != nil {
		return err
	}
	timeout, err := config.Duration("WEBHOOK_TIMEOUT", 5*time.Second)
	if err != nil {
		return err
	}
	backoffBase, err := config.Duration("WEBHOOK_BACKOFF_BASE", 2*time.Second)
	if err != nil {
		return err
	}
	backoffMax, err := config.Duration("WEBHOOK_BACKOFF_MAX", time.Minute)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return err
	}

	reg := observability.NewRegistry()
	store := postgres.NewWebhooks(pool)
	observability.PendingGauge(reg, "webhook_deliveries_pending", "Webhook deliveries waiting to be sent.", store.CountPending)
	observability.ServeAdmin(ctx, config.String("METRICS_ADDR", ":9100"), reg, pool.Ping)

	uc := application.NewDispatchWebhooks(store, webhook.NewSender(secret, timeout), system.Clock{},
		application.Backoff{Base: backoffBase, Max: backoffMax}, maxAttempts, batch, slog.Default()).
		WithMetrics(observability.NewWebhookMetrics(reg))
	slog.Info("webhook dispatcher started", "interval", interval, "batch", batch, "max_attempts", maxAttempts,
		"timeout", timeout, "backoff_base", backoffBase, "backoff_max", backoffMax)
	uc.Run(ctx, interval)
	slog.Info("shutting down")
	return nil
}
