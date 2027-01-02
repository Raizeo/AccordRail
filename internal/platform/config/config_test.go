package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/database"
)

func setBaseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/accordrail?sslmode=disable")
	t.Setenv("ACCORDRAIL_ENV", "")
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("METRICS_ENABLED", "")
	t.Setenv("WORKER_METRICS_ADDR", "")
	t.Setenv("DB_MAX_CONNS", "")
	t.Setenv("DB_MIN_CONNS", "")
	t.Setenv("DB_MAX_CONN_LIFETIME", "")
	t.Setenv("DB_MAX_CONN_IDLE_TIME", "")
	t.Setenv("DB_CONNECT_TIMEOUT", "")
	t.Setenv("DB_STATEMENT_TIMEOUT", "")
	t.Setenv("DB_LOCK_TIMEOUT", "")
	t.Setenv("DB_IDLE_IN_TRANSACTION_SESSION_TIMEOUT", "")
	t.Setenv("WORKER_ID", "")
	t.Setenv("WORKER_BATCH_SIZE", "")
	t.Setenv("WORKER_MAX_CONCURRENCY", "")
	t.Setenv("WORKER_POLL_INTERVAL", "")
	t.Setenv("WORKER_LEASE_DURATION", "")
	t.Setenv("WORKER_HANDLER_TIMEOUT", "")
	t.Setenv("WORKER_SHUTDOWN_GRACE", "")
	t.Setenv("WORKER_RETRY_BASE_DELAY", "")
	t.Setenv("WORKER_RETRY_MAX_DELAY", "")
}

func TestLoadValidConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/accordrail?sslmode=disable")
	t.Setenv("HTTP_ADDR", ":9090")
	t.Setenv("LOG_LEVEL", "debug")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.HTTPAddr != ":9090" || cfg.LogLevel != "debug" {
		t.Fatalf("Load() = %#v, want configured address and log level", cfg)
	}
}

func TestLoadRequiresPostgresURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("Load() error = nil, want missing database URL error")
	}
}

func TestLoadRejectsInvalidLogLevel(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/accordrail")
	t.Setenv("LOG_LEVEL", "verbose")
	if _, err := Load(); err == nil {
		t.Fatal("Load() error = nil, want invalid log level error")
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://user:pass@localhost:5432/accordrail")
	t.Setenv("ACCORDRAIL_ENV", "")
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("METRICS_ENABLED", "")
	t.Setenv("WORKER_METRICS_ADDR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Environment != "development" || cfg.HTTPAddr != ":8080" || cfg.LogLevel != "info" {
		t.Fatalf("Load() defaults = %#v, want development/:8080/info", cfg)
	}
	if !cfg.MetricsEnabled || cfg.WorkerMetricsAddr != ":9091" {
		t.Fatalf("Load() metrics defaults = enabled:%v addr:%q, want true/:9091", cfg.MetricsEnabled, cfg.WorkerMetricsAddr)
	}
}

func TestLoadMetricsConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/accordrail")

	tests := []struct {
		name        string
		enabled     string
		workerAddr  string
		wantEnabled bool
		wantAddr    string
		wantErr     bool
	}{
		{name: "explicit true", enabled: "true", workerAddr: ":9100", wantEnabled: true, wantAddr: ":9100"},
		{name: "numeric true", enabled: "1", workerAddr: "127.0.0.1:9101", wantEnabled: true, wantAddr: "127.0.0.1:9101"},
		{name: "explicit false", enabled: "false", workerAddr: "invalid-when-disabled", wantEnabled: false, wantAddr: "invalid-when-disabled"},
		{name: "numeric false", enabled: "0", workerAddr: "", wantEnabled: false, wantAddr: ":9091"},
		{name: "invalid bool", enabled: "maybe", workerAddr: ":9091", wantErr: true},
		{name: "invalid worker addr", enabled: "true", workerAddr: "not-a-port", wantErr: true},
		{name: "non-numeric worker port", enabled: "true", workerAddr: ":metrics", wantErr: true},
		{name: "empty port colon only", enabled: "true", workerAddr: ":", wantErr: true},
		{name: "empty port with host", enabled: "true", workerAddr: "localhost:", wantErr: true},
		{name: "negative port", enabled: "true", workerAddr: ":-1", wantErr: true},
		{name: "port out of range", enabled: "true", workerAddr: ":99999", wantErr: true},
		{name: "ephemeral port zero", enabled: "true", workerAddr: ":0", wantEnabled: true, wantAddr: ":0"},
		{name: "default valid port", enabled: "true", workerAddr: ":9091", wantEnabled: true, wantAddr: ":9091"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("METRICS_ENABLED", tc.enabled)
			t.Setenv("WORKER_METRICS_ADDR", tc.workerAddr)
			cfg, err := Load()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Load() error = nil for %s, want error", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() unexpected error for %s: %v", tc.name, err)
			}
			if cfg.MetricsEnabled != tc.wantEnabled || cfg.WorkerMetricsAddr != tc.wantAddr {
				t.Fatalf("Load() = enabled:%v addr:%q, want %v/%q", cfg.MetricsEnabled, cfg.WorkerMetricsAddr, tc.wantEnabled, tc.wantAddr)
			}
		})
	}
}

