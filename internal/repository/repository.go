package repository

import (
	"context"
	"time"

	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// RecordRewardParams carries validated parameters and computed fees into the repository transaction.
type RecordRewardParams struct {
	IdempotencyKey string
	RequestHash    string
	UserID         string
	Symbol         string
	Quantity       decimal.Decimal
	Reason         string
	RewardedAt     time.Time
	RewardDate     string
	ComputeFees    func(unitPriceINR decimal.Decimal) (grossValueINR decimal.Decimal, fees domain.FeeBreakdown)
}

// AdjustRewardParams carries validated parameters for a reward reversal or adjustment.
type AdjustRewardParams struct {
	IdempotencyKey string
	RequestHash    string
	ParentRewardID *uuid.UUID
	UserID         string
	Symbol         string
	DeltaQuantity  decimal.Decimal
	Reason         string
	AdjustedAt     time.Time
	AdjustedDate   string
}

// CorporateActionParams carries parameters for stock split, merger, or delisting.
type CorporateActionParams struct {
	IdempotencyKey   string
	ActionType       domain.CorporateActionType
	SourceSymbol     string
	TargetSymbol     string
	RatioNumerator   decimal.Decimal
	RatioDenominator decimal.Decimal
	EffectiveAt      time.Time
	EffectiveDate    string
	Notes            string
}

// Repository defines all persistence operations for Stocky.
type Repository interface {
	Ping(ctx context.Context) error
	RecordReward(ctx context.Context, params RecordRewardParams) (*domain.RewardResponse, error)
	AdjustReward(ctx context.Context, params AdjustRewardParams) (*domain.RewardResponse, error)
	ApplyCorporateAction(ctx context.Context, params CorporateActionParams) (*domain.CorporateActionResponse, error)
	GetTodayStocks(ctx context.Context, userID, todayDate, tzName string) (*domain.TodayStocksResponse, error)
	GetHistoricalINR(ctx context.Context, userID, todayDate, tzName string) (*domain.HistoricalINRResponse, error)
	GetStats(ctx context.Context, userID, todayDate, tzName string) (*domain.StatsResponse, error)
	GetPortfolio(ctx context.Context, userID string) (*domain.PortfolioResponse, error)
	ListActiveStocks(ctx context.Context) ([]domain.Stock, error)
	RecordStockPrices(ctx context.Context, prices map[string]decimal.Decimal, source string, recordedAt time.Time, priceDate string) error
	MarkStalePrices(ctx context.Context, staleBefore time.Time) (int64, error)
	CheckLedgerBalance(ctx context.Context) (*domain.LedgerBalanceCheck, error)
}
