// Package worker wires the background process that consumes archio events.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"archio/internal/config"
	"archio/internal/database"
	"archio/internal/ent"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/processing/dedup"
	"archio/internal/storage"
)

// Worker owns the infrastructure and consumer for one worker process.
type Worker struct {
	database *database.Connection
	broker   *events.Broker
	consumer *events.Consumer
}

// New opens PostgreSQL, RabbitMQ and read-only object storage, and sets up
// the consumer. It does not migrate the schema; the API owns it.
func New(ctx context.Context, cfg config.Config, logger *slog.Logger) (*Worker, error) {
	if logger == nil {
		logger = slog.Default()
	}
	connection, err := database.Open(ctx, cfg.DB)
	if err != nil {
		return nil, fmt.Errorf("initialize database: %w", err)
	}
	blobs, err := storage.OpenLocalReadOnly(cfg.Storage.Path)
	if err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("initialize object storage: %w", err)
	}
	broker, err := events.Open(ctx, cfg.Broker)
	if err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("initialize event broker: %w", err)
	}
	_ = blobs // read access to version bytes, for later phases
	topology := events.NewTopology(cfg.Worker.RetryDelays)
	pipeline := NewPipeline(connection.Client(), PipelineOptions{
		Phases:      defaultPhases(connection.Client()),
		MaxAttempts: topology.MaxAttempts(),
		LeaseTTL:    cfg.Worker.HandlerTimeout,
		Logger:      logger,
	})
	consumer, err := events.NewConsumer(broker, pipeline, events.ConsumerOptions{
		Concurrency:    cfg.Worker.Concurrency,
		HandlerTimeout: cfg.Worker.HandlerTimeout,
		ShutdownGrace:  cfg.Worker.ShutdownGrace,
		Logger:         logger,
		Topology:       topology,
	})
	if err != nil {
		_ = broker.Close()
		_ = connection.Close()
		return nil, fmt.Errorf("initialize event consumer: %w", err)
	}
	return &Worker{database: connection, broker: broker, consumer: consumer}, nil
}

// Run consumes until ctx is cancelled (returns nil after draining in-flight
// messages) or the broker connection is lost (returns an error).
func (w *Worker) Run(ctx context.Context) error {
	return w.consumer.Run(ctx)
}

// Close releases the worker's resources.
func (w *Worker) Close() error {
	if w == nil {
		return nil
	}
	return errors.Join(w.consumer.Close(), w.broker.Close(), w.database.Close())
}

// defaultPhases maps every phase in events.Phases to its implementation.
func defaultPhases(client *ent.Client) map[events.Phase]processing.Phase {
	return map[events.Phase]processing.Phase{
		events.PhaseDeduplication: dedup.New(client),
	}
}