func TestLoadRejectsInvalidInputs(t *testing.T) {
	tests := []struct {
		name  string
		dbURL string
		addr  string
		level string
	}{
		{name: "mysql scheme", dbURL: "mysql://user:pass@localhost:3306/db", addr: ":8080", level: "info"},
		{name: "missing user", dbURL: "postgres://localhost:5432/db", addr: ":8080", level: "info"},
		{name: "missing host", dbURL: "postgres://user:pass@/db", addr: ":8080", level: "info"},
		{name: "invalid addr format", dbURL: "postgres://user:pass@localhost:5432/db", addr: "localhost", level: "info"},
		{name: "non-numeric port", dbURL: "postgres://user:pass@localhost:5432/db", addr: ":http", level: "info"},
		{name: "port zero", dbURL: "postgres://user:pass@localhost:5432/db", addr: ":0", level: "info"},
		{name: "negative port", dbURL: "postgres://user:pass@localhost:5432/db", addr: ":-1", level: "info"},
		{name: "port above 65535", dbURL: "postgres://user:pass@localhost:5432/db", addr: ":65536", level: "info"},
		{name: "empty port after colon", dbURL: "postgres://user:pass@localhost:5432/db", addr: ":", level: "info"},
		{name: "invalid log level", dbURL: "postgres://user:pass@localhost:5432/db", addr: ":8080", level: "trace"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", tc.dbURL)
			t.Setenv("HTTP_ADDR", tc.addr)
			t.Setenv("LOG_LEVEL", tc.level)
			if _, err := Load(); err == nil {
				t.Fatalf("Load() error = nil for %s, want error", tc.name)
			}
		})
	}
}

func TestLoadDatabaseAndWorkerDefaults(t *testing.T) {
	setBaseEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Database.MaxConns != 0 || cfg.Database.MinConns != 0 || cfg.Database.MaxConnLifetime != 0 || cfg.Database.ConnectTimeout != 0 {
		t.Fatalf("unexpected database defaults: %#v", cfg.Database)
	}
	if cfg.Database.MaxConnIdleTime != 5*time.Minute {
		t.Fatalf("MaxConnIdleTime = %v, want 5m", cfg.Database.MaxConnIdleTime)
	}
	if cfg.Database.StatementTimeout != 0 || cfg.Database.LockTimeout != 0 || cfg.Database.IdleInTransactionSessionTimeout != 0 {
		t.Fatalf("unexpected database timeout defaults: %#v", cfg.Database)
	}
	if cfg.Worker.ID != "" || cfg.Worker.BatchSize != 16 || cfg.Worker.MaxConcurrency != 16 {
		t.Fatalf("unexpected worker sizing defaults: %#v", cfg.Worker)
	}
	if cfg.Worker.PollInterval != time.Second || cfg.Worker.LeaseDuration != 30*time.Second || cfg.Worker.HandlerTimeout != 20*time.Second || cfg.Worker.ShutdownGrace != 15*time.Second {
		t.Fatalf("unexpected worker timing defaults: %#v", cfg.Worker)
	}
	if cfg.Worker.RetryBaseDelay != time.Second || cfg.Worker.RetryMaxDelay != 5*time.Minute {
		t.Fatalf("unexpected worker retry defaults: %#v", cfg.Worker)
	}
}

