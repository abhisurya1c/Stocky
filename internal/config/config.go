package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
	"github.com/shopspring/decimal"
)

// Config holds all application, database, fee schedule, and price updater settings.
type Config struct {
	AppEnv   string
	AppPort  string
	LogLevel string
	Location *time.Location

	DBHost         string
	DBPort         string
	DBUser         string
	DBPassword     string
	DBName         string
	DBSSLMode      string
	DBMaxOpenConns int
	DBMaxIdleConns int

	PriceUpdateInterval  time.Duration
	PriceStaleThreshold  time.Duration
	PriceAPITimeout      time.Duration
	PriceAPIMaxRetries   int
	SimulatePriceAPIDown bool

	Fees FeeSchedule
}

// FeeSchedule defines NSE/BSE brokerage, taxes, and regulatory rates paid internally by Stocky.
type FeeSchedule struct {
	BrokerageRate   decimal.Decimal
	BrokerageMaxINR decimal.Decimal
	STTRate         decimal.Decimal
	ExchangeTxnRate decimal.Decimal
	SEBIFeeRate     decimal.Decimal
	StampDutyRate   decimal.Decimal
	GSTRate         decimal.Decimal
}

// Load reads environment variables (loading .env if present) and constructs a validated Config.
func Load() (*Config, error) {
	_ = godotenv.Load()

	tzName := getEnv("TIMEZONE", "Asia/Kolkata")
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return nil, fmt.Errorf("invalid TIMEZONE %q: %w", tzName, err)
	}

	cfg := &Config{
		AppEnv:               getEnv("APP_ENV", "development"),
		AppPort:              getEnv("APP_PORT", "8080"),
		LogLevel:             getEnv("LOG_LEVEL", "info"),
		Location:             loc,
		DBHost:               getEnv("DB_HOST", "localhost"),
		DBPort:               getEnv("DB_PORT", "5432"),
		DBUser:               getEnv("DB_USER", "postgres"),
		DBPassword:           getEnv("DB_PASSWORD", "postgres"),
		DBName:               getEnv("DB_NAME", "assignment"),
		DBSSLMode:            getEnv("DB_SSLMODE", "disable"),
		DBMaxOpenConns:       getEnvInt("DB_MAX_OPEN_CONNS", 25),
		DBMaxIdleConns:       getEnvInt("DB_MAX_IDLE_CONNS", 10),
		PriceUpdateInterval:  getEnvDuration("PRICE_UPDATE_INTERVAL", time.Hour),
		PriceStaleThreshold:  getEnvDuration("PRICE_STALE_THRESHOLD", 2*time.Hour),
		PriceAPITimeout:      getEnvDuration("PRICE_API_TIMEOUT", 5*time.Second),
		PriceAPIMaxRetries:   getEnvInt("PRICE_API_MAX_RETRIES", 3),
		SimulatePriceAPIDown: getEnvBool("SIMULATE_PRICE_API_DOWN", false),
		Fees: FeeSchedule{
			BrokerageRate:   getEnvDecimal("BROKERAGE_RATE", "0.0003"),
			BrokerageMaxINR: getEnvDecimal("BROKERAGE_MAX_INR", "20.0000"),
			STTRate:         getEnvDecimal("STT_RATE", "0.0010"),
			ExchangeTxnRate: getEnvDecimal("EXCHANGE_TXN_RATE", "0.0000325"),
			SEBIFeeRate:     getEnvDecimal("SEBI_FEE_RATE", "0.000001"),
			StampDutyRate:   getEnvDecimal("STAMP_DUTY_RATE", "0.00015"),
			GSTRate:         getEnvDecimal("GST_RATE", "0.1800"),
		},
	}

	return cfg, nil
}

// DSN builds a PostgreSQL connection string for pgx.
func (c *Config) DSN() string {
	return fmt.Sprintf(
		"postgres://%s:%s@%s:%s/%s?sslmode=%s",
		c.DBUser, c.DBPassword, c.DBHost, c.DBPort, c.DBName, c.DBSSLMode,
	)
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			return parsed
		}
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		if parsed, err := strconv.ParseBool(v); err == nil {
			return parsed
		}
	}
	return fallback
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if parsed, err := time.ParseDuration(v); err == nil {
			return parsed
		}
	}
	return fallback
}

func getEnvDecimal(key, fallback string) decimal.Decimal {
	if v := os.Getenv(key); v != "" {
		if parsed, err := decimal.NewFromString(v); err == nil {
			return parsed
		}
	}
	d, _ := decimal.NewFromString(fallback)
	return d
}
