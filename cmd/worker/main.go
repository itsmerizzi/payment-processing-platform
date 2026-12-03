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
	"payment-processing-platform/internal/infrastructure/provider"
	"payment-processing-platform/internal/infrastructure/queue"
	"payment-processing-platform/internal/infrastructure/system"
)

func main() {
	if err := run(); err != nil {
		slog.Error("worker stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	maxAttempts, err := config.Int("WORKER_MAX_ATTEMPTS", 5)
	if err != nil {
		return err
	}
	latency, err := config.Duration("PROVIDER_LATENCY", 0)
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

	uc := application.NewProcessPayment(postgres.NewRepository(pool), provider.Simulator{Latency: latency}, system.Clock{}, maxAttempts)
	slog.Info("worker started", "max_attempts", maxAttempts, "provider_latency", latency)

	for ctx.Err() == nil {
		msgs, err := q.Receive(ctx, 10, 10)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("receive failed", "err", err)
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
			}
			continue
		}
		for _, m := range msgs {
			if ctx.Err() != nil {
				break // unprocessed messages reappear after the visibility timeout
			}
			// An in-flight message finishes even after SIGTERM.
			handle(context.WithoutCancel(ctx), uc, q, m)
		}
	}
	slog.Info("shutting down")
	return nil
}

func handle(ctx context.Context, uc *application.ProcessPayment, q *queue.SQS, m queue.Received) {
	err := uc.Execute(ctx, m.Message)
	switch {
	case err == nil:
		slog.Info("message processed", "body", string(m.Body), "receive_count", m.ReceiveCount)
	case errors.Is(err, application.ErrUnprocessable):
		slog.Error("dropping message", "err", err)
	default:
		// Not deleted: it comes back after the visibility timeout.
		slog.Warn("processing failed, will be redelivered", "err", err, "body", string(m.Body), "receive_count", m.ReceiveCount)
		return
	}
	if err := q.Delete(ctx, m); err != nil {
		slog.Error("delete failed", "err", err)
	}
}
