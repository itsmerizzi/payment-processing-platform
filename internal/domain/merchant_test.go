package domain

import (
	"errors"
	"testing"
	"time"
)

func TestNewMerchant(t *testing.T) {
	m, err := NewMerchant("id-1", "  Loja 1 ", time.Time{})
	if err != nil || m.Name != "Loja 1" || m.ID != "id-1" {
		t.Fatalf("m=%+v err=%v", m, err)
	}
	if _, err := NewMerchant("id-1", "   ", time.Time{}); !errors.Is(err, ErrInvalidMerchantName) {
		t.Fatalf("err = %v", err)
	}
}
