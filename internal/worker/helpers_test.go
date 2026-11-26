package worker

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"archio/internal/ent"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/testutil"
)

var testNow = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fixture creates versions in one bucket.
type fixture struct {
	client *ent.Client
	bucket *ent.Bucket
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	client := testutil.OpenDB(t)
	ctx := context.Background()
	group := client.Group.Create().SetName(testutil.Unique("grp")).SaveX(ctx)
	bucket := client.Bucket.Create().SetName(testutil.Unique("bkt")).SetGroup(group).SaveX(ctx)
	return &fixture{client: client, bucket: bucket}
}

// version creates a new object in bucket with one version of the given content.
func (f *fixture) version(t *testing.T, bucket *ent.Bucket, checksum string, size int64) *ent.ObjectVersion {
	t.Helper()
	ctx := context.Background()
	o := f.client.Object.Create().SetIdentifier(testutil.Unique("obj")).SetBucket(bucket).SaveX(ctx)
	return f.client.ObjectVersion.Create().SetObject(o).SetSize(size).SetChecksumSha256(checksum).
		SetContentType("text/plain").SetStorageKey(testutil.Unique("key")).SaveX(ctx)
}

func (f *fixture) otherBucket(t *testing.T) *ent.Bucket {
	t.Helper()
	ctx := context.Background()
	group := f.client.Group.Create().SetName(testutil.Unique("grp")).SaveX(ctx)
	return f.client.Bucket.Create().SetName(testutil.Unique("bkt")).SetGroup(group).SaveX(ctx)
}

// withRow creates the processing row for v with status and attempts.
func (f *fixture) withRow(t *testing.T, v *ent.ObjectVersion, status versionprocessing.Status, attempts int, lease *time.Time) {
	t.Helper()
	f.client.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseDeduplication).
		SetStatus(status).SetAttempts(attempts).SetNillableLeaseUntil(lease).ExecX(context.Background())
}

func (f *fixture) row(t *testing.T, v *ent.ObjectVersion) *ent.VersionProcessing {
	t.Helper()
	row, err := f.client.VersionProcessing.Query().
		Where(versionprocessing.HasVersionWith(objectversion.ID(v.ID))).WithDuplicateOf().Only(context.Background())
	if err != nil {
		t.Fatalf("load processing row: %v", err)
	}
	return row
}

func (f *fixture) event(v *ent.ObjectVersion) events.ObjectVersionCreatedEvent {
	return events.ObjectVersionCreatedEvent{VersionID: v.ID, BucketID: f.bucket.ID, Size: v.Size, ChecksumSHA256: v.ChecksumSha256}
}

// fakePhase counts calls and returns a configured outcome.
type fakePhase struct {
	calls   atomic.Int32
	outcome PhaseOutcome
	err     error
}

func (p *fakePhase) Run(context.Context, *ent.ObjectVersion, events.ObjectVersionCreatedEvent) (PhaseOutcome, error) {
	p.calls.Add(1)
	return p.outcome, p.err
}

func (f *fixture) pipeline(phase Phase) *Pipeline {
	return NewPipeline(f.client, PipelineOptions{
		Phases:      map[events.Phase]Phase{events.PhaseDeduplication: phase},
		MaxAttempts: 3,
		LeaseTTL:    time.Minute,
		Now:         func() time.Time { return testNow },
		Logger:      quietLogger(),
	})
}

func (f *fixture) msg(v *ent.ObjectVersion, attempt int, redelivered bool) events.Message {
	return events.Message{Phase: events.PhaseDeduplication, Attempt: attempt, Redelivered: redelivered, Event: f.event(v)}
}
