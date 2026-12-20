package handler

import (
	"errors"
	"net/http"

	"github.com/abhisurya1c/Stocky/internal/domain"
	"github.com/abhisurya1c/Stocky/internal/repository"
	"github.com/abhisurya1c/Stocky/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
)

// Handler holds HTTP handlers for Stocky REST APIs.
type Handler struct {
	rewardSvc    *service.RewardService
	priceUpdater *service.PriceUpdater
	repo         repository.Repository
	logger       *logrus.Logger
}

func NewHandler(rewardSvc *service.RewardService, priceUpdater *service.PriceUpdater, repo repository.Repository, logger *logrus.Logger) *Handler {
	return &Handler{
		rewardSvc:    rewardSvc,
		priceUpdater: priceUpdater,
		repo:         repo,
		logger:       logger,
	}
}

func (h *Handler) Health(c *gin.Context) {
	if err := h.repo.Ping(c.Request.Context()); err != nil {
		h.logger.WithError(err).Error("database healthcheck failed")
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"status": "unhealthy",
			"error":  "database unreachable",
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// RecordReward handles POST /reward
func (h *Handler) RecordReward(c *gin.Context) {
	var req domain.RewardRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload", "details": err.Error()})
		return
	}

	idempHeader := c.GetHeader("Idempotency-Key")
	resp, err := h.rewardSvc.RecordReward(c.Request.Context(), req, idempHeader)
	if err != nil {
		h.writeError(c, err)
		return
	}

	status := http.StatusCreated
	if resp.Idempotent {
		status = http.StatusOK
	}
	c.JSON(status, resp)
}

// AdjustReward handles POST /reward/adjust
func (h *Handler) AdjustReward(c *gin.Context) {
	var req domain.AdjustmentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload", "details": err.Error()})
		return
	}

	idempHeader := c.GetHeader("Idempotency-Key")
	resp, err := h.rewardSvc.AdjustReward(c.Request.Context(), req, idempHeader)
	if err != nil {
		h.writeError(c, err)
		return
	}

	status := http.StatusCreated
	if resp.Idempotent {
		status = http.StatusOK
	}
	c.JSON(status, resp)
}

// ApplyCorporateAction handles POST /corporate-actions
func (h *Handler) ApplyCorporateAction(c *gin.Context) {
	var req domain.CorporateActionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload", "details": err.Error()})
		return
	}

	idempHeader := c.GetHeader("Idempotency-Key")
	resp, err := h.rewardSvc.ApplyCorporateAction(c.Request.Context(), req, idempHeader)
	if err != nil {
		h.writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// GetTodayStocks handles GET /today-stocks/:userId
func (h *Handler) GetTodayStocks(c *gin.Context) {
	userID := c.Param("userId")
	resp, err := h.rewardSvc.GetTodayStocks(c.Request.Context(), userID)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// GetHistoricalINR handles GET /historical-inr/:userId
func (h *Handler) GetHistoricalINR(c *gin.Context) {
	userID := c.Param("userId")
	resp, err := h.rewardSvc.GetHistoricalINR(c.Request.Context(), userID)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// GetStats handles GET /stats/:userId
func (h *Handler) GetStats(c *gin.Context) {
	userID := c.Param("userId")
	resp, err := h.rewardSvc.GetStats(c.Request.Context(), userID)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// GetPortfolio handles GET /portfolio/:userId
func (h *Handler) GetPortfolio(c *gin.Context) {
	userID := c.Param("userId")
	resp, err := h.rewardSvc.GetPortfolio(c.Request.Context(), userID)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

// RefreshPrices handles POST /prices/refresh
func (h *Handler) RefreshPrices(c *gin.Context) {
	if h.priceUpdater == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "price updater not configured"})
		return
	}
	prices, err := h.priceUpdater.RefreshOnce(c.Request.Context())
	if err != nil {
		h.logger.WithError(err).Warn("manual price refresh failed")
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"updated_count": len(prices),
		"prices":        prices,
	})
}

// CheckLedgerBalance handles GET /internal/ledger/balance
func (h *Handler) CheckLedgerBalance(c *gin.Context) {
	resp, err := h.rewardSvc.CheckLedgerBalance(c.Request.Context())
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (h *Handler) writeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidInput):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, domain.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, domain.ErrIdempotencyConflict):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, domain.ErrStockInactive):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	case errors.Is(err, domain.ErrInsufficientHoldings), errors.Is(err, domain.ErrAlreadyReversed):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	case errors.Is(err, domain.ErrPriceUnavailable):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		h.logger.WithError(err).Error("internal server error")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
	}
}
