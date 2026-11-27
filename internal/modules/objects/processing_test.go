package objects

import (
	"context"
	"testing"

	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"github.com/google/uuid"
)

func TestCreateVersion_CreatesPendingProcessingRow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	v := mustPut(t, e, "k", "one", "")
	row, err := e.client.VersionProcessing.Query().
		Where(versionprocessing.HasVersionWith(objectversion.ID(uuid.MustParse(v.VersionID)))).Only(ctx)
	if err != nil {
		t.Fatalf("processing row: %v", err)
	}
	if row.Phase != versionprocessing.PhaseDeduplication || row.Status != versionprocessing.StatusPending {
		t.Fatalf("row = %s/%s, want deduplication/pending", row.Phase, row.Status)
	}
}

func TestDelete_RemovesProcessingRows(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	v1 := mustPut(t, e, "k", "one", "")
	v2 := mustPut(t, e, "k", "two", "")
	if rec := e.request(e.a, "DELETE", objectURL(e.bkt.Name, "k"), nil, nil); rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	n, err := e.client.VersionProcessing.Query().Where(versionprocessing.HasVersionWith(
		objectversion.IDIn(uuid.MustParse(v1.VersionID), uuid.MustParse(v2.VersionID)))).Count(ctx)
	if err != nil || n != 0 {
		t.Fatalf("processing rows = %d, %v", n, err)
	}
}

func markDuplicate(t *testing.T, e *env, dup, orig string) {
	t.Helper()
	_, err := e.client.VersionProcessing.Update().
		Where(versionprocessing.HasVersionWith(objectversion.ID(uuid.MustParse(dup)))).
		SetPhase(versionprocessing.PhaseDeduplication).SetStatus(versionprocessing.StatusSkipped).
		SetSkipReason(versionprocessing.SkipReasonDuplicate).SetAttempts(2).SetLastError("x").
		SetDuplicateOfID(uuid.MustParse(orig)).Save(context.Background())
	if err != nil {
		t.Fatalf("mark duplicate: %v", err)
	}
}

func TestDelete_RequeuesDuplicates(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	orig := mustPut(t, e, "orig", "same", "")
	c1 := mustPut(t, e, "c1", "same", "")
	c2 := mustPut(t, e, "c2", "same", "")
	_, err := e.client.VersionProcessing.Update().
		Where(versionprocessing.HasVersionWith(objectversion.ID(uuid.MustParse(orig.VersionID)))).
		SetStatus(versionprocessing.StatusCompleted).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	markDuplicate(t, e, c1.VersionID, orig.VersionID)
	markDuplicate(t, e, c2.VersionID, orig.VersionID)
	e.pub.events = nil

	if rec := e.request(e.a, "DELETE", objectURL(e.bkt.Name, "orig"), nil, nil); rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	for _, c := range []versionJSON{c1, c2} {
		row, err := e.client.VersionProcessing.Query().
			Where(versionprocessing.HasVersionWith(objectversion.ID(uuid.MustParse(c.VersionID)))).
			WithDuplicateOf().Only(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if row.Phase != versionprocessing.PhaseDeduplication || row.Status != versionprocessing.StatusPending ||
			row.Edges.DuplicateOf != nil || row.Attempts != 0 || row.SkipReason != nil || row.LastError != nil {
			t.Fatalf("%s row = %+v", c.Key, row)
		}
	}
	got := map[string]int{}
	for _, ev := range e.pub.events {
		p, ok := ev.payload.(events.ObjectVersionCreatedEvent)
		if ev.routingKey != events.ObjectVersionCreated || !ok {
			t.Fatalf("bad event: %+v", ev)
		}
		want := map[string]versionJSON{"c1": c1, "c2": c2}[p.ObjectKey]
		if p.VersionID.String() != want.VersionID || p.BucketID != e.bkt.ID || p.GroupID != e.a.ID ||
			p.ChecksumSHA256 != want.ChecksumSha256 || p.Size != want.Size {
			t.Fatalf("event %+v, want version %+v", p, want)
		}
		got[p.ObjectKey]++
	}
	if len(e.pub.events) != 2 || got["c1"] != 1 || got["c2"] != 1 {
		t.Fatalf("events = %v (%d)", got, len(e.pub.events))
	}
}

func TestDelete_UnrelatedRowsUntouched(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	other := mustPut(t, e, "other", "aaa", "")
	dup := mustPut(t, e, "dup", "aaa", "")
	victim := mustPut(t, e, "victim", "bbb", "")
	_ = victim
	markDuplicate(t, e, dup.VersionID, other.VersionID)
	e.pub.events = nil

	if rec := e.request(e.a, "DELETE", objectURL(e.bkt.Name, "victim"), nil, nil); rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	row, err := e.client.VersionProcessing.Query().
		Where(versionprocessing.HasVersionWith(objectversion.ID(uuid.MustParse(dup.VersionID)))).
		WithDuplicateOf().Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != versionprocessing.StatusSkipped || row.SkipReason == nil || *row.SkipReason != versionprocessing.SkipReasonDuplicate ||
		row.Edges.DuplicateOf == nil {
		t.Fatalf("row changed: %+v", row)
	}
	if len(e.pub.events) != 0 {
		t.Fatalf("published %d events, want 0", len(e.pub.events))
	}
}
