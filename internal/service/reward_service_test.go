package service

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/abhisurya1c/Stocky/internal/repository"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
)

type mockRepo struct {
	stocks       map[string]domain.Stock
	holdings     map[string]map[string]decimal.Decimal
	idempotency  map[string]struct {
		hash string
		resp domain.RewardResponse
	}
	rewards      map[uuid.UUID]domain.RewardEvent
	staleMarked  int64
	totalINRDiff decimal.Decimal
	totalFees    decimal.Decimal
	totalCashOut decimal.Decimal
}

func newMockRepo() *mockRepo {
	now := time.Now().UTC()
	return &mockRepo{
		stocks: map[string]domain.Stock{
			"RELIANCE": {
				Symbol:         "RELIANCE",
				CompanyName:    "Reliance Industries Limited",
				Exchange:       "NSE",
				Status:         domain.StockStatusActive,
				LatestPriceINR: decimal.RequireFromString("2950.5000"),
				LatestPriceAt:  &now,
			},
			"TCS": {
				Symbol:         "TCS",
				CompanyName:    "Tata Consultancy Services Limited",
				Exchange:       "NSE",
				Status:         domain.StockStatusActive,
				LatestPriceINR: decimal.RequireFromString("4120.7500"),
				LatestPriceAt:  &now,
			},
		},
		holdings: make(map[string]map[string]decimal.Decimal),
		idempotency: make(map[string]struct {
			hash string
			resp domain.RewardResponse
		}),
		rewards: make(map[uuid.UUID]domain.RewardEvent),
	}
}

func (m *mockRepo) Ping(context.Context) error { return nil }

func (m *mockRepo) RecordReward(_ context.Context, p repository.RecordRewardParams) (*domain.RewardResponse, error) {
	if existing, ok := m.idempotency[p.IdempotencyKey]; ok {
		if existing.hash != p.RequestHash {
			return nil, domain.ErrIdempotencyConflict
		}
		cp := existing.resp
		cp.Idempotent = true
		return &cp, nil
	}

	st, ok := m.stocks[p.Symbol]
	if !ok {
		return nil, domain.ErrNotFound
	}
	if st.Status != domain.StockStatusActive {
		return nil, domain.ErrStockInactive
	}
	if !st.LatestPriceINR.GreaterThan(decimal.Zero) {
		return nil, domain.ErrPriceUnavailable
	}

	gross, fees := p.ComputeFees(st.LatestPriceINR)
	// Verify double-entry INR ledger balance invariant
	if !gross.Add(fees.TotalFeesINR).Equal(fees.TotalCashOutflowINR) {
		m.totalINRDiff = gross.Add(fees.TotalFeesINR).Sub(fees.TotalCashOutflowINR)
	}
	m.totalFees = m.totalFees.Add(fees.TotalFeesINR)
	m.totalCashOut = m.totalCashOut.Add(fees.TotalCashOutflowINR)

	if m.holdings[p.UserID] == nil {
		m.holdings[p.UserID] = make(map[string]decimal.Decimal)
	}
	m.holdings[p.UserID][p.Symbol] = m.holdings[p.UserID][p.Symbol].Add(p.Quantity)

	id := uuid.New()
	m.rewards[id] = domain.RewardEvent{
		ID:            id,
		UserID:        p.UserID,
		Symbol:        p.Symbol,
		EventType:     domain.EventTypeReward,
		Quantity:      p.Quantity,
		UnitPriceINR:  st.LatestPriceINR,
		GrossValueINR: gross,
		Reason:        p.Reason,
		RewardedAt:    p.RewardedAt,
		RewardDate:    p.RewardDate,
	}

	resp := domain.RewardResponse{
		RewardID:     id,
		UserID:       p.UserID,
		Symbol:       p.Symbol,
		EventType:    domain.EventTypeReward,
		Quantity:     p.Quantity,
		UnitPriceINR: st.LatestPriceINR,
		ValueINR:     gross,
		Reason:       p.Reason,
		RewardedAt:   p.RewardedAt,
		Idempotent:   false,
	}
	m.idempotency[p.IdempotencyKey] = struct {
		hash string
		resp domain.RewardResponse
	}{hash: p.RequestHash, resp: resp}
	return &resp, nil
}

