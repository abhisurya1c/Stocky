package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/abhisurya1c/Stocky/internal/config"
	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/abhisurya1c/Stocky/internal/repository"
	"github.com/abhisurya1c/Stocky/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/sirupsen/logrus"
)

type stubRepo struct{}

func (s *stubRepo) Ping(context.Context) error { return nil }
func (s *stubRepo) RecordReward(_ context.Context, p repository.RecordRewardParams) (*domain.RewardResponse, error) {
	price := decimal.RequireFromString("2950.5000")
	gross, _ := p.ComputeFees(price)
	return &domain.RewardResponse{
		RewardID:     uuid.New(),
		UserID:       p.UserID,
		Symbol:       p.Symbol,
		EventType:    domain.EventTypeReward,
		Quantity:     p.Quantity,
		UnitPriceINR: price,
		ValueINR:     gross,
		Reason:       p.Reason,
		RewardedAt:   p.RewardedAt,
	}, nil
}
func (s *stubRepo) AdjustReward(context.Context, repository.AdjustRewardParams) (*domain.RewardResponse, error) {
	return &domain.RewardResponse{}, nil
}
func (s *stubRepo) ApplyCorporateAction(context.Context, repository.CorporateActionParams) (*domain.CorporateActionResponse, error) {
	return &domain.CorporateActionResponse{}, nil
}
func (s *stubRepo) GetTodayStocks(_ context.Context, userID, todayDate, tzName string) (*domain.TodayStocksResponse, error) {
	return &domain.TodayStocksResponse{UserID: userID, Date: todayDate, Timezone: tzName, Rewards: []domain.TodayStockReward{}}, nil
}
func (s *stubRepo) GetHistoricalINR(_ context.Context, userID, _, tzName string) (*domain.HistoricalINRResponse, error) {
	return &domain.HistoricalINRResponse{UserID: userID, Timezone: tzName, Days: []domain.DailyHistoricalValue{}}, nil
}
func (s *stubRepo) GetStats(_ context.Context, userID, todayDate, tzName string) (*domain.StatsResponse, error) {
	return &domain.StatsResponse{UserID: userID, Date: todayDate, Timezone: tzName, TodaySharesBySymbol: []domain.SymbolQuantitySummary{}, CurrentPortfolioValueINR: decimal.Zero}, nil
}
func (s *stubRepo) GetPortfolio(_ context.Context, userID string) (*domain.PortfolioResponse, error) {
	return &domain.PortfolioResponse{UserID: userID, TotalValueINR: decimal.Zero, Holdings: []domain.PortfolioHolding{}}, nil
}
func (s *stubRepo) ListActiveStocks(context.Context) ([]domain.Stock, error) { return nil, nil }
func (s *stubRepo) RecordStockPrices(context.Context, map[string]decimal.Decimal, string, time.Time, string) error {
	return nil
}
func (s *stubRepo) MarkStalePrices(context.Context, time.Time) (int64, error) { return 0, nil }
func (s *stubRepo) CheckLedgerBalance(context.Context) (*domain.LedgerBalanceCheck, error) {
	return &domain.LedgerBalanceCheck{BalancedINR: true, BalancedStock: true}, nil
}

func TestEndpointsSmoke(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	loc, _ := time.LoadLocation("Asia/Kolkata")
	repo := &stubRepo{}
	svc := service.NewRewardService(repo, config.FeeSchedule{}, loc, logger)
	h := NewHandler(svc, nil, repo, logger)
	router := NewRouter(h, logger)

	body := []byte(`{"idempotency_key":"k-1","user_id":"u1","symbol":"RELIANCE","quantity":"1.250000"}`)
	req := httptest.NewRequest(http.MethodPost, "/reward", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d (%s)", w.Code, w.Body.String())
	}

	var resp domain.RewardResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if resp.Symbol != "RELIANCE" || !resp.Quantity.Equal(decimal.RequireFromString("1.25")) {
		t.Fatalf("unexpected reward response: %+v", resp)
	}

	for _, path := range []string{"/health", "/today-stocks/u1", "/historical-inr/u1", "/stats/u1", "/portfolio/u1", "/internal/ledger/balance"} {
		getReq := httptest.NewRequest(http.MethodGet, path, nil)
		getW := httptest.NewRecorder()
		router.ServeHTTP(getW, getReq)
		if getW.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d (%s)", path, getW.Code, getW.Body.String())
		}
	}
}
