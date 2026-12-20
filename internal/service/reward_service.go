package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/abhisurya1c/Stocky/internal/config"
	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/abhisurya1c/Stocky/internal/repository"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
)

// RewardService encapsulates Stocky business rules, validation, idempotency hashing,
// fee calculations, and query orchestration.
type RewardService struct {
	repo     repository.Repository
	fees     config.FeeSchedule
	location *time.Location
	logger   *logrus.Logger
}

func NewRewardService(repo repository.Repository, fees config.FeeSchedule, location *time.Location, logger *logrus.Logger) *RewardService {
	return &RewardService{
		repo:     repo,
		fees:     fees,
		location: location,
		logger:   logger,
	}
}

func (s *RewardService) RecordReward(ctx context.Context, req domain.RewardRequest, headerIdempotencyKey string) (*domain.RewardResponse, error) {
	userID := strings.TrimSpace(req.UserID)
	symbol := strings.ToUpper(strings.TrimSpace(req.Symbol))
	if userID == "" || symbol == "" {
		return nil, fmt.Errorf("%w: user_id and symbol are required", domain.ErrInvalidInput)
	}
	if !req.Quantity.GreaterThan(decimal.Zero) {
		return nil, fmt.Errorf("%w: quantity must be positive", domain.ErrInvalidInput)
	}
	qty := req.Quantity.Round(domain.StockScale)
	if !qty.GreaterThan(decimal.Zero) {
		return nil, fmt.Errorf("%w: quantity rounds to zero at 6 decimal places", domain.ErrInvalidInput)
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "MILESTONE"
	}

	rewardedAtStr := "AUTO"
	rewardedAt := time.Now().UTC()
	if req.RewardedAt != nil {
		rewardedAt = req.RewardedAt.UTC()
		rewardedAtStr = rewardedAt.Format(time.RFC3339Nano)
	}
	rewardDate := rewardedAt.In(s.location).Format("2006-01-02")

	idempKey := strings.TrimSpace(req.IdempotencyKey)
	if idempKey == "" {
		idempKey = strings.TrimSpace(headerIdempotencyKey)
	}
	if idempKey == "" {
		idempKey = uuid.NewString()
	}

	reqHash := hashCanonical(fmt.Sprintf("REWARD|%s|%s|%s|%s|%s",
		userID, symbol, qty.StringFixed(domain.StockScale), reason, rewardedAtStr))

	resp, err := s.repo.RecordReward(ctx, repository.RecordRewardParams{
		IdempotencyKey: idempKey,
		RequestHash:    reqHash,
		UserID:         userID,
		Symbol:         symbol,
		Quantity:       qty,
		Reason:         reason,
		RewardedAt:     rewardedAt,
		RewardDate:     rewardDate,
		ComputeFees: func(unitPriceINR decimal.Decimal) (decimal.Decimal, domain.FeeBreakdown) {
			gross := CalculateStockValue(qty, unitPriceINR)
			return gross, CalculateFees(gross, s.fees)
		},
	})
	if err != nil {
		return nil, err
	}

	s.logger.WithFields(logrus.Fields{
		"reward_id":  resp.RewardID,
		"user_id":    resp.UserID,
		"symbol":     resp.Symbol,
		"quantity":   resp.Quantity.StringFixed(domain.StockScale),
		"idempotent": resp.Idempotent,
	}).Info("processed stock reward")

	return resp, nil
}

func (s *RewardService) AdjustReward(ctx context.Context, req domain.AdjustmentRequest, headerIdempotencyKey string) (*domain.RewardResponse, error) {
	userID := strings.TrimSpace(req.UserID)
	symbol := strings.ToUpper(strings.TrimSpace(req.Symbol))
	reason := strings.TrimSpace(req.Reason)
	if userID == "" || symbol == "" || reason == "" {
		return nil, fmt.Errorf("%w: user_id, symbol, and reason are required", domain.ErrInvalidInput)
	}
	if req.DeltaQuantity.IsZero() {
		return nil, fmt.Errorf("%w: delta_quantity must be non-zero", domain.ErrInvalidInput)
	}
	delta := req.DeltaQuantity.Round(domain.StockScale)
	if delta.IsZero() {
		return nil, fmt.Errorf("%w: delta_quantity rounds to zero", domain.ErrInvalidInput)
	}

	adjustedAt := time.Now().UTC()
	if req.AdjustedAt != nil {
		adjustedAt = req.AdjustedAt.UTC()
	}
	adjustedDate := adjustedAt.In(s.location).Format("2006-01-02")

	idempKey := strings.TrimSpace(req.IdempotencyKey)
	if idempKey == "" {
		idempKey = strings.TrimSpace(headerIdempotencyKey)
	}
	if idempKey == "" {
		idempKey = uuid.NewString()
	}

	parentStr := ""
	if req.RewardID != nil {
		parentStr = req.RewardID.String()
	}
	reqHash := hashCanonical(fmt.Sprintf("ADJUST|%s|%s|%s|%s|%s",
		parentStr, userID, symbol, delta.StringFixed(domain.StockScale), reason))

	return s.repo.AdjustReward(ctx, repository.AdjustRewardParams{
		IdempotencyKey: idempKey,
		RequestHash:    reqHash,
		ParentRewardID: req.RewardID,
		UserID:         userID,
		Symbol:         symbol,
		DeltaQuantity:  delta,
		Reason:         reason,
		AdjustedAt:     adjustedAt,
		AdjustedDate:   adjustedDate,
	})
}

