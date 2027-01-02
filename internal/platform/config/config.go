package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultDBMaxConnIdleTime  = 5 * time.Minute
	defaultWorkerBatchSize    = 16
	defaultWorkerMaxConcur    = 16
	defaultWorkerPollInterval = 1 * time.Second
	defaultWorkerLeaseDur     = 30 * time.Second
	defaultWorkerHandlerTO    = 20 * time.Second
	defaultWorkerShutdownGr   = 15 * time.Second
	defaultWorkerRetryBase    = 1 * time.Second
	defaultWorkerRetryMax     = 5 * time.Minute
)

// DatabaseConfig contains PostgreSQL connection pool and runtime timeout settings.
// Zero values for optional bounds and timeouts preserve driver/server defaults.
type DatabaseConfig struct {
	MaxConns                        int32
	MinConns                        int32
	MaxConnLifetime                 time.Duration
	MaxConnIdleTime                 time.Duration
	ConnectTimeout                  time.Duration
	StatementTimeout                time.Duration
	LockTimeout                     time.Duration
	IdleInTransactionSessionTimeout time.Duration
}

// WorkerConfig contains runtime tuning settings for the outbox worker.
type WorkerConfig struct {
	ID             string
	BatchSize      int
	MaxConcurrency int
	PollInterval   time.Duration
	LeaseDuration  time.Duration
	HandlerTimeout time.Duration
	ShutdownGrace  time.Duration
	RetryBaseDelay time.Duration
	RetryMaxDelay  time.Duration
}

// TracingConfig controls optional OpenTelemetry trace export.
// Tracing is disabled by default so startup does not require a collector.
type TracingConfig struct {
	Enabled      bool
	ServiceName  string
	OTLPEndpoint string
	SampleRatio  float64
}

// Config contains runtime settings shared by the API and worker.
type Config struct {
	Environment       string
	HTTPAddr          string
	DatabaseURL       string
	LogLevel          string
	MetricsEnabled    bool
	WorkerMetricsAddr string
	Database          DatabaseConfig
	Worker            WorkerConfig
	Tracing           TracingConfig
}

