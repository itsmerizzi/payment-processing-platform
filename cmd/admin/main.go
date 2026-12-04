// Command admin manages merchants and API keys straight in the database (there
// is no admin API on purpose). Secrets are printed once and never stored in the
// clear: only the key's hash is kept.
//
//	admin create-merchant --name shop [--webhook-secret S]
//	admin create-key --merchant <merchant id>
//	admin revoke-key --key <key id or prefix>
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-processing-platform/internal/domain"
	"payment-processing-platform/internal/infrastructure/apikey"
	"payment-processing-platform/internal/infrastructure/postgres"
	"payment-processing-platform/internal/infrastructure/system"
)

const usage = `usage:
  admin create-merchant --name <name> [--webhook-secret <secret>]
  admin create-key      --merchant <merchant id>
  admin revoke-key      --key <key id or prefix>`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, errOut io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(errOut)
	var name, secret, merchant, key string
	switch cmd {
	case "create-merchant":
		fs.StringVar(&name, "name", "", "merchant name (required)")
		fs.StringVar(&secret, "webhook-secret", "", "DEV ONLY: use this webhook secret instead of a random one")
	case "create-key":
		fs.StringVar(&merchant, "merchant", "", "merchant id (required)")
	case "revoke-key":
		fs.StringVar(&key, "key", "", "key id or prefix (required)")
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	store, now := postgres.NewMerchants(pool), time.Now().UTC().Truncate(time.Microsecond)

	switch cmd {
	case "create-merchant":
		return createMerchant(ctx, store, name, secret, now, out, errOut)
	case "create-key":
		if _, err := uuid.Parse(merchant); err != nil {
			return errors.New("--merchant must be a merchant id (UUID)")
		}
		id, k, err := newKey()
		if err != nil {
			return err
		}
		if err := store.CreateKey(ctx, merchant, id, k, now); err != nil {
			return err
		}
		fmt.Fprintln(errOut, "Save the API key now: it cannot be shown again.")
		fmt.Fprintf(out, "key_id: %s\napi_key: %s\n", id, k.Plain)
		return nil
	default: // revoke-key
		if key == "" {
			return errors.New("--key is required")
		}
		if err := store.RevokeKey(ctx, key, now); err != nil {
			return err
		}
		fmt.Fprintln(out, "revoked")
		return nil
	}
}

func createMerchant(ctx context.Context, store *postgres.Merchants, name, secret string, now time.Time, out, errOut io.Writer) error {
	mid, err := (system.UUIDv7{}).NewID()
	if err != nil {
		return err
	}
	m, err := domain.NewMerchant(mid, name, now)
	if err != nil {
		return err
	}
	if secret == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		secret = "whsec_" + hex.EncodeToString(b)
	}
	kid, k, err := newKey()
	if err != nil {
		return err
	}
	if err := store.CreateMerchant(ctx, m, secret, kid, k); err != nil {
		return err
	}
	fmt.Fprintln(errOut, "Save the API key and the webhook secret now: they cannot be shown again.")
	fmt.Fprintf(out, "merchant_id: %s\nkey_id: %s\napi_key: %s\nwebhook_secret: %s\n", m.ID, kid, k.Plain, secret)
	return nil
}

func newKey() (string, apikey.Key, error) {
	id, err := (system.UUIDv7{}).NewID()
	if err != nil {
		return "", apikey.Key{}, err
	}
	k, err := apikey.Generate()
	return id, k, err
}
