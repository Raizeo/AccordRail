package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/config"
	"github.com/Raizeo/AccordRail/internal/platform/database"
	"github.com/Raizeo/AccordRail/internal/platform/httpapi"
	"github.com/Raizeo/AccordRail/internal/platform/logging"
	"github.com/Raizeo/AccordRail/internal/platform/metrics"
)

func main() {
	if err := run(); err != nil {
		slog.Error("api stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logging.New(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := database.OpenWithOptions(ctx, cfg.DatabaseURL, cfg.DatabaseOptions())
	if err != nil {
		return err
	}
	defer pool.Close()

	var metricsRegistry *metrics.Registry
	if cfg.MetricsEnabled {
		metricsRegistry = metrics.NewRegistry()
	}
	server := httpapi.NewServerWithOptions(pool, httpapi.Options{
		MetricsEnabled: cfg.MetricsEnabled,
		Metrics:        metricsRegistry,
	})
	server.Addr = cfg.HTTPAddr
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("api listening",
			"address", cfg.HTTPAddr,
			"environment", cfg.Environment,
			"metrics_enabled", cfg.MetricsEnabled,
		)
		serverErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return err
		}
		logger.Info("api shut down")
		return nil
	}
}
