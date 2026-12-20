package handler

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
)

// NewRouter creates a Gin router with logrus request logging and registers all Stocky routes.
func NewRouter(h *Handler, logger *logrus.Logger) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(logrusMiddleware(logger))

	r.GET("/health", h.Health)

	// Required assignment endpoints
	r.POST("/reward", h.RecordReward)
	r.GET("/today-stocks/:userId", h.GetTodayStocks)
	r.GET("/historical-inr/:userId", h.GetHistoricalINR)
	r.GET("/stats/:userId", h.GetStats)
	r.GET("/portfolio/:userId", h.GetPortfolio)

	// Edge-case & operational endpoints
	r.POST("/reward/adjust", h.AdjustReward)
	r.POST("/corporate-actions", h.ApplyCorporateAction)
	r.POST("/prices/refresh", h.RefreshPrices)
	r.GET("/internal/ledger/balance", h.CheckLedgerBalance)

	return r
}

func logrusMiddleware(logger *logrus.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		path := c.Request.URL.Path
		raw := c.Request.URL.RawQuery

		c.Next()

		latency := time.Since(start)
		statusCode := c.Writer.Status()
		if raw != "" {
			path = path + "?" + raw
		}

		entry := logger.WithFields(logrus.Fields{
			"status":     statusCode,
			"method":     c.Request.Method,
			"path":       path,
			"ip":         c.ClientIP(),
			"latency_ms": latency.Milliseconds(),
		})

		if len(c.Errors) > 0 {
			entry.WithField("errors", c.Errors.String()).Error("http request completed with errors")
		} else if statusCode >= 500 {
			entry.Error("http request failed")
		} else if statusCode >= 400 {
			entry.Warn("http client error")
		} else {
			entry.Info("http request")
		}
	}
}
