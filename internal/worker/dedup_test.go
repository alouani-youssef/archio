package worker

import (
	"context"
	"testing"

	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
)

func TestDedup_CompletedSameBucketIsDuplicate(t *testing.T) {
	f := newFixture(t)
	original := f.version(t, f.bucket, "same", 5)
	f.withRow(t, original, versionprocessing.StatusCompleted, 1, nil)
	v := f.version(t, f.bucket, "same", 5)
	out, err := NewDeduplication(f.client).Run(context.Background(), v, f.event(v))
	if err != nil {
		t.Fatal(err)
	}
	if out.Skip == nil || *out.Skip != versionprocessing.SkipReasonDuplicate || out.DuplicateOf == nil || *out.DuplicateOf != original.ID {
		t.Fatalf("outcome = %+v, want duplicate of %s", out, original.ID)
	}
}

func TestDedup_EarliestCompletedWins(t *testing.T) {
	f := newFixture(t)
	first := f.version(t, f.bucket, "same", 5)
	second := f.version(t, f.bucket, "same", 5)
	f.withRow(t, second, versionprocessing.StatusCompleted, 1, nil)
	f.withRow(t, first, versionprocessing.StatusCompleted, 1, nil)
	v := f.version(t, f.bucket, "same", 5)
	out, err := NewDeduplication(f.client).Run(context.Background(), v, f.event(v))
	if err != nil || out.DuplicateOf == nil || *out.DuplicateOf != first.ID {
		t.Fatalf("outcome = %+v err %v, want duplicate of first %s", out, err, first.ID)
	}
}

func TestDedup_NotADuplicate(t *testing.T) {
	cases := map[string]func(t *testing.T, f *fixture) events.ObjectVersionCreatedEvent{
		"other bucket": func(t *testing.T, f *fixture) events.ObjectVersionCreatedEvent {
			o := f.version(t, f.otherBucket(t), "same", 5)
			f.withRow(t, o, versionprocessing.StatusCompleted, 1, nil)
			return events.ObjectVersionCreatedEvent{}
		},
		"size mismatch": func(t *testing.T, f *fixture) events.ObjectVersionCreatedEvent {
			o := f.version(t, f.bucket, "same", 6)
			f.withRow(t, o, versionprocessing.StatusCompleted, 1, nil)
			return events.ObjectVersionCreatedEvent{}
		},
		"checksum mismatch": func(t *testing.T, f *fixture) events.ObjectVersionCreatedEvent {
			o := f.version(t, f.bucket, "different", 5)
			f.withRow(t, o, versionprocessing.StatusCompleted, 1, nil)
			return events.ObjectVersionCreatedEvent{}
		},
		"not completed": func(t *testing.T, f *fixture) events.ObjectVersionCreatedEvent {
			for _, s := range []versionprocessing.Status{versionprocessing.StatusRunning, versionprocessing.StatusFailed, versionprocessing.StatusPending, versionprocessing.StatusRetrying} {
				o := f.version(t, f.bucket, "same", 5)
				f.withRow(t, o, s, 1, nil)
			}
			o := f.version(t, f.bucket, "same", 5)
			reason := versionprocessing.SkipReasonDuplicate
			f.client.VersionProcessing.Create().SetVersion(o).SetPhase(versionprocessing.PhaseDeduplication).
				SetStatus(versionprocessing.StatusSkipped).SetSkipReason(reason).ExecX(context.Background())
			return events.ObjectVersionCreatedEvent{}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			setup(t, f)
			v := f.version(t, f.bucket, "same", 5)
			out, err := NewDeduplication(f.client).Run(context.Background(), v, f.event(v))
			if err != nil || out != (PhaseOutcome{}) {
				t.Fatalf("outcome = %+v err %v, want not a duplicate", out, err)
			}
		})
	}
}

func TestDedup_SelfIsNotDuplicate(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "same", 5)
	f.withRow(t, v, versionprocessing.StatusCompleted, 1, nil)
	out, err := NewDeduplication(f.client).Run(context.Background(), v, f.event(v))
	if err != nil || out != (PhaseOutcome{}) {
		t.Fatalf("outcome = %+v err %v", out, err)
	}
}

func TestDedup_UsesVersionBucketWhenEventHasNone(t *testing.T) {
	f := newFixture(t)
	original := f.version(t, f.bucket, "same", 5)
	f.withRow(t, original, versionprocessing.StatusCompleted, 1, nil)
	v := f.version(t, f.bucket, "same", 5)
	out, err := NewDeduplication(f.client).Run(context.Background(), v, events.ObjectVersionCreatedEvent{VersionID: v.ID})
	if err != nil || out.DuplicateOf == nil || *out.DuplicateOf != original.ID {
		t.Fatalf("outcome = %+v err %v", out, err)
	}
}

func TestDefaultPhasesCoverAllPhases(t *testing.T) {
	phases := defaultPhases(nil)
	for _, p := range events.Phases {
		if phases[p] == nil {
			t.Errorf("no implementation for phase %q", p)
		}
	}
}