// Load reads environment variables and rejects invalid configuration before startup.
func Load() (Config, error) {
	metricsEnabled, err := boolValue("METRICS_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	dbCfg, err := loadDatabaseConfig()
	if err != nil {
		return Config{}, err
	}
	workerCfg, err := loadWorkerConfig()
	if err != nil {
		return Config{}, err
	}
	tracingCfg, err := loadTracingConfig()
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		Environment:       value("ACCORDRAIL_ENV", "development"),
		HTTPAddr:          value("HTTP_ADDR", ":8080"),
		DatabaseURL:       strings.TrimSpace(os.Getenv("DATABASE_URL")),
		LogLevel:          strings.ToLower(value("LOG_LEVEL", "info")),
		MetricsEnabled:    metricsEnabled,
		WorkerMetricsAddr: value("WORKER_METRICS_ADDR", ":9091"),
		Database:          dbCfg,
		Worker:            workerCfg,
		Tracing:           tracingCfg,
	}
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required")
	}
	parsed, err := url.Parse(cfg.DatabaseURL)
	if err != nil || parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" || parsed.Hostname() == "" || parsed.User == nil {
		return Config{}, errors.New("DATABASE_URL must be a valid PostgreSQL URL with a host and user")
	}
	if cfg.LogLevel != "debug" && cfg.LogLevel != "info" && cfg.LogLevel != "warn" && cfg.LogLevel != "error" {
		return Config{}, errors.New("LOG_LEVEL must be debug, info, warn, or error")
	}
	if err := validateAddr("HTTP_ADDR", cfg.HTTPAddr, false); err != nil {
		return Config{}, err
	}
	if cfg.MetricsEnabled {
		if err := validateAddr("WORKER_METRICS_ADDR", cfg.WorkerMetricsAddr, true); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

func loadDatabaseConfig() (DatabaseConfig, error) {
	maxConns, err := int32Value("DB_MAX_CONNS", 0)
	if err != nil {
		return DatabaseConfig{}, err
	}
	minConns, err := int32Value("DB_MIN_CONNS", 0)
	if err != nil {
		return DatabaseConfig{}, err
	}
	maxConnLifetime, err := durationValue("DB_MAX_CONN_LIFETIME", 0)
	if err != nil {
		return DatabaseConfig{}, err
	}
	maxConnIdleTime, err := durationValue("DB_MAX_CONN_IDLE_TIME", defaultDBMaxConnIdleTime)
	if err != nil {
		return DatabaseConfig{}, err
	}
	connectTimeout, err := durationValue("DB_CONNECT_TIMEOUT", 0)
	if err != nil {
		return DatabaseConfig{}, err
	}
	statementTimeout, err := pgTimeoutValue("DB_STATEMENT_TIMEOUT", 0)
	if err != nil {
		return DatabaseConfig{}, err
	}
	lockTimeout, err := pgTimeoutValue("DB_LOCK_TIMEOUT", 0)
	if err != nil {
		return DatabaseConfig{}, err
	}
	idleInTxTimeout, err := pgTimeoutValue("DB_IDLE_IN_TRANSACTION_SESSION_TIMEOUT", 0)
	if err != nil {
		return DatabaseConfig{}, err
	}

	if maxConns < 0 {
		return DatabaseConfig{}, errors.New("DB_MAX_CONNS must be >= 0")
	}
	if minConns < 0 {
		return DatabaseConfig{}, errors.New("DB_MIN_CONNS must be >= 0")
	}
	if maxConns > 0 && minConns > maxConns {
		return DatabaseConfig{}, errors.New("DB_MIN_CONNS must be <= DB_MAX_CONNS")
	}
	if maxConnLifetime < 0 {
		return DatabaseConfig{}, errors.New("DB_MAX_CONN_LIFETIME must be >= 0")
	}
	if maxConnIdleTime < 0 {
		return DatabaseConfig{}, errors.New("DB_MAX_CONN_IDLE_TIME must be >= 0")
	}
	if connectTimeout < 0 {
		return DatabaseConfig{}, errors.New("DB_CONNECT_TIMEOUT must be >= 0")
	}

	return DatabaseConfig{
		MaxConns:                        maxConns,
		MinConns:                        minConns,
		MaxConnLifetime:                 maxConnLifetime,
		MaxConnIdleTime:                 maxConnIdleTime,
		ConnectTimeout:                  connectTimeout,
		StatementTimeout:                statementTimeout,
		LockTimeout:                     lockTimeout,
		IdleInTransactionSessionTimeout: idleInTxTimeout,
	}, nil
}

func loadWorkerConfig() (WorkerConfig, error) {
	batchSize, err := intValue("WORKER_BATCH_SIZE", defaultWorkerBatchSize)
	if err != nil {
		return WorkerConfig{}, err
	}
	maxConcurrency, err := intValue("WORKER_MAX_CONCURRENCY", defaultWorkerMaxConcur)
	if err != nil {
		return WorkerConfig{}, err
	}
	pollInterval, err := durationValue("WORKER_POLL_INTERVAL", defaultWorkerPollInterval)
	if err != nil {
		return WorkerConfig{}, err
	}
	leaseDuration, err := durationValue("WORKER_LEASE_DURATION", defaultWorkerLeaseDur)
	if err != nil {
		return WorkerConfig{}, err
	}
	handlerTimeout, err := durationValue("WORKER_HANDLER_TIMEOUT", defaultWorkerHandlerTO)
	if err != nil {
		return WorkerConfig{}, err
	}
	shutdownGrace, err := durationValue("WORKER_SHUTDOWN_GRACE", defaultWorkerShutdownGr)
	if err != nil {
		return WorkerConfig{}, err
	}
	retryBaseDelay, err := durationValue("WORKER_RETRY_BASE_DELAY", defaultWorkerRetryBase)
	if err != nil {
		return WorkerConfig{}, err
	}
	retryMaxDelay, err := durationValue("WORKER_RETRY_MAX_DELAY", defaultWorkerRetryMax)
	if err != nil {
		return WorkerConfig{}, err
	}

	if batchSize <= 0 {
		return WorkerConfig{}, errors.New("WORKER_BATCH_SIZE must be positive")
	}
	if maxConcurrency <= 0 {
		return WorkerConfig{}, errors.New("WORKER_MAX_CONCURRENCY must be positive")
	}
	if pollInterval <= 0 {
		return WorkerConfig{}, errors.New("WORKER_POLL_INTERVAL must be positive")
	}
	if leaseDuration <= 0 {
		return WorkerConfig{}, errors.New("WORKER_LEASE_DURATION must be positive")
	}
	if handlerTimeout <= 0 || handlerTimeout >= leaseDuration {
		return WorkerConfig{}, errors.New("WORKER_HANDLER_TIMEOUT must be positive and strictly less than WORKER_LEASE_DURATION")
	}
	if shutdownGrace <= 0 || shutdownGrace >= leaseDuration {
		return WorkerConfig{}, errors.New("WORKER_SHUTDOWN_GRACE must be positive and strictly less than WORKER_LEASE_DURATION")
	}
	if retryBaseDelay <= 0 {
		return WorkerConfig{}, errors.New("WORKER_RETRY_BASE_DELAY must be positive")
	}
	if retryMaxDelay <= 0 || retryBaseDelay > retryMaxDelay {
		return WorkerConfig{}, errors.New("WORKER_RETRY_BASE_DELAY must be <= WORKER_RETRY_MAX_DELAY")
	}

	return WorkerConfig{
		ID:             strings.TrimSpace(os.Getenv("WORKER_ID")),
		BatchSize:      batchSize,
		MaxConcurrency: maxConcurrency,
		PollInterval:   pollInterval,
		LeaseDuration:  leaseDuration,
		HandlerTimeout: handlerTimeout,
		ShutdownGrace:  shutdownGrace,
		RetryBaseDelay: retryBaseDelay,
		RetryMaxDelay:  retryMaxDelay,
	}, nil
}

func validateAddr(name, addr string, allowZero bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" && !strings.HasPrefix(addr, ":") {
		return errors.New(name + " must be a host:port address")
	}
	if port == "" {
		return errors.New(name + " port is required")
	}
	minPort := 1
	if allowZero {
		minPort = 0
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < minPort || p > 65535 {
		return fmt.Errorf("%s port must be a number between %d and 65535", name, minPort)
	}
	return nil
}

func intValue(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid integer", key)
	}
	return v, nil
}