func TestLoadDatabaseConfigOverridesAndValidation(t *testing.T) {
	t.Run("valid overrides", func(t *testing.T) {
		setBaseEnv(t)
		t.Setenv("DB_MAX_CONNS", "25")
		t.Setenv("DB_MIN_CONNS", "5")
		t.Setenv("DB_MAX_CONN_LIFETIME", "30m")
		t.Setenv("DB_MAX_CONN_IDLE_TIME", "10m")
		t.Setenv("DB_CONNECT_TIMEOUT", "3s")
		t.Setenv("DB_STATEMENT_TIMEOUT", "5s")
		t.Setenv("DB_LOCK_TIMEOUT", "2s")
		t.Setenv("DB_IDLE_IN_TRANSACTION_SESSION_TIMEOUT", "15s")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.Database.MaxConns != 25 || cfg.Database.MinConns != 5 {
			t.Fatalf("pool bounds = %d/%d, want 25/5", cfg.Database.MaxConns, cfg.Database.MinConns)
		}
		if cfg.Database.MaxConnLifetime != 30*time.Minute || cfg.Database.MaxConnIdleTime != 10*time.Minute || cfg.Database.ConnectTimeout != 3*time.Second {
			t.Fatalf("pool durations = %#v", cfg.Database)
		}
		if cfg.Database.StatementTimeout != 5*time.Second || cfg.Database.LockTimeout != 2*time.Second || cfg.Database.IdleInTransactionSessionTimeout != 15*time.Second {
			t.Fatalf("pg timeouts = %#v", cfg.Database)
		}
	})

	invalid := []struct {
		name string
		env  map[string]string
	}{
		{name: "non-int max conns", env: map[string]string{"DB_MAX_CONNS": "abc"}},
		{name: "negative max conns", env: map[string]string{"DB_MAX_CONNS": "-1"}},
		{name: "negative min conns", env: map[string]string{"DB_MIN_CONNS": "-1"}},
		{name: "min exceeds max", env: map[string]string{"DB_MAX_CONNS": "4", "DB_MIN_CONNS": "5"}},
		{name: "invalid lifetime", env: map[string]string{"DB_MAX_CONN_LIFETIME": "soon"}},
		{name: "negative idle time", env: map[string]string{"DB_MAX_CONN_IDLE_TIME": "-1s"}},
		{name: "negative connect timeout", env: map[string]string{"DB_CONNECT_TIMEOUT": "-1s"}},
		{name: "negative statement timeout", env: map[string]string{"DB_STATEMENT_TIMEOUT": "-1s"}},
		{name: "sub-ms statement timeout", env: map[string]string{"DB_STATEMENT_TIMEOUT": "500us"}},
		{name: "sub-ms lock timeout", env: map[string]string{"DB_LOCK_TIMEOUT": "100us"}},
		{name: "sub-ms idle in tx timeout", env: map[string]string{"DB_IDLE_IN_TRANSACTION_SESSION_TIMEOUT": "1us"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			setBaseEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() error = nil for %s, want error", tc.name)
			}
			if strings.Contains(err.Error(), "pass") {
				t.Fatalf("Load() error leaked credential: %v", err)
			}
		})
	}
}

func TestLoadWorkerConfigOverridesAndValidation(t *testing.T) {
	t.Run("valid overrides", func(t *testing.T) {
		setBaseEnv(t)
		t.Setenv("WORKER_ID", "worker-a")
		t.Setenv("WORKER_BATCH_SIZE", "32")
		t.Setenv("WORKER_MAX_CONCURRENCY", "8")
		t.Setenv("WORKER_POLL_INTERVAL", "2s")
		t.Setenv("WORKER_LEASE_DURATION", "1m")
		t.Setenv("WORKER_HANDLER_TIMEOUT", "45s")
		t.Setenv("WORKER_SHUTDOWN_GRACE", "20s")
		t.Setenv("WORKER_RETRY_BASE_DELAY", "2s")
		t.Setenv("WORKER_RETRY_MAX_DELAY", "2m")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.Worker.ID != "worker-a" || cfg.Worker.BatchSize != 32 || cfg.Worker.MaxConcurrency != 8 {
			t.Fatalf("worker sizing = %#v", cfg.Worker)
		}
		if cfg.Worker.PollInterval != 2*time.Second || cfg.Worker.LeaseDuration != time.Minute || cfg.Worker.HandlerTimeout != 45*time.Second || cfg.Worker.ShutdownGrace != 20*time.Second {
			t.Fatalf("worker timings = %#v", cfg.Worker)
		}
		if cfg.Worker.RetryBaseDelay != 2*time.Second || cfg.Worker.RetryMaxDelay != 2*time.Minute {
			t.Fatalf("worker retry = %#v", cfg.Worker)
		}
	})

	invalid := []struct {
		name string
		env  map[string]string
	}{
		{name: "zero batch size", env: map[string]string{"WORKER_BATCH_SIZE": "0"}},
		{name: "negative concurrency", env: map[string]string{"WORKER_MAX_CONCURRENCY": "-2"}},
		{name: "non-int batch size", env: map[string]string{"WORKER_BATCH_SIZE": "many"}},
		{name: "zero poll interval", env: map[string]string{"WORKER_POLL_INTERVAL": "0s"}},
		{name: "invalid lease duration", env: map[string]string{"WORKER_LEASE_DURATION": "forever"}},
		{name: "handler timeout equals lease", env: map[string]string{"WORKER_LEASE_DURATION": "30s", "WORKER_HANDLER_TIMEOUT": "30s"}},
		{name: "handler timeout exceeds lease", env: map[string]string{"WORKER_LEASE_DURATION": "30s", "WORKER_HANDLER_TIMEOUT": "31s"}},
		{name: "shutdown grace equals lease", env: map[string]string{"WORKER_LEASE_DURATION": "30s", "WORKER_SHUTDOWN_GRACE": "30s"}},
		{name: "zero retry base delay", env: map[string]string{"WORKER_RETRY_BASE_DELAY": "0s"}},
		{name: "retry base exceeds max", env: map[string]string{"WORKER_RETRY_BASE_DELAY": "10s", "WORKER_RETRY_MAX_DELAY": "5s"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			setBaseEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, err := Load(); err == nil {
				t.Fatalf("Load() error = nil for %s, want error", tc.name)
			}
		})
	}
}