func (m *mockRepo) AdjustReward(_ context.Context, p repository.AdjustRewardParams) (*domain.RewardResponse, error) {
	if m.holdings[p.UserID] == nil {
		m.holdings[p.UserID] = make(map[string]decimal.Decimal)
	}
	cur := m.holdings[p.UserID][p.Symbol]
	next := cur.Add(p.DeltaQuantity)
	if next.IsNegative() {
		return nil, domain.ErrInsufficientHoldings
	}
	m.holdings[p.UserID][p.Symbol] = next

	st := m.stocks[p.Symbol]
	val := p.DeltaQuantity.Mul(st.LatestPriceINR).RoundBank(domain.INRScale)
	resp := domain.RewardResponse{
		RewardID:     uuid.New(),
		UserID:       p.UserID,
		Symbol:       p.Symbol,
		EventType:    domain.EventTypeAdjustment,
		Quantity:     p.DeltaQuantity,
		UnitPriceINR: st.LatestPriceINR,
		ValueINR:     val,
		Reason:       p.Reason,
		RewardedAt:   p.AdjustedAt,
	}
	return &resp, nil
}

func (m *mockRepo) ApplyCorporateAction(_ context.Context, p repository.CorporateActionParams) (*domain.CorporateActionResponse, error) {
	st, ok := m.stocks[p.SourceSymbol]
	if !ok {
		return nil, domain.ErrNotFound
	}
	affected := 0
	factor := p.RatioNumerator.Div(p.RatioDenominator)
	switch p.ActionType {
	case domain.CorporateActionDelisting:
		st.Status = domain.StockStatusDelisted
		m.stocks[p.SourceSymbol] = st
	case domain.CorporateActionSplit:
		st.LatestPriceINR = st.LatestPriceINR.Div(factor).RoundBank(domain.INRScale)
		m.stocks[p.SourceSymbol] = st
		for uid, hMap := range m.holdings {
			if q := hMap[p.SourceSymbol]; q.GreaterThan(decimal.Zero) {
				m.holdings[uid][p.SourceSymbol] = q.Mul(factor).Round(domain.StockScale)
				affected++
			}
		}
	}
	return &domain.CorporateActionResponse{
		ActionID:         uuid.New(),
		ActionType:       p.ActionType,
		SourceSymbol:     p.SourceSymbol,
		TargetSymbol:     p.TargetSymbol,
		RatioNumerator:   p.RatioNumerator,
		RatioDenominator: p.RatioDenominator,
		AffectedUsers:    affected,
		EffectiveAt:      p.EffectiveAt,
	}, nil
}

func (m *mockRepo) GetTodayStocks(_ context.Context, userID, todayDate, tzName string) (*domain.TodayStocksResponse, error) {
	var list []domain.TodayStockReward
	for _, ev := range m.rewards {
		if ev.UserID == userID && ev.RewardDate == todayDate {
			st := m.stocks[ev.Symbol]
			list = append(list, domain.TodayStockReward{
				RewardID:        ev.ID,
				Symbol:          ev.Symbol,
				CompanyName:     st.CompanyName,
				EventType:       ev.EventType,
				Quantity:        ev.Quantity,
				RewardPriceINR:  ev.UnitPriceINR,
				CurrentPriceINR: st.LatestPriceINR,
				CurrentValueINR: ev.Quantity.Mul(st.LatestPriceINR).RoundBank(domain.INRScale),
				Reason:          ev.Reason,
				RewardedAt:      ev.RewardedAt,
			})
		}
	}
	return &domain.TodayStocksResponse{
		UserID:       userID,
		Date:         todayDate,
		Timezone:     tzName,
		Rewards:      list,
		TotalRewards: len(list),
	}, nil
}

func (m *mockRepo) GetHistoricalINR(_ context.Context, userID, todayDate, tzName string) (*domain.HistoricalINRResponse, error) {
	return &domain.HistoricalINRResponse{
		UserID:             userID,
		Timezone:           tzName,
		TotalHistoricalINR: decimal.Zero.Round(domain.INRScale),
		Days:               []domain.DailyHistoricalValue{},
	}, nil
}

