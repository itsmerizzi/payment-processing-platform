package domain

import (
	"errors"
	"strings"
	"time"
)

var ErrInvalidMerchantName = errors.New("merchant name must not be empty")

// Merchant is the owner of payments and API keys. Every payment belongs to one.
type Merchant struct {
	ID        string
	Name      string
	CreatedAt time.Time
}

func NewMerchant(id, name string, now time.Time) (*Merchant, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrInvalidMerchantName
	}
	return &Merchant{ID: id, Name: name, CreatedAt: now}, nil
}
