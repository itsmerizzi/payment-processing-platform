package application

import (
	"context"
	"errors"
)

// ErrUnauthorized covers a missing, unknown or revoked API key; callers must
// not be told which.
var ErrUnauthorized = errors.New("invalid API key")

// Principal is who an API key belongs to. KeyPrefix is the visible part of the
// key, safe to log.
type Principal struct {
	MerchantID string
	KeyPrefix  string
}

// Authenticator resolves a raw API key. It returns ErrUnauthorized when the
// key is unknown or revoked; any other error is a failure of the system.
type Authenticator interface {
	Authenticate(ctx context.Context, apiKey string) (Principal, error)
}
