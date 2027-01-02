package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/config"
	"github.com/Raizeo/AccordRail/internal/platform/database"
	"github.com/Raizeo/AccordRail/internal/platform/logging"
	"github.com/Raizeo/AccordRail/internal/platform/metrics"
	"github.com/Raizeo/AccordRail/internal/platform/tracing/otelsetup"
	"github.com/Raizeo/AccordRail/internal/workflow/outbox"
)

func main() {
	if err := run(); err != nil {
		slog.Error("worker stopped", "error", err)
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
	telemetry, err := otelsetup.Setup(ctx, cfg.Tracing, "accordrail-worker", cfg.Environment, logger)
	if err != nil {
		logger.Warn("failed to initialize OpenTelemetry tracing; continuing with no-op tracer", "error", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetry.Shutdown(shutdownCtx); err != nil {
			logger.Warn("failed to flush OpenTelemetry traces during shutdown", "error", err)
		}
	}()

	pool, err := database.OpenWithOptions(ctx, cfg.DatabaseURL, database.Options{
		MaxConns:                        cfg.Database.MaxConns,
		MinConns:                        cfg.Database.MinConns,
		MaxConnLifetime:                 cfg.Database.MaxConnLifetime,
		MaxConnIdleTime:                 cfg.Database.MaxConnIdleTime,
		ConnectTimeout:                  cfg.Database.ConnectTimeout,
		StatementTimeout:                cfg.Database.StatementTimeout,
		LockTimeout:                     cfg.Database.LockTimeout,
		IdleInTransactionSessionTimeout: cfg.Database.IdleInTransactionSessionTimeout,
	})
	if err != nil {
		return err
	}
	defer pool.Close()

	store := outbox.NewStore(pool)
	registry := outbox.NewRegistry()
	workerCfg := outbox.DefaultConfig()
	if cfg.Worker.ID != "" {
		workerCfg.WorkerID = cfg.Worker.ID
	}
	workerCfg.BatchSize = cfg.Worker.BatchSize
	workerCfg.MaxConcurrency = cfg.Worker.MaxConcurrency
	workerCfg.PollInterval = cfg.Worker.PollInterval
	workerCfg.LeaseDuration = cfg.Worker.LeaseDuration
	workerCfg.HandlerTimeout = cfg.Worker.HandlerTimeout
	workerCfg.ShutdownGrace = cfg.Worker.ShutdownGrace
	workerCfg.Retry.BaseDelay = cfg.Worker.RetryBaseDelay
	workerCfg.Retry.MaxDelay = cfg.Worker.RetryMaxDelay
	var metricsRegistry *metrics.Registry
	if cfg.MetricsEnabled {
		metricsRegistry = metrics.NewRegistry()
		workerCfg.Metrics = metricsRegistry
	}
	workerCfg.TracerProvider = telemetry.TracerProvider
	worker, err := outbox.NewWorker(store, registry, logger, workerCfg)
	if err != nil {
		return err
	}

	var metricsServer *http.Server
	var metricsErr chan error
	if cfg.MetricsEnabled {
		ln, err := net.Listen("tcp", cfg.WorkerMetricsAddr)
		if err != nil {
			return err
		}
		metricsServer = metrics.NewServer(ln.Addr().String(), metricsRegistry)
		metricsErr = make(chan error, 1)
		logger.Info("worker metrics listening", "address", ln.Addr().String())
		go func() {
			metricsErr <- metricsServer.Serve(ln)
		}()
	}

	logger.Info("worker started",
		"environment", cfg.Environment,
		"worker_id", workerCfg.WorkerID,
		"registered_handlers", registry.Len(),
		"metrics_enabled", cfg.MetricsEnabled,
	)

	workerErr := make(chan error, 1)
	go func() {
		workerErr <- worker.Run(ctx)
	}()

	var runErr error
	if metricsServer != nil {
		select {
		case runErr = <-workerErr:
		case err := <-metricsErr:
			if !errors.Is(err, http.ErrServerClosed) {
				logger.Error("worker metrics server stopped unexpectedly", "error", err)
				stop()
				runErr = err
				<-workerErr
			} else {
				runErr = <-workerErr
			}
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := metricsServer.Shutdown(shutdownCtx); err != nil && runErr == nil {
			runErr = err
		}
	} else {
		runErr = <-workerErr
	}

	if runErr != nil {
		return runErr
	}
	logger.Info("worker shut down")
	return nil
}
