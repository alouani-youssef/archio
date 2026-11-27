package testutil

import (
	"context"
	"testing"
	"time"

	"archio/internal/ent"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
)

// Fixture creates versions in one bucket.
type Fixture struct {
	Client *ent.Client
	Bucket *ent.Bucket
}

// NewFixture opens the test database and creates a group with one bucket.
func NewFixture(t *testing.T) *Fixture {
	t.Helper()
	client := OpenDB(t)
	ctx := context.Background()
	group := client.Group.Create().SetName(Unique("grp")).SaveX(ctx)
	bucket := client.Bucket.Create().SetName(Unique("bkt")).SetGroup(group).SaveX(ctx)
	return &Fixture{Client: client, Bucket: bucket}
}

// Version creates a new object in b with one version of the given content.
func (f *Fixture) Version(t *testing.T, b *ent.Bucket, checksum string, size int64) *ent.ObjectVersion {
	t.Helper()
	ctx := context.Background()
	o := f.Client.Object.Create().SetIdentifier(Unique("obj")).SetBucket(b).SaveX(ctx)
	return f.Client.ObjectVersion.Create().SetObject(o).SetSize(size).SetChecksumSha256(checksum).
		SetContentType("text/plain").SetStorageKey(Unique("key")).SaveX(ctx)
}

// OtherBucket creates a bucket in a new group.
func (f *Fixture) OtherBucket(t *testing.T) *ent.Bucket {
	t.Helper()
	ctx := context.Background()
	group := f.Client.Group.Create().SetName(Unique("grp")).SaveX(ctx)
	return f.Client.Bucket.Create().SetName(Unique("bkt")).SetGroup(group).SaveX(ctx)
}

// WithRow creates the processing row for v with status and attempts.
func (f *Fixture) WithRow(t *testing.T, v *ent.ObjectVersion, status versionprocessing.Status, attempts int, lease *time.Time) {
	t.Helper()
	f.WithRowPhase(t, v, versionprocessing.PhaseDeduplication, status, attempts, lease)
}

// WithRowPhase is WithRow for a row sitting in the given phase.
func (f *Fixture) WithRowPhase(t *testing.T, v *ent.ObjectVersion, phase versionprocessing.Phase, status versionprocessing.Status, attempts int, lease *time.Time) {
	t.Helper()
	f.Client.VersionProcessing.Create().SetVersion(v).SetPhase(phase).
		SetStatus(status).SetAttempts(attempts).SetNillableLeaseUntil(lease).ExecX(context.Background())
}

// Row loads the processing row of v, including its duplicate_of edge.
func (f *Fixture) Row(t *testing.T, v *ent.ObjectVersion) *ent.VersionProcessing {
	t.Helper()
	row, err := f.Client.VersionProcessing.Query().
		Where(versionprocessing.HasVersionWith(objectversion.ID(v.ID))).WithDuplicateOf().Only(context.Background())
	if err != nil {
		t.Fatalf("load processing row: %v", err)
	}
	return row
}

// Event returns the created event for v in the fixture's bucket.
func (f *Fixture) Event(v *ent.ObjectVersion) events.ObjectVersionCreatedEvent {
	return events.ObjectVersionCreatedEvent{VersionID: v.ID, BucketID: f.Bucket.ID, Size: v.Size, ChecksumSHA256: v.ChecksumSha256}
}
