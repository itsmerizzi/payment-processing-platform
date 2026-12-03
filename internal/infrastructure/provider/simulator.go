// Package provider has the simulated payment provider.
package provider

import (
	"context"
	"fmt"
	"time"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/domain"
)

// Simulator decides by the cents of the amount, so results can be triggered
// from curl: ending in 51 is declined, ending in 52 fails transiently, anything
// else is approved.
type Simulator struct {
	Latency time.Duration
}

func (s Simulator) Charge(ctx context.Context, p *domain.Payment) (application.ProviderResult, error) {
	if s.Latency > 0 {
		select {
		case <-time.After(s.Latency):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	switch p.AmountCents % 100 {
	case 51:
		return application.ProviderDeclined, nil
	case 52:
		return "", fmt.Errorf("%w: simulated provider outage", application.ErrProviderTransient)
	}
	return application.ProviderApproved, nil
}
