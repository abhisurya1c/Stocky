package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/abhisurya1c/Stocky/internal/config"
	"github.com/abhisurya1c/Stocky/internal/handler"
	"github.com/abhisurya1c/Stocky/internal/repository"
	"github.com/abhisurya1c/Stocky/internal/service"
	"github.com/gin-gonic/gin"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/sirupsen/logrus"
)

func main() {
	logger := logrus.New()
	logger.SetFormatter(&logrus.JSONFormatter{
		TimestampFormat: time.RFC3339,
	})

	cfg, err := config.Load()
	if err != nil {
		logger.WithError(err).Fatal("failed to load configuration")
	}

	if lvl, err := logrus.ParseLevel(cfg.LogLevel); err == nil {
		logger.SetLevel(lvl)
	}
	if cfg.AppEnv == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	db, err := sql.Open("pgx", cfg.DSN())
	if err != nil {
		logger.WithError(err).Fatal("failed to open PostgreSQL connection")
	}
	defer db.Close()

	db.SetMaxOpenConns(cfg.DBMaxOpenConns)
	db.SetMaxIdleConns(cfg.DBMaxIdleConns)
	db.SetConnMaxLifetime(30 * time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		logger.WithError(err).Fatal("failed to ping PostgreSQL database")
	}
	logger.WithField("db_name", cfg.DBName).Info("connected to PostgreSQL")

	if err := runMigrations(ctx, db, "migrations", logger); err != nil {
		logger.WithError(err).Fatal("failed to execute migrations")
	}

	repo := repository.NewPostgresRepository(db)
	priceProvider := service.NewMockNSEPriceProvider(cfg.SimulatePriceAPIDown)
	priceUpdater := service.NewPriceUpdater(
		repo,
		priceProvider,
		logger,
		cfg.Location,
		cfg.PriceUpdateInterval,
		cfg.PriceStaleThreshold,
		cfg.PriceAPITimeout,
		cfg.PriceAPIMaxRetries,
	)

	// Start hourly price updater in background.
	go priceUpdater.Start(ctx)

	rewardSvc := service.NewRewardService(repo, cfg.Fees, cfg.Location, logger)
	h := handler.NewHandler(rewardSvc, priceUpdater, repo, logger)
	router := handler.NewRouter(h, logger)

	srv := &http.Server{
		Addr:              ":" + cfg.AppPort,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		logger.WithField("port", cfg.AppPort).Info("starting Stocky HTTP server")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.WithError(err).Fatal("HTTP server failed")
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutting down Stocky server...")
	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.WithError(err).Error("graceful shutdown error")
	}
	logger.Info("Stocky server stopped cleanly")
}

func runMigrations(ctx context.Context, db *sql.DB, dir string, logger *logrus.Logger) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			logger.Warn("migrations directory not found; skipping auto-migration")
			return nil
		}
		return err
	}

	var files []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}
	sort.Strings(files)

	for _, file := range files {
		sqlBytes, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, string(sqlBytes)); err != nil {
			return err
		}
		logger.WithField("migration", file).Info("applied SQL migration")
	}
	return nil
}
