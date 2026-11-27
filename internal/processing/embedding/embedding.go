// Package embedding implements the processing phase that embeds a version's
// chunks for semantic search.
package embedding

import (
	"context"
	"errors"
	"fmt"

	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/objectversion"
	"archio/internal/events"
	"archio/internal/processing"
	"github.com/pgvector/pgvector-go"
)

// Embedder turns texts into vectors, one per text, in order. *embeddings.Client
// satisfies it.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Phase embeds the accepted and flagged chunks of a version that have no
// embedding yet.
type Phase struct {
	client    *ent.Client
	emb       Embedder
	batchSize int
}

// New returns the embedding phase. batchSize is the number of chunks embedded
// and written together (each batch in its own transaction); values below 1
// mean 1.
func New(client *ent.Client, emb Embedder, batchSize int) *Phase {
	return &Phase{client: client, emb: emb, batchSize: max(batchSize, 1)}
}

// Run implements processing.Phase. Chunks are embedded in batches and each
// batch is committed on its own, so after a failure the rows already written
// stay written and a rerun only does the rest.
func (p *Phase) Run(ctx context.Context, v *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	pending, err := p.client.Chunk.Query().
		// Only searchable chunks: rejected and not yet assessed ones are skipped.
		Where(chunk.HasVersionWith(objectversion.ID(v.ID)), chunk.EmbeddingIsNil(),
			chunk.QualityIn(chunk.QualityAccepted, chunk.QualityFlagged)).
		Order(ent.Asc(chunk.FieldPosition)).
		Select(chunk.FieldID, chunk.FieldContent).
		All(ctx)
	if err != nil {
		return processing.PhaseOutcome{}, fmt.Errorf("load chunks to embed: %w", err)
	}
	for start := 0; start < len(pending); start += p.batchSize {
		batch := pending[start:min(start+p.batchSize, len(pending))]
		if err := p.embedBatch(ctx, batch); err != nil {
			return processing.PhaseOutcome{}, err
		}
	}
	return processing.PhaseOutcome{}, nil
}

func (p *Phase) embedBatch(ctx context.Context, batch []*ent.Chunk) (err error) {
	texts := make([]string, len(batch))
	for i, c := range batch {
		texts[i] = c.Content
	}
	vectors, err := p.emb.Embed(ctx, texts)
	if errors.Is(err, embeddings.ErrUnavailable) {
		return fmt.Errorf("%w: %w", processing.ErrUnavailable, err)
	}
	if err != nil {
		return fmt.Errorf("embed chunks: %w", err)
	}
	if len(vectors) != len(batch) {
		return fmt.Errorf("embed chunks: got %d vectors for %d texts", len(vectors), len(batch))
	}

	tx, err := p.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding write: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	for i, c := range batch {
		vec := pgvector.NewVector(vectors[i])
		if err = tx.Chunk.UpdateOneID(c.ID).SetEmbedding(&vec).Exec(ctx); err != nil {
			return fmt.Errorf("store embedding: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit embeddings: %w", err)
	}
	return nil
}

var _ processing.Phase = (*Phase)(nil)
