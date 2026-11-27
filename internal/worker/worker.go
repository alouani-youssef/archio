// Package worker wires the background process that consumes archio events.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"archio/internal/chunkquality"
	"archio/internal/config"
	"archio/internal/database"
	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/processing/dedup"
	"archio/internal/processing/docling"
	"archio/internal/processing/embedding"
	"archio/internal/processing/indexing"
	"archio/internal/processing/quality"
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
	doclingClient := docling.NewClient(docling.Config{
		BaseURL:      cfg.Worker.DoclingURL,
		APIKey:       cfg.Worker.DoclingAPIKey,
		PollInterval: cfg.Worker.DoclingPollInterval,
		// Each conversion runs two docling tasks within DOCLING_TIMEOUT.
		DocumentTimeout: doclingDocumentTimeout(cfg.Worker.DoclingTimeout),
	})
	pingCtx, cancelPing := context.WithTimeout(ctx, 5*time.Second)
	if err := doclingClient.Ping(pingCtx); err != nil {
		logger.Warn("docling is not reachable at startup; while it stays unreachable, conversions are put back and retried after the first retry delay without spending attempts", "url", cfg.Worker.DoclingURL, "error", err)
	}
	cancelPing()
	embeddingsClient := embeddings.New(embeddings.Config{BaseURL: cfg.Worker.EmbeddingsURL, BatchSize: cfg.Worker.EmbeddingsBatch})
	pingCtx, cancelPing = context.WithTimeout(ctx, 5*time.Second)
	if err := embeddingsClient.Ping(pingCtx); err != nil {
		logger.Warn("embeddings server is not reachable at startup; while it stays unreachable, embedding is put back and retried after the first retry delay without spending attempts", "url", cfg.Worker.EmbeddingsURL, "error", err)
	}
	cancelPing()
	topology := events.NewTopology(cfg.Worker.RetryDelays)
	pipeline := NewPipeline(connection.Client(), PipelineOptions{
		Phases:      defaultPhases(connection.Client(), blobs, doclingClient, embeddingsClient, cfg.Worker.EmbeddingsBatch, cfg.Worker.ChunkQuality),
		MaxAttempts: topology.MaxAttempts(),
		LeaseTTL:    cfg.Worker.HandlerTimeout,
		PhaseLeases: map[events.Phase]time.Duration{events.PhaseConversion: cfg.Worker.DoclingTimeout},
		Logger:      logger,
	})
	consumer, err := events.NewConsumer(broker, pipeline, events.ConsumerOptions{
		Concurrency:    cfg.Worker.Concurrency,
		HandlerTimeout: cfg.Worker.HandlerTimeout,
		PhaseTimeouts:  map[events.Phase]time.Duration{events.PhaseConversion: cfg.Worker.DoclingTimeout},
		PhaseConcurrency: map[events.Phase]int{
			events.PhaseConversion: cfg.Worker.DoclingConcurrency,
			events.PhaseEmbedding:  cfg.Worker.EmbeddingsConcurrency,
		},
		ShutdownGrace: cfg.Worker.ShutdownGrace,
		Logger:        logger,
		Topology:      topology,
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

// doclingDocumentTimeout is the processing limit sent to docling for each of
// a conversion's two tasks: half of DOCLING_TIMEOUT (whole seconds) minus 30s
// of slack, at least 60s. It stops docling tasks orphaned by a cancelled
// conversion.
func doclingDocumentTimeout(total time.Duration) time.Duration {
	d := (total / 2).Truncate(time.Second) - 30*time.Second
	return max(d, 60*time.Second)
}

// defaultPhases maps every phase in events.Phases to its implementation.
func defaultPhases(client *ent.Client, blobs storage.Storage, conv docling.Converter, emb embedding.Embedder, embeddingBatch int, chunkQuality chunkquality.Config) map[events.Phase]processing.Phase {
	return map[events.Phase]processing.Phase{
		events.PhaseDeduplication: dedup.New(client),
		events.PhaseConversion:    docling.NewConversion(client, blobs, conv),
		events.PhaseQuality:       quality.NewPhase(client, chunkQuality),
		events.PhaseEmbedding:     embedding.New(client, emb, embeddingBatch),
		events.PhaseIndexing:      indexing.New(client),
	}
}