func (m *mockRepo) GetStats(_ context.Context, userID, todayDate, tzName string) (*domain.StatsResponse, error) {
	total := decimal.Zero
	for sym, qty := range m.holdings[userID] {
		total = total.Add(qty.Mul(m.stocks[sym].LatestPriceINR).RoundBank(domain.INRScale))
	}
	return &domain.StatsResponse{
		UserID:                   userID,
		Date:                     todayDate,
		Timezone:                 tzName,
		TodaySharesBySymbol:      []domain.SymbolQuantitySummary{},
		CurrentPortfolioValueINR: total.Round(domain.INRScale),
	}, nil
}

func (m *mockRepo) GetPortfolio(_ context.Context, userID string) (*domain.PortfolioResponse, error) {
	var holdings []domain.PortfolioHolding
	total := decimal.Zero
	for sym, qty := range m.holdings[userID] {
		st := m.stocks[sym]
		val := qty.Mul(st.LatestPriceINR).RoundBank(domain.INRScale)
		total = total.Add(val)
		holdings = append(holdings, domain.PortfolioHolding{
			Symbol:          sym,
			CompanyName:     st.CompanyName,
			Status:          st.Status,
			Quantity:        qty,
			CurrentPriceINR: st.LatestPriceINR,
			CurrentValueINR: val,
			IsPriceStale:    st.IsPriceStale,
		})
	}
	return &domain.PortfolioResponse{
		UserID:        userID,
		TotalValueINR: total.Round(domain.INRScale),
		Holdings:      holdings,
	}, nil
}

func (m *mockRepo) ListActiveStocks(context.Context) ([]domain.Stock, error) {
	var out []domain.Stock
	for _, s := range m.stocks {
		if s.Status == domain.StockStatusActive {
			out = append(out, s)
		}
	}
	return out, nil
}

func (m *mockRepo) RecordStockPrices(_ context.Context, prices map[string]decimal.Decimal, _ string, recordedAt time.Time, _ string) error {
	for sym, p := range prices {
		st := m.stocks[sym]
		st.LatestPriceINR = p
		st.LatestPriceAt = &recordedAt
		st.IsPriceStale = false
		m.stocks[sym] = st
	}
	return nil
}

func (m *mockRepo) MarkStalePrices(_ context.Context, _ time.Time) (int64, error) {
	var count int64
	for sym, st := range m.stocks {
		if st.Status == domain.StockStatusActive && !st.IsPriceStale {
			st.IsPriceStale = true
			m.stocks[sym] = st
			count++
		}
	}
	m.staleMarked += count
	return count, nil
}

func (m *mockRepo) CheckLedgerBalance(context.Context) (*domain.LedgerBalanceCheck, error) {
	return &domain.LedgerBalanceCheck{
		BalancedINR:   m.totalINRDiff.IsZero(),
		INRDiff:       m.totalINRDiff,
		BalancedStock: true,
		TotalCashOut:  m.totalCashOut,
		TotalFeesINR:  m.totalFees,
	}, nil
}

func testLogger() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

