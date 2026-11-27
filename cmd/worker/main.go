package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"archio/internal/config"
	"archio/internal/worker"
)

func run(logger *slog.Logger) (runErr error) {
	cfg, err := config.LoadWorker(config.LoadOptions{RequireDotEnv: false})
	if err != nil {
		return fmt.Errorf("load worker configuration: %w", err)
	}

	startupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w, err := worker.New(startupCtx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, w.Close())
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Info("worker started", "concurrency", cfg.Worker.Concurrency, "handlerTimeout", cfg.Worker.HandlerTimeout, "retryDelays", cfg.Worker.RetryDelays, "doclingUrl", cfg.Worker.DoclingURL, "doclingConcurrency", cfg.Worker.DoclingConcurrency)
	if err := w.Run(ctx); err != nil {
		return err
	}
	logger.Info("worker stopped")
	return nil
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	if err := run(logger); err != nil {
		logger.Error("worker stopped", "error", err)
		os.Exit(1)
	}
}