func (s *RewardService) ApplyCorporateAction(ctx context.Context, req domain.CorporateActionRequest, headerIdempotencyKey string) (*domain.CorporateActionResponse, error) {
	sourceSym := strings.ToUpper(strings.TrimSpace(req.SourceSymbol))
	targetSym := strings.ToUpper(strings.TrimSpace(req.TargetSymbol))
	if sourceSym == "" {
		return nil, fmt.Errorf("%w: source_symbol is required", domain.ErrInvalidInput)
	}

	switch req.ActionType {
	case domain.CorporateActionSplit, domain.CorporateActionMerger, domain.CorporateActionDelisting:
	default:
		return nil, fmt.Errorf("%w: invalid action_type %q", domain.ErrInvalidInput, req.ActionType)
	}

	num := req.RatioNumerator
	den := req.RatioDenominator
	if req.ActionType == domain.CorporateActionDelisting {
		num = decimal.NewFromInt(1)
		den = decimal.NewFromInt(1)
	} else if !num.GreaterThan(decimal.Zero) || !den.GreaterThan(decimal.Zero) {
		return nil, fmt.Errorf("%w: ratio_numerator and ratio_denominator must be positive", domain.ErrInvalidInput)
	}

	effectiveAt := time.Now().UTC()
	if req.EffectiveAt != nil {
		effectiveAt = req.EffectiveAt.UTC()
	}
	effectiveDate := effectiveAt.In(s.location).Format("2006-01-02")

	idempKey := strings.TrimSpace(req.IdempotencyKey)
	if idempKey == "" {
		idempKey = strings.TrimSpace(headerIdempotencyKey)
	}
	if idempKey == "" {
		idempKey = uuid.NewString()
	}

	return s.repo.ApplyCorporateAction(ctx, repository.CorporateActionParams{
		IdempotencyKey:   idempKey,
		ActionType:       req.ActionType,
		SourceSymbol:     sourceSym,
		TargetSymbol:     targetSym,
		RatioNumerator:   num,
		RatioDenominator: den,
		EffectiveAt:      effectiveAt,
		EffectiveDate:    effectiveDate,
		Notes:            strings.TrimSpace(req.Notes),
	})
}

func (s *RewardService) GetTodayStocks(ctx context.Context, userID string) (*domain.TodayStocksResponse, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: userId is required", domain.ErrInvalidInput)
	}
	todayDate := time.Now().In(s.location).Format("2006-01-02")
	return s.repo.GetTodayStocks(ctx, userID, todayDate, s.location.String())
}

func (s *RewardService) GetHistoricalINR(ctx context.Context, userID string) (*domain.HistoricalINRResponse, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: userId is required", domain.ErrInvalidInput)
	}
	todayDate := time.Now().In(s.location).Format("2006-01-02")
	return s.repo.GetHistoricalINR(ctx, userID, todayDate, s.location.String())
}

func (s *RewardService) GetStats(ctx context.Context, userID string) (*domain.StatsResponse, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: userId is required", domain.ErrInvalidInput)
	}
	todayDate := time.Now().In(s.location).Format("2006-01-02")
	return s.repo.GetStats(ctx, userID, todayDate, s.location.String())
}

func (s *RewardService) GetPortfolio(ctx context.Context, userID string) (*domain.PortfolioResponse, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: userId is required", domain.ErrInvalidInput)
	}
	return s.repo.GetPortfolio(ctx, userID)
}

func (s *RewardService) CheckLedgerBalance(ctx context.Context) (*domain.LedgerBalanceCheck, error) {
	return s.repo.CheckLedgerBalance(ctx)
}

func hashCanonical(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