func int32Value(key string, fallback int32) (int32, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid 32-bit integer", key)
	}
	return int32(v), nil
}

func durationValue(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid duration (e.g. 5s, 2m)", key)
	}
	return d, nil
}

func pgTimeoutValue(key string, fallback time.Duration) (time.Duration, error) {
	d, err := durationValue(key, fallback)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("%s must be >= 0", key)
	}
	if d > 0 && d < time.Millisecond {
		return 0, fmt.Errorf("%s must be 0 or at least 1ms", key)
	}
	return d, nil
}

func boolValue(key string, fallback bool) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if raw == "" {
		return fallback, nil
	}
	switch raw {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, errors.New(key + " must be true, false, 1, or 0")
	}
}

func value(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func loadTracingConfig() (TracingConfig, error) {
	cfg := TracingConfig{
		Enabled:      false,
		ServiceName:  strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")),
		OTLPEndpoint: strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")),
		SampleRatio:  1.0,
	}

	if raw := strings.TrimSpace(os.Getenv("OTEL_TRACING_ENABLED")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return TracingConfig{}, errors.New("OTEL_TRACING_ENABLED must be a boolean")
		}
		cfg.Enabled = enabled
	}

	if raw := strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")); raw != "" {
		disabled, err := strconv.ParseBool(raw)
		if err != nil {
			return TracingConfig{}, errors.New("OTEL_SDK_DISABLED must be a boolean")
		}
		if disabled {
			cfg.Enabled = false
		}
	}

	if cfg.OTLPEndpoint != "" {
		parsed, err := url.Parse(cfg.OTLPEndpoint)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil {
			return TracingConfig{}, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT must be a valid http or https URL without embedded credentials")
		}
	}

	if raw := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG")); raw != "" {
		ratio, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 || ratio > 1 {
			return TracingConfig{}, errors.New("OTEL_TRACES_SAMPLER_ARG must be a number between 0 and 1")
		}
		cfg.SampleRatio = ratio
	}

	return cfg, nil
}
