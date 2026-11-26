package worker

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"github.com/google/uuid"
)

func TestPipeline_EnumMatchesPhases(t *testing.T) {
	for _, p := range events.Phases {
		if err := versionprocessing.PhaseValidator(versionprocessing.Phase(p)); err != nil {
			t.Errorf("events phase %q is not a version_processing phase: %v", p, err)
		}
	}
}

func TestPipeline_MissingVersionIsDone(t *testing.T) {
	f := newFixture(t)
	phase := &fakePhase{}
	res, err := f.pipeline(phase).Handle(context.Background(), events.Message{Phase: events.PhaseDeduplication, Attempt: 1, Event: events.ObjectVersionCreatedEvent{VersionID: uuid.New()}})
	if err != nil || res != (events.Result{}) || phase.calls.Load() != 0 {
		t.Fatalf("res %+v err %v calls %d", res, err, phase.calls.Load())
	}
}

func TestPipeline_CreatesMissingRow(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	if _, err := f.pipeline(&fakePhase{}).Handle(context.Background(), f.msg(v, 1, false)); err != nil {
		t.Fatal(err)
	}
	row := f.row(t, v)
	if row.Status != versionprocessing.StatusCompleted || row.StartedAt == nil || row.FinishedAt == nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_SuccessOnLastPhaseCompletes(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	f.withRow(t, v, versionprocessing.StatusPending, 0, nil)
	res, err := f.pipeline(&fakePhase{}).Handle(context.Background(), f.msg(v, 1, false))
	if err != nil || res != (events.Result{}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.row(t, v)
	if row.Status != versionprocessing.StatusCompleted || row.Attempts != 1 || row.LastError != nil || row.LeaseUntil != nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_SkipRecordsReasonAndDuplicate(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	original := f.version(t, f.bucket, "c", 1)
	reason := versionprocessing.SkipReasonDuplicate
	phase := &fakePhase{outcome: PhaseOutcome{Skip: &reason, DuplicateOf: &original.ID}}
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, false))
	if err != nil || res != (events.Result{}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.row(t, v)
	if row.Status != versionprocessing.StatusSkipped || row.SkipReason == nil || *row.SkipReason != reason ||
		row.Edges.DuplicateOf == nil || row.Edges.DuplicateOf.ID != original.ID || row.FinishedAt == nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_SkipWithoutReasonIsRejected(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	other := uuid.New()
	_, err := f.pipeline(&fakePhase{outcome: PhaseOutcome{DuplicateOf: &other}}).Handle(context.Background(), f.msg(v, 1, false))
	if err == nil {
		t.Fatal("duplicate_of without a skip reason must be rejected")
	}
}

func TestPipeline_TerminalRowNotRerun(t *testing.T) {
	for _, status := range []versionprocessing.Status{versionprocessing.StatusCompleted, versionprocessing.StatusSkipped} {
		f := newFixture(t)
		v := f.version(t, f.bucket, "c", 1)
		f.withRow(t, v, status, 1, nil)
		phase := &fakePhase{}
		res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, true))
		if err != nil || res != (events.Result{}) || phase.calls.Load() != 0 {
			t.Fatalf("%s: res %+v err %v calls %d", status, res, err, phase.calls.Load())
		}
	}
}

func TestPipeline_ErrorMarksRetrying(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	f.withRow(t, v, versionprocessing.StatusPending, 0, nil)
	res, err := f.pipeline(&fakePhase{err: errors.New("boom")}).Handle(context.Background(), f.msg(v, 1, false))
	if err == nil || res.Attempt != 1 {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.row(t, v)
	if row.Status != versionprocessing.StatusRetrying || row.LastError == nil || *row.LastError != "boom" || row.Attempts != 1 || row.FinishedAt != nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_ErrorOnLastAttemptMarksFailed(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	f.withRow(t, v, versionprocessing.StatusRetrying, 2, nil)
	res, err := f.pipeline(&fakePhase{err: errors.New("boom")}).Handle(context.Background(), f.msg(v, 3, false))
	if err == nil || res.Attempt != 3 {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.row(t, v)
	if row.Status != versionprocessing.StatusFailed || row.FinishedAt == nil || row.Attempts != 3 {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_LastErrorTruncated(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	_, _ = f.pipeline(&fakePhase{err: errors.New(strings.Repeat("x", 10000))}).Handle(context.Background(), f.msg(v, 1, false))
	if row := f.row(t, v); row.LastError == nil || len(*row.LastError) != 4096 {
		t.Fatalf("last_error length = %v", row.LastError)
	}
}

func TestPipeline_ReplayRestartsFailedPhase(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	f.withRow(t, v, versionprocessing.StatusFailed, 3, nil)
	phase := &fakePhase{err: errors.New("still broken")}
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 3, false))
	if err == nil || res.Attempt != 1 || phase.calls.Load() != 1 {
		t.Fatalf("res %+v err %v calls %d", res, err, phase.calls.Load())
	}
	if row := f.row(t, v); row.Status != versionprocessing.StatusRetrying || row.Attempts != 1 || row.FinishedAt != nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_StaleAttemptIsDropped(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	f.withRow(t, v, versionprocessing.StatusRetrying, 2, nil)
	phase := &fakePhase{}
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, true))
	if err != nil || res != (events.Result{}) || phase.calls.Load() != 0 {
		t.Fatalf("res %+v err %v calls %d", res, err, phase.calls.Load())
	}
}

func TestPipeline_ActiveLeaseRedeliveredIsDelayed(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	lease := testNow.Add(30 * time.Second)
	f.withRow(t, v, versionprocessing.StatusRunning, 1, &lease)
	phase := &fakePhase{}
	p := f.pipeline(phase)
	if res, err := p.Handle(context.Background(), f.msg(v, 1, true)); err != nil || res != (events.Result{Delay: true}) {
		t.Fatalf("redelivered: res %+v err %v", res, err)
	}
	if res, err := p.Handle(context.Background(), f.msg(v, 1, false)); err != nil || res != (events.Result{}) {
		t.Fatalf("duplicate: res %+v err %v", res, err)
	}
	if phase.calls.Load() != 0 {
		t.Fatalf("phase ran %d times while leased", phase.calls.Load())
	}
}

func TestPipeline_ExpiredLeaseReruns(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	lease := testNow.Add(-time.Second)
	f.withRow(t, v, versionprocessing.StatusRunning, 1, &lease)
	phase := &fakePhase{}
	if _, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, true)); err != nil || phase.calls.Load() != 1 {
		t.Fatalf("err %v calls %d", err, phase.calls.Load())
	}
	if row := f.row(t, v); row.Status != versionprocessing.StatusCompleted {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_ConcurrentRowCreation(t *testing.T) {
	f := newFixture(t)
	v := f.version(t, f.bucket, "c", 1)
	p := f.pipeline(&fakePhase{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = p.Handle(context.Background(), f.msg(v, 1, false))
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent handle: %v", err)
		}
	}
	f.row(t, v) // exactly one row, or Only fails
}
