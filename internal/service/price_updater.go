package service

import (
	"context"
	"time"

	"github.com/abhisurya1c/Stocky/internal/repository"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
)

// PriceUpdater periodically fetches latest NSE/BSE stock prices and persists snapshots.
// On provider downtime, it retries with exponential backoff, preserves last known prices,
// and marks prices older than staleThreshold as stale.
type PriceUpdater struct {
	repo           repository.Repository
	provider       PriceProvider
	logger         *logrus.Logger
	location       *time.Location
	interval       time.Duration
	staleThreshold time.Duration
	apiTimeout     time.Duration
	maxRetries     int
}

func NewPriceUpdater(
	repo repository.Repository,
	provider PriceProvider,
	logger *logrus.Logger,
	location *time.Location,
	interval, staleThreshold, apiTimeout time.Duration,
	maxRetries int,
) *PriceUpdater {
	if maxRetries < 1 {
		maxRetries = 1
	}
	return &PriceUpdater{
		repo:           repo,
		provider:       provider,
		logger:         logger,
		location:       location,
		interval:       interval,
		staleThreshold: staleThreshold,
		apiTimeout:     apiTimeout,
		maxRetries:     maxRetries,
	}
}

// Start runs the background hourly price-refresh loop until ctx is canceled.
func (u *PriceUpdater) Start(ctx context.Context) {
	u.logger.WithFields(logrus.Fields{
		"interval":        u.interval.String(),
		"stale_threshold": u.staleThreshold.String(),
	}).Info("starting hourly stock price updater")

	// Run an initial refresh at startup without blocking main if provider fails.
	if _, err := u.RefreshOnce(ctx); err != nil {
		u.logger.WithError(err).Warn("initial stock price refresh failed; retaining existing prices")
	}

	ticker := time.NewTicker(u.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			u.logger.Info("stopping hourly stock price updater")
			return
		case <-ticker.C:
			if _, err := u.RefreshOnce(ctx); err != nil {
				u.logger.WithError(err).Warn("scheduled stock price refresh failed; fallback to last known prices")
			}
		}
	}
}

// RefreshOnce fetches prices with retry + exponential backoff and persists them.
func (u *PriceUpdater) RefreshOnce(ctx context.Context) (map[string]decimal.Decimal, error) {
	stocks, err := u.repo.ListActiveStocks(ctx)
	if err != nil {
		return nil, err
	}
	if len(stocks) == 0 {
		return map[string]decimal.Decimal{}, nil
	}

	var prices map[string]decimal.Decimal
	var fetchErr error

	backoff := 200 * time.Millisecond
	for attempt := 1; attempt <= u.maxRetries; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, u.apiTimeout)
		prices, fetchErr = u.provider.FetchPrices(reqCtx, stocks)
		cancel()
		if fetchErr == nil {
			break
		}

		u.logger.WithFields(logrus.Fields{
			"attempt": attempt,
			"max":     u.maxRetries,
			"error":   fetchErr.Error(),
		}).Warn("stock price API attempt failed")

		if attempt < u.maxRetries {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
				backoff *= 2
			}
		}
	}

	now := time.Now().UTC()
	if fetchErr != nil {
		staleCount, markErr := u.repo.MarkStalePrices(ctx, now.Add(-u.staleThreshold))
		if markErr != nil {
			u.logger.WithError(markErr).Error("failed to mark stale prices during price API downtime")
		} else if staleCount > 0 {
			u.logger.WithField("stale_stocks", staleCount).Warn("marked stocks with stale prices due to price API downtime")
		}
		return nil, fetchErr
	}

	priceDate := now.In(u.location).Format("2006-01-02")
	if err := u.repo.RecordStockPrices(ctx, prices, "MOCK_NSE_FEED", now, priceDate); err != nil {
		return nil, err
	}

	u.logger.WithFields(logrus.Fields{
		"updated_symbols": len(prices),
		"price_date":      priceDate,
	}).Info("updated hourly stock prices")

	return prices, nil
}
