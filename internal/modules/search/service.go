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
	"archio/internal/textindex"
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

// Result is what one search returns: the hits after the minScore cutoff,
// how many the cutoff removed, the versions in scope and, for an empty
// result, a notice explaining it.
type Result struct {
	Hits             []Hit
	BelowMinScore    int
	VersionsSearched int
	Notice           *Notice
}

// Notice explains an empty result. Codes and messages are fixed.
type Notice struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

const (
	noticeNoSearchableVersions = "no_searchable_versions"
	noticeCurrentNoText        = "current_versions_have_no_text"
	noticeAllBelowMinScore     = "all_below_min_score"
)

// notice picks the explanation for an empty result, most specific cause first.
func notice(res Result, scope Scope, minScore float64) *Notice {
	switch {
	case len(res.Hits) > 0:
		return nil
	case scope.VersionsSearched == 0:
		return &Notice{Code: noticeNoSearchableVersions, Message: "No finished versions in this bucket match the filters."}
	case !scope.HaveText && scope.OlderHaveText:
		return &Notice{Code: noticeCurrentNoText, Message: "The current versions of the matching objects have no searchable text; older versions do. Retry with allVersions=true."}
	case res.BelowMinScore > 0:
		return &Notice{Code: noticeAllBelowMinScore, Message: fmt.Sprintf("Matches were found but all scored below minScore %.2f.", minScore)}
	}
	return nil
}

// run embeds the query, searches the principal's bucket, applies the minScore
// cutoff and stores the search. A nil searchID means storing failed; the
// result is still valid.
func (s *service) run(ctx context.Context, pr auth.Principal, p Params) (*uuid.UUID, Result, error) {
	vec, err := s.embed(ctx, p.Query)
	if err != nil {
		return nil, Result{}, err
	}
	start := time.Now()
	hits, scope, err := s.repo.search(ctx, pr.BucketID, p, vec, p.Limit, nil, func(c []candidate, _ textindex.Stats) []Hit { return hitsOf(c) })
	if err != nil {
		return nil, Result{}, err
	}
	latency := time.Since(start)
	res := cutoff(hits, p.MinScore)
	res.VersionsSearched = scope.VersionsSearched
	res.Notice = notice(res, scope, p.MinScore)

	id, err := s.store(ctx, pr, p, res.Hits, latency)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("search: store search for key %s: %v", pr.KeyID, err)
		}
		return nil, res, nil
	}
	return &id, res, nil
}

// cutoff drops hits scoring below minScore and renumbers the ranks from 1.
// It runs after the SQL so the cutoff never triggers the exact re-run. A
// minScore of 0 keeps every hit, including negative similarities.
func cutoff(hits []Hit, minScore float64) Result {
	kept := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if minScore <= 0 || h.Score >= minScore {
			h.Rank = len(kept) + 1
			kept = append(kept, h)
		}
	}
	return Result{Hits: kept, BelowMinScore: len(hits) - len(kept)}
}

// store writes the Search and its SearchResult rows in one transaction.
func (s *service) store(ctx context.Context, pr auth.Principal, p Params, hits []Hit, latency time.Duration) (uuid.UUID, error) {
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
		SetAPIKeyID(pr.KeyID).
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
		"minScore":     p.MinScore,
	}
}
