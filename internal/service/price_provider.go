package service

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/shopspring/decimal"
)

var ErrPriceProviderDown = errors.New("external stock price API unavailable")

// PriceProvider fetches latest NSE/BSE prices for given stock symbols.
type PriceProvider interface {
	FetchPrices(ctx context.Context, stocks []domain.Stock) (map[string]decimal.Decimal, error)
}

// MockNSEPriceProvider simulates an hourly NSE/BSE price feed using a bounded random walk (-2% to +2%).
type MockNSEPriceProvider struct {
	mu           sync.Mutex
	rng          *rand.Rand
	simulateDown bool
	defaultBase  decimal.Decimal
}

func NewMockNSEPriceProvider(simulateDown bool) *MockNSEPriceProvider {
	return &MockNSEPriceProvider{
		rng:          rand.New(rand.NewSource(time.Now().UnixNano())),
		simulateDown: simulateDown,
		defaultBase:  decimal.NewFromInt(1000),
	}
}

// SetSimulateDown toggles simulated price API downtime (useful for testing stale-price fallback).
func (p *MockNSEPriceProvider) SetSimulateDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.simulateDown = down
}

func (p *MockNSEPriceProvider) FetchPrices(ctx context.Context, stocks []domain.Stock) (map[string]decimal.Decimal, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.simulateDown {
		return nil, ErrPriceProviderDown
	}

	result := make(map[string]decimal.Decimal, len(stocks))
	for _, stock := range stocks {
		base := stock.LatestPriceINR
		if !base.GreaterThan(decimal.Zero) {
			base = p.defaultBase
		}
		// Random move between -2.0% and +2.0% per tick, bounded above 1.0000 INR.
		pctDelta := (p.rng.Float64()*0.04 - 0.02)
		multiplier := decimal.NewFromFloat(1.0 + pctDelta)
		nextPrice := base.Mul(multiplier).RoundBank(domain.INRScale)
		if !nextPrice.GreaterThan(decimal.Zero) {
			nextPrice = decimal.NewFromInt(1).Round(domain.INRScale)
		}
		result[stock.Symbol] = nextPrice
	}
	return result, nil
}
