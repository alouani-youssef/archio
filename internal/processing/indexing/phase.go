// Package indexing is the last pipeline phase: it counts the terms of a
// version's searchable chunks into its bucket's lexical index.
package indexing

import (
	"context"
	"fmt"
	"log/slog"

	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/objectversion"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/textindex"
	"github.com/google/uuid"
)

// Phase indexes a version's searchable (accepted or flagged, embedded) chunks.
type Phase struct {
	client *ent.Client
}

// New returns the indexing phase.
func New(client *ent.Client) *Phase {
	return &Phase{client: client}
}

// Run implements processing.Phase. It is idempotent: in one transaction it
// subtracts whatever an earlier run counted for the version, then counts its
// current searchable chunks.
func (p *Phase) Run(ctx context.Context, v *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (out processing.PhaseOutcome, err error) {
	bucketID, err := v.QueryObject().QueryBucket().OnlyID(ctx)
	if err != nil {
		return out, fmt.Errorf("load bucket of version: %w", err)
	}
	tx, err := p.client.Tx(ctx)
	if err != nil {
		return out, fmt.Errorf("begin indexing: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = textindex.Unindex(ctx, tx, bucketID, []uuid.UUID{v.ID}); err != nil {
		return out, err
	}
	rows, err := tx.Chunk.Query().
		Where(chunk.HasVersionWith(objectversion.ID(v.ID)),
			chunk.QualityIn(chunk.QualityAccepted, chunk.QualityFlagged), chunk.EmbeddingNotNil()).
		Order(ent.Asc(chunk.FieldPosition)).
		Select(chunk.FieldID, chunk.FieldContent).All(ctx)
	if err != nil {
		return out, fmt.Errorf("load chunks to index: %w", err)
	}
	chunks := make([]textindex.Chunk, len(rows))
	for i, r := range rows {
		chunks[i] = textindex.Chunk{ID: r.ID, Content: r.Content}
	}
	if err = textindex.Index(ctx, tx, bucketID, chunks); err != nil {
		return out, err
	}
	if err = tx.Commit(); err != nil {
		return out, fmt.Errorf("commit indexing: %w", err)
	}
	slog.Info("indexing", "versionId", v.ID, "chunks", len(chunks))
	return out, nil
}

var _ processing.Phase = (*Phase)(nil)
