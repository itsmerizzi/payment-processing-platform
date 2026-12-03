package provider

import (
	"context"
	"errors"
	"testing"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
)

func TestSimulator(t *testing.T) {
	tests := []struct {
		cents   int64
		want    application.ProviderResult
		wantErr error
	}{
		{1000, application.ProviderApproved, nil},
		{1051, application.ProviderDeclined, nil},
		{51, application.ProviderDeclined, nil},
		{1052, "", application.ErrProviderTransient},
		{1099, application.ProviderApproved, nil},
	}
	for _, tc := range tests {
		got, err := Simulator{}.Charge(context.Background(), &domain.Payment{AmountCents: tc.cents})
		if got != tc.want || !errors.Is(err, tc.wantErr) {
			t.Errorf("%d: got %q, %v", tc.cents, got, err)
		}
	}
}
