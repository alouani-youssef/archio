package objects

import (
	"context"
	"testing"

	"archio/internal/embeddings"
	"archio/internal/ent/chunk"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/processing/indexing"
	"archio/internal/textindex"
	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
)

// indexVersion gives the version searchable chunks and runs the indexing phase on it.
func indexVersion(t *testing.T, e *env, versionID string, texts ...string) {
	t.Helper()
	ctx := context.Background()
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	vid := uuid.MustParse(versionID)
	for i, s := range texts {
		e.client.Chunk.Create().SetVersionID(vid).SetPosition(i).SetContent(s).
			SetQuality(chunk.QualityAccepted).SetEmbedding(&vec).ExecX(ctx)
	}
	v := e.client.ObjectVersion.GetX(ctx, vid)
	if _, err := indexing.New(e.client).Run(ctx, v, events.ObjectVersionCreatedEvent{VersionID: v.ID}); err != nil {
		t.Fatal(err)
	}
}

func bucketStats(t *testing.T, e *env) textindex.Stats {
	t.Helper()
	ctx := context.Background()
	s, err := textindex.LoadStats(ctx, e.client, e.bkt.ID, []string{"meeting", "agenda", "notes"})
	if err != nil {
		t.Fatal(err)
	}
	if err := textindex.Verify(ctx, e.client, e.bkt.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return s
}

func TestDelete_SubtractsCounts(t *testing.T) {
	e := setup(t)
	keep := mustPut(t, e, "keep", "one", "")
	gone := mustPut(t, e, "gone", "two", "")
	indexVersion(t, e, keep.VersionID, "meeting notes")
	indexVersion(t, e, gone.VersionID, "meeting agenda", "agenda")
	if s := bucketStats(t, e); s.Chunks != 3 || s.DF["meeting"] != 2 {
		t.Fatalf("before delete: %+v", s)
	}
	if rec := e.request(e.a, "DELETE", objectURL(e.bkt.Name, "gone"), nil, nil); rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	s := bucketStats(t, e)
	if s.Chunks != 1 || s.Terms != 2 || s.DF["meeting"] != 1 || s.DF["notes"] != 1 || s.DF["agenda"] != 0 {
		t.Fatalf("after delete: %+v, want only keep's counts", s)
	}
}

func TestDelete_RequeuedDuplicateReindexed(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	orig := mustPut(t, e, "orig", "same", "")
	dup := mustPut(t, e, "dup", "same", "")
	indexVersion(t, e, orig.VersionID, "meeting agenda")
	markDuplicate(t, e, dup.VersionID, orig.VersionID)

	if rec := e.request(e.a, "DELETE", objectURL(e.bkt.Name, "orig"), nil, nil); rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if s := bucketStats(t, e); s.Chunks != 0 || len(s.DF) != 0 {
		t.Fatalf("after deleting the original: %+v, want empty", s)
	}
	if row := e.client.VersionProcessing.Query().Where(versionprocessing.HasVersionWith(objectversion.ID(uuid.MustParse(dup.VersionID)))).OnlyX(ctx); row.Status != versionprocessing.StatusPending {
		t.Fatalf("duplicate row %s, want requeued (pending)", row.Status)
	}
	// The requeued duplicate is processed from scratch and indexed on its own.
	indexVersion(t, e, dup.VersionID, "meeting agenda")
	if s := bucketStats(t, e); s.Chunks != 1 || s.DF["meeting"] != 1 || s.DF["agenda"] != 1 {
		t.Fatalf("after reindexing the duplicate: %+v, want counted once", s)
	}
}
