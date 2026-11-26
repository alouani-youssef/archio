package database_test

import (
	"context"
	"testing"

	"archio/internal/ent"
	"archio/internal/ent/versionprocessing"
	"archio/internal/testutil"
)

func newTestVersion(t *testing.T, client *ent.Client, identifier string) *ent.ObjectVersion {
	t.Helper()
	ctx := context.Background()
	group := client.Group.Create().SetName(testutil.Unique("group")).SaveX(ctx)
	bucket := client.Bucket.Create().SetName(testutil.Unique("bucket")).SetGroup(group).SaveX(ctx)
	object := client.Object.Create().SetIdentifier(identifier).SetBucket(bucket).SaveX(ctx)
	return client.ObjectVersion.Create().
		SetSize(3).SetChecksumSha256("abc").SetContentType("text/plain").
		SetStorageKey(testutil.Unique("key")).SetObject(object).SaveX(ctx)
}

func TestVersionProcessing_OnePerVersion(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()
	v := newTestVersion(t, client, "a")
	client.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseDeduplication).ExecX(ctx)
	err := client.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseDeduplication).Exec(ctx)
	if !ent.IsConstraintError(err) {
		t.Fatalf("second row err = %v, want constraint error", err)
	}
}

func TestVersionProcessing_Defaults(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()
	v := newTestVersion(t, client, "a")
	row := client.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseDeduplication).SaveX(ctx)
	if row.Status != versionprocessing.StatusPending || row.Attempts != 0 || row.SkipReason != nil {
		t.Fatalf("defaults = status %s attempts %d skip %v", row.Status, row.Attempts, row.SkipReason)
	}
}

func TestVersionProcessing_DuplicateOfSetNullOnDelete(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()
	a := newTestVersion(t, client, "a")
	b := newTestVersion(t, client, "b")
	bRow := client.VersionProcessing.Create().SetVersion(b).SetPhase(versionprocessing.PhaseDeduplication).
		SetStatus(versionprocessing.StatusCompleted).SaveX(ctx)
	aRow := client.VersionProcessing.Create().SetVersion(a).SetPhase(versionprocessing.PhaseDeduplication).
		SetStatus(versionprocessing.StatusSkipped).SetSkipReason(versionprocessing.SkipReasonDuplicate).
		SetDuplicateOf(b).SaveX(ctx)

	client.VersionProcessing.DeleteOne(bRow).ExecX(ctx)
	b.QueryObject().OnlyX(ctx).Update().ClearCurrentVersion().ExecX(ctx)
	client.ObjectVersion.DeleteOne(b).ExecX(ctx)

	if aRow.QueryDuplicateOf().ExistX(ctx) {
		t.Fatal("duplicate_of should be cleared when the original is deleted")
	}
}
