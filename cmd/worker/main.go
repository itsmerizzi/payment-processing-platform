package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/config"
	"payment-processing-platform/internal/infrastructure/observability"
	"payment-processing-platform/internal/infrastructure/postgres"
	"payment-processing-platform/internal/infrastructure/provider"
	"payment-processing-platform/internal/infrastructure/queue"
	"payment-processing-platform/internal/infrastructure/system"
)

func main() {
	observability.SetupLogger("worker")
	if err := run(); err != nil {
		slog.Error("worker stopped", "error", err)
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

	concurrency, err := config.Int("WORKER_CONCURRENCY", 1)
	if err != nil {
		return err
	}
	backoffBase, err := config.Duration("WORKER_BACKOFF_BASE", time.Second)
	if err != nil {
		return err
	}
	backoffMax, err := config.Duration("WORKER_BACKOFF_MAX", 30*time.Second)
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

	if err := q.UseDLQ(ctx, config.String("SQS_DLQ_NAME", "payments-dlq")); err != nil {
		return err
	}
	// The worker must reach FAILED before the queue's redrive moves a valid
	// payment's message to the DLQ with no final state (ADR 0004).
	maxReceive, err := q.MaxReceiveCount(ctx)
	if err != nil {
		return err
	}
	if maxReceive > 0 && maxAttempts >= maxReceive {
		return fmt.Errorf("WORKER_MAX_ATTEMPTS (%d) must be lower than the queue's maxReceiveCount (%d)", maxAttempts, maxReceive)
	}

	reg := observability.NewRegistry()
	metrics := observability.NewWorkerMetrics(reg)
	observability.ServeAdmin(ctx, config.String("METRICS_ADDR", ":9100"), reg, func(ctx context.Context) error {
		if err := pool.Ping(ctx); err != nil {
			return err
		}
		return q.Ping(ctx)
	})

	uc := application.NewProcessPayment(postgres.NewRepository(pool), provider.Simulator{Latency: latency}, system.UUIDv7{}, system.Clock{}, maxAttempts).WithMetrics(metrics)
	consumer := application.NewConsumer(uc, q, application.Backoff{Base: backoffBase, Max: backoffMax}, slog.Default()).WithMetrics(metrics)
	slog.Info("worker started", "max_attempts", maxAttempts, "queue_max_receive_count", maxReceive,
		"backoff_base", backoffBase, "backoff_max", backoffMax, "provider_latency", latency, "concurrency", concurrency)

	// Each loop handles its own batch one message at a time, so a message's
	// time in flight is the same as with a single loop (visibility timeout).
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			receiveLoop(ctx, q, consumer)
		}()
	}
	wg.Wait()
	slog.Info("shutting down")
	return nil
}

func receiveLoop(ctx context.Context, q *queue.SQS, consumer *application.Consumer) {
	for ctx.Err() == nil {
		msgs, err := q.Receive(ctx, 10, 10)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("receive failed", "error", err)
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
			consumer.Handle(context.WithoutCancel(ctx), m)
		}
	}
}
