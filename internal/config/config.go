package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime configuration loaded exclusively from environment variables.
// No default credentials or secrets are embedded in code.
type Config struct {
	DatabaseURL    string
	Port           int
	LogLevel       string
	IdempotencyTTL time.Duration
}

// Load reads configuration from environment variables and fails fast on invalid or missing values.
func Load() (Config, error) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		return Config{}, errors.New("DATABASE_URL environment variable is required")
	}

	port := 8080
	if rawPort := strings.TrimSpace(os.Getenv("APP_PORT")); rawPort != "" {
		parsed, err := strconv.Atoi(rawPort)
		if err != nil || parsed <= 0 || parsed > 65535 {
			return Config{}, fmt.Errorf("invalid APP_PORT %q: must be 1-65535", rawPort)
		}
		port = parsed
	}

	logLevel := strings.ToLower(strings.TrimSpace(os.Getenv("LOG_LEVEL")))
	if logLevel == "" {
		logLevel = "info"
	}

	ttl := 24 * time.Hour
	if rawTTL := strings.TrimSpace(os.Getenv("IDEMPOTENCY_TTL")); rawTTL != "" {
		parsed, err := time.ParseDuration(rawTTL)
		if err != nil || parsed <= 0 {
			return Config{}, fmt.Errorf("invalid IDEMPOTENCY_TTL %q: must be positive duration", rawTTL)
		}
		ttl = parsed
	}

	return Config{
		DatabaseURL:    dbURL,
		Port:           port,
		LogLevel:       logLevel,
		IdempotencyTTL: ttl,
	}, nil
}