func TestConfigFormattingRedactsDatabasePassword(t *testing.T) {
	const sentinel = "s3cr3t-passw0rd"
	dsn := "postgres://user:" + sentinel + "@db.example.com:5432/app?sslmode=require"
	cfg := Config{
		Environment:       "test",
		HTTPAddr:          ":8080",
		DatabaseURL:       dsn,
		LogLevel:          "info",
		MetricsEnabled:    true,
		WorkerMetricsAddr: ":9091",
		Database:          DatabaseConfig{MaxConns: 3},
		Worker:            WorkerConfig{BatchSize: 4},
	}

	// The exported field itself stays untouched for runtime callers.
	if cfg.DatabaseURL != dsn {
		t.Fatalf("DatabaseURL field = %q, want the original DSN", cfg.DatabaseURL)
	}

	formats := []string{"%s", "%v", "%+v", "%#v"}
	for _, format := range formats {
		out := fmt.Sprintf(format, cfg)
		if strings.Contains(out, sentinel) {
			t.Errorf("Sprintf(%q, cfg) leaked the database password: %s", format, out)
		}
		if !strings.Contains(out, "xxxxx") {
			t.Errorf("Sprintf(%q, cfg) = %s, want masked password", format, out)
		}
	}

	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "cfg", cfg)
	if strings.Contains(buf.String(), sentinel) {
		t.Errorf("slog output leaked the database password: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "xxxxx") {
		t.Errorf("slog output = %s, want masked password", buf.String())
	}
}

func TestConfigRedactionFallback(t *testing.T) {
	for _, dsn := range []string{"", "://not a url"} {
		cfg := Config{DatabaseURL: dsn}
		for _, format := range []string{"%v", "%#v"} {
			out := fmt.Sprintf(format, cfg)
			if !strings.Contains(out, "[REDACTED]") {
				t.Errorf("DSN %q format %q = %s, want [REDACTED] fallback", dsn, format, out)
			}
		}
	}
}

func TestDatabaseOptionsMapping(t *testing.T) {
	cfg := Config{Database: DatabaseConfig{
		MaxConns:                        7,
		MinConns:                        2,
		MaxConnLifetime:                 time.Minute,
		MaxConnIdleTime:                 3 * time.Minute,
		ConnectTimeout:                  4 * time.Second,
		StatementTimeout:                5 * time.Second,
		LockTimeout:                     6 * time.Second,
		IdleInTransactionSessionTimeout: 7 * time.Second,
	}}

	want := database.Options{
		MaxConns:                        7,
		MinConns:                        2,
		MaxConnLifetime:                 time.Minute,
		MaxConnIdleTime:                 3 * time.Minute,
		ConnectTimeout:                  4 * time.Second,
		StatementTimeout:                5 * time.Second,
		LockTimeout:                     6 * time.Second,
		IdleInTransactionSessionTimeout: 7 * time.Second,
	}
	if got := cfg.DatabaseOptions(); got != want {
		t.Errorf("DatabaseOptions() = %+v, want %+v", got, want)
	}
}