func TestRewardService_IdempotencyAndReplayProtection(t *testing.T) {
	repo := newMockRepo()
	loc, _ := time.LoadLocation("Asia/Kolkata")
	svc := NewRewardService(repo, defaultTestFeeSchedule(), loc, testLogger())

	req := domain.RewardRequest{
		IdempotencyKey: "ref-event-001",
		UserID:         "user_1",
		Symbol:         "reliance",
		Quantity:       decimal.RequireFromString("0.500000"),
		Reason:         "REFERRAL",
	}

	r1, err := svc.RecordReward(context.Background(), req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r1.Idempotent {
		t.Fatalf("first call should not be idempotent replay")
	}

	// Exact retry with same key -> returns original response with Idempotent=true
	r2, err := svc.RecordReward(context.Background(), req, "")
	if err != nil {
		t.Fatalf("unexpected retry error: %v", err)
	}
	if !r2.Idempotent || r2.RewardID != r1.RewardID {
		t.Fatalf("expected idempotent replay of %s, got %+v", r1.RewardID, r2)
	}

	// Replay attack: same key, altered quantity -> 409 conflict
	req.Quantity = decimal.RequireFromString("5.000000")
	_, err = svc.RecordReward(context.Background(), req, "")
	if !errors.Is(err, domain.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
}

func TestRewardService_CorporateActionsAndAdjustments(t *testing.T) {
	repo := newMockRepo()
	loc, _ := time.LoadLocation("Asia/Kolkata")
	svc := NewRewardService(repo, defaultTestFeeSchedule(), loc, testLogger())

	_, err := svc.RecordReward(context.Background(), domain.RewardRequest{
		IdempotencyKey: "k1",
		UserID:         "user_1",
		Symbol:         "RELIANCE",
		Quantity:       decimal.RequireFromString("2.500000"),
	}, "")
	if err != nil {
		t.Fatalf("record reward failed: %v", err)
	}

	// 1:2 stock split doubles shares (2.5 -> 5.0) and halves price (2950.5 -> 1475.25)
	splitResp, err := svc.ApplyCorporateAction(context.Background(), domain.CorporateActionRequest{
		IdempotencyKey:   "split-rel-2-1",
		ActionType:       domain.CorporateActionSplit,
		SourceSymbol:     "RELIANCE",
		RatioNumerator:   decimal.NewFromInt(2),
		RatioDenominator: decimal.NewFromInt(1),
	}, "")
	if err != nil {
		t.Fatalf("split failed: %v", err)
	}
	if splitResp.AffectedUsers != 1 {
		t.Fatalf("expected 1 affected user, got %d", splitResp.AffectedUsers)
	}

	port, _ := svc.GetPortfolio(context.Background(), "user_1")
	if !port.Holdings[0].Quantity.Equal(decimal.RequireFromString("5.000000")) {
		t.Fatalf("expected 5.000000 shares after 2:1 split, got %s", port.Holdings[0].Quantity)
	}

	// Over-adjustment below 0 should fail
	_, err = svc.AdjustReward(context.Background(), domain.AdjustmentRequest{
		IdempotencyKey: "adj-fail",
		UserID:         "user_1",
		Symbol:         "RELIANCE",
		DeltaQuantity:  decimal.RequireFromString("-6.000000"),
		Reason:         "CLAWBACK",
	}, "")
	if !errors.Is(err, domain.ErrInsufficientHoldings) {
		t.Fatalf("expected ErrInsufficientHoldings, got %v", err)
	}

	// Delisting blocks new rewards
	_, err = svc.ApplyCorporateAction(context.Background(), domain.CorporateActionRequest{
		IdempotencyKey: "delist-rel",
		ActionType:     domain.CorporateActionDelisting,
		SourceSymbol:   "RELIANCE",
	}, "")
	if err != nil {
		t.Fatalf("delist failed: %v", err)
	}

	_, err = svc.RecordReward(context.Background(), domain.RewardRequest{
		IdempotencyKey: "k2",
		UserID:         "user_1",
		Symbol:         "RELIANCE",
		Quantity:       decimal.NewFromInt(1),
	}, "")
	if !errors.Is(err, domain.ErrStockInactive) {
		t.Fatalf("expected ErrStockInactive after delisting, got %v", err)
	}
}

func TestPriceUpdater_DowntimeFallbackMarksStale(t *testing.T) {
	repo := newMockRepo()
	loc, _ := time.LoadLocation("Asia/Kolkata")
	provider := NewMockNSEPriceProvider(true) // simulate API down
	updater := NewPriceUpdater(repo, provider, testLogger(), loc, time.Hour, 2*time.Hour, time.Second, 2)

	_, err := updater.RefreshOnce(context.Background())
	if !errors.Is(err, ErrPriceProviderDown) {
		t.Fatalf("expected ErrPriceProviderDown, got %v", err)
	}
	if repo.staleMarked == 0 {
		t.Fatalf("expected stocks to be marked stale on provider downtime")
	}

	// Recovery clears stale flags and updates prices
	provider.SetSimulateDown(false)
	prices, err := updater.RefreshOnce(context.Background())
	if err != nil {
		t.Fatalf("unexpected recovery error: %v", err)
	}
	if len(prices) != 2 {
		t.Fatalf("expected 2 updated prices, got %d", len(prices))
	}
	for _, st := range repo.stocks {
		if st.IsPriceStale {
			t.Fatalf("expected %s stale flag cleared after recovery", st.Symbol)
		}
	}
}
