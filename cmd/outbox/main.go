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
	"payment-processing-platform/internal/infrastructure/postgres"
	"payment-processing-platform/internal/infrastructure/queue"
)

func main() {
	if err := run(); err != nil {
		slog.Error("outbox publisher stopped", "err", err)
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

	uc := application.NewPublishOutbox(postgres.NewOutbox(pool), q, batch)
	slog.Info("outbox publisher started", "interval", interval, "batch", batch, "backoff_base", backoffBase, "backoff_max", backoffMax)
	uc.Run(ctx, interval, application.Backoff{Base: backoffBase, Max: backoffMax}, slog.Default())
	slog.Info("shutting down")
	return nil
}
