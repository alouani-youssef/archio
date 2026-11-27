package textindex_test

import (
	"context"
	"math/rand"
	"strings"
	"testing"

	"archio/internal/chunkquality"
	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/objectversion"
	"archio/internal/events"
	"archio/internal/processing/indexing"
	"archio/internal/processing/quality"
	"archio/internal/testutil"
	"archio/internal/textindex"
	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
)

var vocab = strings.Fields(`meeting agenda budget review minutes project deadline invoice contract
client report quarter revenue forecast design sprint release roadmap hiring policy
réunion bilan compte rendu facture devis équipe projet livraison planning`)

// TestLifecycle_RandomSequence drives random uploads, quality reruns,
// indexing reruns and deletes over three buckets and checks after every step
// that the stored counts equal a recount.
func TestLifecycle_RandomSequence(t *testing.T) {
	f := testutil.NewFixture(t)
	ctx := context.Background()
	buckets := []*ent.Bucket{f.Bucket, f.OtherBucket(t), f.OtherBucket(t)}
	rng := rand.New(rand.NewSource(42))
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	type live struct {
		v      *ent.ObjectVersion
		bucket int
	}
	var versions []live
	sentence := func() string {
		n := 3 + rng.Intn(12)
		w := make([]string, n)
		for i := range w {
			w[i] = vocab[rng.Intn(len(vocab))]
		}
		return strings.Join(w, " ")
	}
	ev := func(v *ent.ObjectVersion) events.ObjectVersionCreatedEvent {
		return events.ObjectVersionCreatedEvent{VersionID: v.ID}
	}
	embedSearchable := func(v *ent.ObjectVersion) {
		f.Client.Chunk.Update().Where(chunk.HasVersionWith(objectversion.ID(v.ID)),
			chunk.QualityIn(chunk.QualityAccepted, chunk.QualityFlagged), chunk.EmbeddingIsNil()).
			SetEmbedding(&vec).ExecX(ctx)
	}
	qualityRun := func(v *ent.ObjectVersion) {
		cfg := chunkquality.DefaultConfig()
		cfg.MinChars = 10 + rng.Intn(80)
		if _, err := quality.NewPhase(f.Client, cfg).Run(ctx, v, ev(v)); err != nil {
			t.Fatal(err)
		}
	}
	indexRun := func(v *ent.ObjectVersion) {
		if _, err := indexing.New(f.Client).Run(ctx, v, ev(v)); err != nil {
			t.Fatal(err)
		}
	}

	for step := 0; step < 200; step++ {
		switch op := rng.Intn(10); {
		case op < 4 || len(versions) == 0: // upload through quality, embedding, indexing
			b := rng.Intn(len(buckets))
			v := f.Version(t, buckets[b], testutil.Unique("sum"), 1)
			for i, n := 0, 1+rng.Intn(4); i < n; i++ {
				f.Client.Chunk.Create().SetVersionID(v.ID).SetPosition(i).SetContent(sentence()).ExecX(ctx)
			}
			qualityRun(v)
			embedSearchable(v)
			indexRun(v)
			versions = append(versions, live{v, b})
		case op < 6: // quality rerun with other thresholds, then the rest of the pipeline
			l := versions[rng.Intn(len(versions))]
			qualityRun(l.v)
			if rng.Intn(2) == 0 {
				embedSearchable(l.v)
				indexRun(l.v)
			}
		case op < 8: // indexing redelivered
			indexRun(versions[rng.Intn(len(versions))].v)
		default: // delete: unindex then remove the version, as the objects repository does
			i := rng.Intn(len(versions))
			l := versions[i]
			tx, err := f.Client.Tx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := textindex.Unindex(ctx, tx, buckets[l.bucket].ID, []uuid.UUID{l.v.ID}); err != nil {
				t.Fatal(err)
			}
			tx.ObjectVersion.DeleteOneID(l.v.ID).ExecX(ctx)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			versions = append(versions[:i], versions[i+1:]...)
		}
		for _, b := range buckets {
			if err := textindex.Verify(ctx, f.Client, b.ID); err != nil {
				t.Fatalf("step %d, bucket %d: %v", step, b.ID, err)
			}
		}
	}
}
