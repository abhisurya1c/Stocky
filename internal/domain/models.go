package domain

import (
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

const (
	StockScale int32 = 6 // NUMERIC(18, 6)
	INRScale   int32 = 4 // NUMERIC(18, 4)
)

var (
	ErrInvalidInput         = errors.New("invalid input")
	ErrNotFound             = errors.New("resource not found")
	ErrIdempotencyConflict  = errors.New("idempotency key reused with different request payload")
	ErrStockInactive        = errors.New("stock is not active for rewards")
	ErrPriceUnavailable     = errors.New("no valid stock price available")
	ErrInsufficientHoldings = errors.New("insufficient user stock holdings for adjustment/reversal")
	ErrAlreadyReversed      = errors.New("reward has already been fully reversed")
)

type StockStatus string

const (
	StockStatusActive    StockStatus = "ACTIVE"
	StockStatusSuspended StockStatus = "SUSPENDED"
	StockStatusDelisted  StockStatus = "DELISTED"
	StockStatusMerged    StockStatus = "MERGED"
)

type RewardEventType string

const (
	EventTypeReward          RewardEventType = "REWARD"
	EventTypeReversal        RewardEventType = "REVERSAL"
	EventTypeAdjustment      RewardEventType = "ADJUSTMENT"
	EventTypeCorporateAction RewardEventType = "CORPORATE_ACTION"
)

type CorporateActionType string

const (
	CorporateActionSplit     CorporateActionType = "SPLIT"
	CorporateActionMerger    CorporateActionType = "MERGER"
	CorporateActionDelisting CorporateActionType = "DELISTING"
)

// Stock represents an NSE/BSE listed stock tracked by Stocky.
type Stock struct {
	Symbol           string          `json:"symbol"`
	CompanyName      string          `json:"company_name"`
	Exchange         string          `json:"exchange"`
	ISIN             string          `json:"isin,omitempty"`
	Status           StockStatus     `json:"status"`
	MergedIntoSymbol *string         `json:"merged_into_symbol,omitempty"`
	DelistedAt       *time.Time      `json:"delisted_at,omitempty"`
	LatestPriceINR   decimal.Decimal `json:"latest_price_inr"`
	LatestPriceAt    *time.Time      `json:"latest_price_at,omitempty"`
	IsPriceStale     bool            `json:"is_price_stale"`
}

// RewardRequest is the payload for POST /reward.
type RewardRequest struct {
	IdempotencyKey string          `json:"idempotency_key"`
	UserID         string          `json:"user_id" binding:"required"`
	Symbol         string          `json:"symbol" binding:"required"`
	Quantity       decimal.Decimal `json:"quantity" binding:"required"`
	Reason         string          `json:"reason"`
	RewardedAt     *time.Time      `json:"rewarded_at"`
}

// AdjustmentRequest is the payload for POST /reward/adjust (refunds/adjustments).
type AdjustmentRequest struct {
	IdempotencyKey string          `json:"idempotency_key"`
	RewardID       *uuid.UUID      `json:"reward_id"`
	UserID         string          `json:"user_id" binding:"required"`
	Symbol         string          `json:"symbol" binding:"required"`
	DeltaQuantity  decimal.Decimal `json:"delta_quantity" binding:"required"`
	Reason         string          `json:"reason" binding:"required"`
	AdjustedAt     *time.Time      `json:"adjusted_at"`
}

// CorporateActionRequest is the payload for POST /corporate-actions (split/merger/delisting).
type CorporateActionRequest struct {
	IdempotencyKey   string              `json:"idempotency_key"`
	ActionType       CorporateActionType `json:"action_type" binding:"required"`
	SourceSymbol     string              `json:"source_symbol" binding:"required"`
	TargetSymbol     string              `json:"target_symbol"`
	RatioNumerator   decimal.Decimal     `json:"ratio_numerator"`
	RatioDenominator decimal.Decimal     `json:"ratio_denominator"`
	EffectiveAt      *time.Time          `json:"effective_at"`
	Notes            string              `json:"notes"`
}

// FeeBreakdown captures internal company-paid brokerage, taxes, and regulatory charges.
type FeeBreakdown struct {
	BrokerageINR        decimal.Decimal `json:"brokerage_inr"`
	STTINR              decimal.Decimal `json:"stt_inr"`
	GSTINR              decimal.Decimal `json:"gst_inr"`
	StampDutyINR        decimal.Decimal `json:"stamp_duty_inr"`
	ExchangeFeeINR      decimal.Decimal `json:"exchange_fee_inr"`
	SEBIFeeINR          decimal.Decimal `json:"sebi_fee_inr"`
	TotalFeesINR        decimal.Decimal `json:"total_fees_inr"`
	TotalCashOutflowINR decimal.Decimal `json:"total_cash_outflow_inr"`
}

// RewardEvent represents a stored stock reward/adjustment event.
type RewardEvent struct {
	ID             uuid.UUID       `json:"reward_id"`
	IdempotencyKey string          `json:"idempotency_key"`
	UserID         string          `json:"user_id"`
	Symbol         string          `json:"symbol"`
	EventType      RewardEventType `json:"event_type"`
	ParentRewardID *uuid.UUID      `json:"parent_reward_id,omitempty"`
	Quantity       decimal.Decimal `json:"quantity"`
	UnitPriceINR   decimal.Decimal `json:"unit_price_inr"`
	GrossValueINR  decimal.Decimal `json:"gross_value_inr"`
	Reason         string          `json:"reason"`
	RewardedAt     time.Time       `json:"rewarded_at"`
	RewardDate     string          `json:"reward_date"`
	CreatedAt      time.Time       `json:"created_at"`
}

// RewardResponse is returned by POST /reward (fees are intentionally omitted from user-facing output).
type RewardResponse struct {
	RewardID     uuid.UUID       `json:"reward_id"`
	UserID       string          `json:"user_id"`
	Symbol       string          `json:"symbol"`
	EventType    RewardEventType `json:"event_type"`
	Quantity     decimal.Decimal `json:"quantity"`
	UnitPriceINR decimal.Decimal `json:"unit_price_inr"`
	ValueINR     decimal.Decimal `json:"value_inr"`
	Reason       string          `json:"reason"`
	RewardedAt   time.Time       `json:"rewarded_at"`
	Idempotent   bool            `json:"idempotent_replay"`
}

// TodayStockReward represents an individual stock reward granted today.
type TodayStockReward struct {
	RewardID        uuid.UUID       `json:"reward_id"`
	Symbol          string          `json:"symbol"`
	CompanyName     string          `json:"company_name"`
	EventType       RewardEventType `json:"event_type"`
	Quantity        decimal.Decimal `json:"quantity"`
	RewardPriceINR  decimal.Decimal `json:"reward_price_inr"`
	CurrentPriceINR decimal.Decimal `json:"current_price_inr"`
	CurrentValueINR decimal.Decimal `json:"current_value_inr"`
	IsPriceStale    bool            `json:"is_price_stale"`
	Reason          string          `json:"reason"`
	RewardedAt      time.Time       `json:"rewarded_at"`
}

// TodayStocksResponse is returned by GET /today-stocks/:userId.
type TodayStocksResponse struct {
	UserID       string             `json:"user_id"`
	Date         string             `json:"date"`
	Timezone     string             `json:"timezone"`
	Rewards      []TodayStockReward `json:"rewards"`
	TotalRewards int                `json:"total_rewards"`
}

// DailyHistoricalValue represents INR valuation of stock rewards on a given past date.
type DailyHistoricalValue struct {
	Date                   string          `json:"date"`
	DailyRewardsINR        decimal.Decimal `json:"daily_rewards_inr"`
	CumulativePortfolioINR decimal.Decimal `json:"cumulative_portfolio_inr"`
	RewardCount            int             `json:"reward_count"`
	HasStalePrice          bool            `json:"has_stale_price"`
}

// HistoricalINRResponse is returned by GET /historical-inr/:userId.
type HistoricalINRResponse struct {
	UserID             string                 `json:"user_id"`
	Timezone           string                 `json:"timezone"`
	UpToDate           string                 `json:"up_to_date"`
	TotalHistoricalINR decimal.Decimal        `json:"total_historical_inr"`
	Days               []DailyHistoricalValue `json:"days"`
}

// SymbolQuantitySummary aggregates rewarded shares per symbol for today.
type SymbolQuantitySummary struct {
	Symbol      string          `json:"symbol"`
	CompanyName string          `json:"company_name"`
	TotalShares decimal.Decimal `json:"total_shares"`
}

// StatsResponse is returned by GET /stats/:userId.
type StatsResponse struct {
	UserID                   string                  `json:"user_id"`
	Date                     string                  `json:"date"`
	Timezone                 string                  `json:"timezone"`
	TodaySharesBySymbol      []SymbolQuantitySummary `json:"today_shares_by_symbol"`
	CurrentPortfolioValueINR decimal.Decimal         `json:"current_portfolio_value_inr"`
	HasStalePrices           bool                    `json:"has_stale_prices"`
	LastPriceUpdatedAt       *time.Time              `json:"last_price_updated_at,omitempty"`
}

// PortfolioHolding represents a user's holding in one stock with live valuation.
type PortfolioHolding struct {
	Symbol          string          `json:"symbol"`
	CompanyName     string          `json:"company_name"`
	Status          StockStatus     `json:"status"`
	Quantity        decimal.Decimal `json:"quantity"`
	CurrentPriceINR decimal.Decimal `json:"current_price_inr"`
	CurrentValueINR decimal.Decimal `json:"current_value_inr"`
	LastPriceAt     *time.Time      `json:"last_price_at,omitempty"`
	IsPriceStale    bool            `json:"is_price_stale"`
}

// PortfolioResponse is returned by GET /portfolio/:userId.
type PortfolioResponse struct {
	UserID         string             `json:"user_id"`
	TotalValueINR  decimal.Decimal    `json:"total_value_inr"`
	HasStalePrices bool               `json:"has_stale_prices"`
	Holdings       []PortfolioHolding `json:"holdings"`
}

// CorporateActionResponse is returned by POST /corporate-actions.
type CorporateActionResponse struct {
	ActionID         uuid.UUID           `json:"action_id"`
	ActionType       CorporateActionType `json:"action_type"`
	SourceSymbol     string              `json:"source_symbol"`
	TargetSymbol     string              `json:"target_symbol,omitempty"`
	RatioNumerator   decimal.Decimal     `json:"ratio_numerator"`
	RatioDenominator decimal.Decimal     `json:"ratio_denominator"`
	AffectedUsers    int                 `json:"affected_users"`
	EffectiveAt      time.Time           `json:"effective_at"`
}

// LedgerBalanceCheck reports internal double-entry ledger balance verification.
type LedgerBalanceCheck struct {
	BalancedINR   bool            `json:"balanced_inr"`
	INRDiff       decimal.Decimal `json:"inr_diff"`
	BalancedStock bool            `json:"balanced_stock"`
	TotalCashOut  decimal.Decimal `json:"total_cash_outflow_inr"`
	TotalFeesINR  decimal.Decimal `json:"total_fees_inr"`
}
