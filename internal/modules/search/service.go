package search

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"archio/internal/auth"
	"archio/internal/embeddings"
	"archio/internal/ent"
	apperr "archio/pkg/errors"
	"github.com/google/uuid"
)

// Embedder turns texts into vectors; *embeddings.Client implements it.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

var errEmbeddingsUnavailable = apperr.New(http.StatusServiceUnavailable, "embeddings_unavailable", "the embeddings service is unavailable, try again later")

type service struct {
	client *ent.Client
	repo   *repository
	emb    Embedder
}

// embed returns the query vector. Any failure other than the caller's own
// cancellation (an outage, a 4xx, a response of the wrong shape) means the
// embeddings service cannot serve this query: it is logged and answered 503.
func (s *service) embed(ctx context.Context, q string) ([]float32, error) {
	vecs, err := s.emb.Embed(ctx, []string{q})
	if err == nil {
		switch {
		case len(vecs) != 1:
			err = fmt.Errorf("got %d vectors for 1 input", len(vecs))
		case len(vecs[0]) != embeddings.Dimensions:
			err = fmt.Errorf("vector has %d dimensions, want %d", len(vecs[0]), embeddings.Dimensions)
		default:
			return vecs[0], nil
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	log.Printf("search: embed query: %v", err)
	return nil, errEmbeddingsUnavailable
}

// run embeds the query, searches the principal's bucket and stores the
// search. A nil searchID means storing failed; the hits are still valid.
func (s *service) run(ctx context.Context, pr auth.SearchPrincipal, p Params) (*uuid.UUID, []Hit, error) {
	vec, err := s.embed(ctx, p.Query)
	if err != nil {
		return nil, nil, err
	}
	start := time.Now()
	hits, err := s.repo.search(ctx, pr.BucketID, p, vec)
	if err != nil {
		return nil, nil, err
	}
	latency := time.Since(start)

	id, err := s.store(ctx, pr, p, hits, latency)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("search: store search for key %s: %v", pr.KeyID, err)
		}
		return nil, hits, nil
	}
	return &id, hits, nil
}

// store writes the Search and its SearchResult rows in one transaction.
func (s *service) store(ctx context.Context, pr auth.SearchPrincipal, p Params, hits []Hit, latency time.Duration) (uuid.UUID, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	row, err := tx.Search.Create().
		SetQuery(p.Query).
		SetParams(storedParams(p)).
		SetResultCount(len(hits)).
		SetLatencyMs(int(latency.Milliseconds())).
		SetBucketID(pr.BucketID).
		SetSearchKeyID(pr.KeyID).
		Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return uuid.Nil, err
	}
	if len(hits) > 0 {
		creates := make([]*ent.SearchResultCreate, 0, len(hits))
		for _, h := range hits {
			creates = append(creates, tx.SearchResult.Create().SetSearch(row).SetRank(h.Rank).
				SetScore(h.Score).SetVersionID(h.VersionID).SetChunkPosition(h.ChunkPosition))
		}
		if err := tx.SearchResult.CreateBulk(creates...).Exec(ctx); err != nil {
			_ = tx.Rollback()
			return uuid.Nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return uuid.Nil, err
	}
	return row.ID, nil
}

// storedParams is the params JSON of a stored search (the query is its own column).
func storedParams(p Params) map[string]any {
	cts := p.ContentTypes
	if cts == nil {
		cts = []string{}
	}
	meta := make([]map[string]any, 0, len(p.Meta))
	for _, f := range p.Meta {
		meta = append(meta, map[string]any{"prop": f.Prop, "op": f.Op, "values": f.Values})
	}
	return map[string]any{
		"contentTypes": cts,
		"metadata":     meta,
		"limit":        p.Limit,
		"allVersions":  p.AllVersions,
		"groupBy":      p.GroupBy,
	}
}
