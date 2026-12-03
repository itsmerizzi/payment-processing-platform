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
	"payment-processing-platform/internal/infrastructure/queue"
)

func main() {
	observability.SetupLogger("outbox")
	if err := run(); err != nil {
		slog.Error("outbox publisher stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	interval, err := config.Duration("OUTBOX_POLL_INTERVAL", time.Second)
	if err != nil {
		return err
	}
	batch, err := config.Int("OUTBOX_BATCH_SIZE", 10)
	if err != nil {
		return err
	}

	backoffBase, err := config.Duration("OUTBOX_BACKOFF_BASE", time.Second)
	if err != nil {
		return err
	}
	backoffMax, err := config.Duration("OUTBOX_BACKOFF_MAX", 30*time.Second)
	if err != nil {
		return err
	}

	// 0 keeps published events forever.
	retention, err := config.Duration("OUTBOX_RETENTION", 7*24*time.Hour)
	if err != nil {
		return err
	}
	cleanupEvery, err := config.Duration("OUTBOX_CLEANUP_INTERVAL", time.Minute)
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
	q, err := queue.New(ctx, os.Getenv("SQS_ENDPOINT"), config.String("SQS_QUEUE_NAME", "payments"))
	if err != nil {
		return err
	}

	reg := observability.NewRegistry()
	store := postgres.NewOutbox(pool)
	observability.PendingGauge(reg, "outbox_pending_events", "Events waiting to be sent to the queue.", store.CountPending)
	observability.ServeAdmin(ctx, config.String("METRICS_ADDR", ":9100"), reg, func(ctx context.Context) error {
		if err := pool.Ping(ctx); err != nil {
			return err
		}
		return q.Ping(ctx)
	})

	uc := application.NewPublishOutbox(store, q, batch).
		WithMetrics(observability.NewOutboxMetrics(reg)).
		WithRetention(retention, cleanupEvery)
	slog.Info("outbox publisher started", "interval", interval, "batch", batch, "backoff_base", backoffBase, "backoff_max", backoffMax,
		"retention", retention, "cleanup_interval", cleanupEvery)
	uc.Run(ctx, interval, application.Backoff{Base: backoffBase, Max: backoffMax}, slog.Default())
	slog.Info("shutting down")
	return nil
}
