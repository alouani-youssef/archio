package dedup

import (
	"context"
	"testing"

	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/testutil"
)

func TestDedup_CompletedSameBucketIsDuplicate(t *testing.T) {
	f := testutil.NewFixture(t)
	original := f.Version(t, f.Bucket, "same", 5)
	f.WithRow(t, original, versionprocessing.StatusCompleted, 1, nil)
	v := f.Version(t, f.Bucket, "same", 5)
	out, err := New(f.Client).Run(context.Background(), v, f.Event(v))
	if err != nil {
		t.Fatal(err)
	}
	if out.Skip == nil || *out.Skip != versionprocessing.SkipReasonDuplicate || out.DuplicateOf == nil || *out.DuplicateOf != original.ID {
		t.Fatalf("outcome = %+v, want duplicate of %s", out, original.ID)
	}
}

func TestDedup_EarliestCompletedWins(t *testing.T) {
	f := testutil.NewFixture(t)
	first := f.Version(t, f.Bucket, "same", 5)
	second := f.Version(t, f.Bucket, "same", 5)
	f.WithRow(t, second, versionprocessing.StatusCompleted, 1, nil)
	f.WithRow(t, first, versionprocessing.StatusCompleted, 1, nil)
	v := f.Version(t, f.Bucket, "same", 5)
	out, err := New(f.Client).Run(context.Background(), v, f.Event(v))
	if err != nil || out.DuplicateOf == nil || *out.DuplicateOf != first.ID {
		t.Fatalf("outcome = %+v err %v, want duplicate of first %s", out, err, first.ID)
	}
}

func TestDedup_NotADuplicate(t *testing.T) {
	cases := map[string]func(t *testing.T, f *testutil.Fixture) events.ObjectVersionCreatedEvent{
		"other bucket": func(t *testing.T, f *testutil.Fixture) events.ObjectVersionCreatedEvent {
			o := f.Version(t, f.OtherBucket(t), "same", 5)
			f.WithRow(t, o, versionprocessing.StatusCompleted, 1, nil)
			return events.ObjectVersionCreatedEvent{}
		},
		"size mismatch": func(t *testing.T, f *testutil.Fixture) events.ObjectVersionCreatedEvent {
			o := f.Version(t, f.Bucket, "same", 6)
			f.WithRow(t, o, versionprocessing.StatusCompleted, 1, nil)
			return events.ObjectVersionCreatedEvent{}
		},
		"checksum mismatch": func(t *testing.T, f *testutil.Fixture) events.ObjectVersionCreatedEvent {
			o := f.Version(t, f.Bucket, "different", 5)
			f.WithRow(t, o, versionprocessing.StatusCompleted, 1, nil)
			return events.ObjectVersionCreatedEvent{}
		},
		"not completed": func(t *testing.T, f *testutil.Fixture) events.ObjectVersionCreatedEvent {
			for _, s := range []versionprocessing.Status{versionprocessing.StatusRunning, versionprocessing.StatusFailed, versionprocessing.StatusPending, versionprocessing.StatusRetrying} {
				o := f.Version(t, f.Bucket, "same", 5)
				f.WithRow(t, o, s, 1, nil)
			}
			o := f.Version(t, f.Bucket, "same", 5)
			reason := versionprocessing.SkipReasonDuplicate
			f.Client.VersionProcessing.Create().SetVersion(o).SetPhase(versionprocessing.PhaseDeduplication).
				SetStatus(versionprocessing.StatusSkipped).SetSkipReason(reason).ExecX(context.Background())
			return events.ObjectVersionCreatedEvent{}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := testutil.NewFixture(t)
			setup(t, f)
			v := f.Version(t, f.Bucket, "same", 5)
			out, err := New(f.Client).Run(context.Background(), v, f.Event(v))
			if err != nil || out != (processing.PhaseOutcome{}) {
				t.Fatalf("outcome = %+v err %v, want not a duplicate", out, err)
			}
		})
	}
}

func TestDedup_SelfIsNotDuplicate(t *testing.T) {
	f := testutil.NewFixture(t)
	v := f.Version(t, f.Bucket, "same", 5)
	f.WithRow(t, v, versionprocessing.StatusCompleted, 1, nil)
	out, err := New(f.Client).Run(context.Background(), v, f.Event(v))
	if err != nil || out != (processing.PhaseOutcome{}) {
		t.Fatalf("outcome = %+v err %v", out, err)
	}
}

func TestDedup_UsesVersionBucketWhenEventHasNone(t *testing.T) {
	f := testutil.NewFixture(t)
	original := f.Version(t, f.Bucket, "same", 5)
	f.WithRow(t, original, versionprocessing.StatusCompleted, 1, nil)
	v := f.Version(t, f.Bucket, "same", 5)
	out, err := New(f.Client).Run(context.Background(), v, events.ObjectVersionCreatedEvent{VersionID: v.ID})
	if err != nil || out.DuplicateOf == nil || *out.DuplicateOf != original.ID {
		t.Fatalf("outcome = %+v err %v", out, err)
	}
}
