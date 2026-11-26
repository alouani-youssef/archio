package objects

import (
	"context"
	"testing"

	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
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
