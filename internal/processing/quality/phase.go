package quality

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"

	"archio/internal/chunkquality"
	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/objectversion"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/textindex"
	"github.com/google/uuid"
)

// updateBatch bounds the chunk ids per UPDATE (PostgreSQL bind parameters).
const updateBatch = 500

// Phase assesses every chunk of a version and stores the verdicts.
type Phase struct {
	client *ent.Client
	cfg    chunkquality.Config
}

// NewPhase returns the quality phase with the given thresholds.
func NewPhase(client *ent.Client, cfg chunkquality.Config) *Phase {
	return &Phase{client: client, cfg: cfg}
}

// group is the chunks sharing one verdict and one set of reasons.
type group struct {
	verdict chunkquality.Verdict
	reasons []chunkquality.Reason
	ids     []int
}

// Run implements processing.Phase. It is idempotent: every chunk's verdict is
// overwritten in one transaction, and chunks now rejected lose their
// embedding so a stricter rerun also takes them out of search.
func (p *Phase) Run(ctx context.Context, v *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	rows, err := p.client.Chunk.Query().
		Where(chunk.HasVersionWith(objectversion.ID(v.ID))).
		Order(ent.Asc(chunk.FieldPosition)).
		Select(chunk.FieldID, chunk.FieldContent, chunk.FieldHeadings).
		All(ctx)
	if err != nil {
		return processing.PhaseOutcome{}, fmt.Errorf("load chunks to assess: %w", err)
	}
	inputs := make([]Input, len(rows))
	for i, r := range rows {
		inputs[i] = Input{Text: r.Content, Headings: r.Headings}
	}
	assessed := Assess(p.cfg, inputs)

	groups := map[string]*group{}
	counts := map[chunkquality.Verdict]int{}
	for i, a := range assessed {
		key, err := json.Marshal(a)
		if err != nil {
			return processing.PhaseOutcome{}, fmt.Errorf("encode assessment: %w", err)
		}
		g := groups[string(key)]
		if g == nil {
			g = &group{verdict: a.Verdict, reasons: a.Reasons}
			groups[string(key)] = g
		}
		g.ids = append(g.ids, rows[i].ID)
		counts[a.Verdict]++
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic statement order

	bucketID, err := v.QueryObject().QueryBucket().OnlyID(ctx)
	if err != nil {
		return processing.PhaseOutcome{}, fmt.Errorf("load bucket of version: %w", err)
	}
	if err := p.write(ctx, v.ID, bucketID, keys, groups); err != nil {
		return processing.PhaseOutcome{}, err
	}
	slog.Info("chunk quality", "versionId", v.ID, "accepted", counts[chunkquality.Accepted],
		"flagged", counts[chunkquality.Flagged], "rejected", counts[chunkquality.Rejected])
	return processing.PhaseOutcome{}, nil
}

func (p *Phase) write(ctx context.Context, versionID uuid.UUID, bucketID int, keys []string, groups map[string]*group) (err error) {
	tx, err := p.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin quality write: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	// New verdicts may make chunks unsearchable: the version leaves the
	// lexical index until the indexing phase counts it again.
	if err = textindex.Unindex(ctx, tx, bucketID, []uuid.UUID{versionID}); err != nil {
		return err
	}
	for _, k := range keys {
		g := groups[k]
		for start := 0; start < len(g.ids); start += updateBatch {
			ids := g.ids[start:min(start+updateBatch, len(g.ids))]
			u := tx.Chunk.Update().Where(chunk.IDIn(ids...)).
				SetQuality(chunk.Quality(g.verdict)).SetQualityReasons(g.reasons)
			if g.verdict == chunkquality.Rejected {
				u = u.ClearEmbedding()
			}
			if err = u.Exec(ctx); err != nil {
				return fmt.Errorf("store chunk quality: %w", err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit chunk quality: %w", err)
	}
	return nil
}

var _ processing.Phase = (*Phase)(nil)
