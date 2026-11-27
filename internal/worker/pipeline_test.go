package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"archio/internal/ent"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/testutil"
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
	v := f.Version(t, f.Bucket, "c", 1)
	if _, err := f.pipeline(&fakePhase{}).Handle(context.Background(), f.msg(v, 1, false)); err != nil {
		t.Fatal(err)
	}
	// Deduplication is not the last phase: success hands the row to conversion.
	row := f.Row(t, v)
	if row.Phase != versionprocessing.PhaseConversion || row.Status != versionprocessing.StatusPending || row.StartedAt == nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_SuccessOnLastPhaseCompletes(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRowPhase(t, v, versionprocessing.PhaseIndexing, versionprocessing.StatusPending, 0, nil)
	m := f.msg(v, 1, false)
	m.Phase = events.PhaseIndexing
	res, err := f.pipeline(&fakePhase{}).Handle(context.Background(), m)
	if err != nil || res != (events.Result{}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.Row(t, v)
	if row.Status != versionprocessing.StatusCompleted || row.Attempts != 1 || row.LastError != nil || row.LeaseUntil != nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_SkipRecordsReasonAndDuplicate(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	original := f.Version(t, f.Bucket, "c", 1)
	reason := versionprocessing.SkipReasonDuplicate
	phase := &fakePhase{outcome: processing.PhaseOutcome{Skip: &reason, DuplicateOf: &original.ID}}
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, false))
	if err != nil || res != (events.Result{}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.Row(t, v)
	if row.Status != versionprocessing.StatusSkipped || row.SkipReason == nil || *row.SkipReason != reason ||
		row.Edges.DuplicateOf == nil || row.Edges.DuplicateOf.ID != original.ID || row.FinishedAt == nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_SkipWithoutReasonIsRejected(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	other := uuid.New()
	_, err := f.pipeline(&fakePhase{outcome: processing.PhaseOutcome{DuplicateOf: &other}}).Handle(context.Background(), f.msg(v, 1, false))
	if err == nil {
		t.Fatal("duplicate_of without a skip reason must be rejected")
	}
}

func TestPipeline_TerminalRowNotRerun(t *testing.T) {
	for _, status := range []versionprocessing.Status{versionprocessing.StatusCompleted, versionprocessing.StatusSkipped} {
		f := newFixture(t)
		v := f.Version(t, f.Bucket, "c", 1)
		f.WithRow(t, v, status, 1, nil)
		phase := &fakePhase{}
		res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, true))
		if err != nil || res != (events.Result{}) || phase.calls.Load() != 0 {
			t.Fatalf("%s: res %+v err %v calls %d", status, res, err, phase.calls.Load())
		}
	}
}

func TestPipeline_ErrorMarksRetrying(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusPending, 0, nil)
	res, err := f.pipeline(&fakePhase{err: errors.New("boom")}).Handle(context.Background(), f.msg(v, 1, false))
	if err == nil || res.Attempt != 1 {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.Row(t, v)
	if row.Status != versionprocessing.StatusRetrying || row.LastError == nil || *row.LastError != "boom" || row.Attempts != 1 || row.FinishedAt != nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_ErrorOnLastAttemptMarksFailed(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusRetrying, 2, nil)
	res, err := f.pipeline(&fakePhase{err: errors.New("boom")}).Handle(context.Background(), f.msg(v, 3, false))
	if err == nil || res.Attempt != 3 {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.Row(t, v)
	if row.Status != versionprocessing.StatusFailed || row.FinishedAt == nil || row.Attempts != 3 {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_LastErrorTruncated(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	_, _ = f.pipeline(&fakePhase{err: errors.New(strings.Repeat("x", 10000))}).Handle(context.Background(), f.msg(v, 1, false))
	if row := f.Row(t, v); row.LastError == nil || len(*row.LastError) != 4096 {
		t.Fatalf("last_error length = %v", row.LastError)
	}
}

func TestPipeline_ReplayRestartsFailedPhase(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusFailed, 3, nil)
	phase := &fakePhase{err: errors.New("still broken")}
	m := f.msg(v, 3, false)
	m.Replayed = true
	res, err := f.pipeline(phase).Handle(context.Background(), m)
	if err == nil || res.Attempt != 1 || phase.calls.Load() != 1 {
		t.Fatalf("res %+v err %v calls %d", res, err, phase.calls.Load())
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusRetrying || row.Attempts != 1 || row.FinishedAt != nil {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_StaleAttemptIsDropped(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusRetrying, 2, nil)
	phase := &fakePhase{}
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, true))
	if err != nil || res != (events.Result{}) || phase.calls.Load() != 0 {
		t.Fatalf("res %+v err %v calls %d", res, err, phase.calls.Load())
	}
}

func TestPipeline_ActiveLeaseRedeliveredIsDelayed(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	lease := testNow.Add(30 * time.Second)
	f.WithRow(t, v, versionprocessing.StatusRunning, 1, &lease)
	phase := &fakePhase{}
	p := f.pipeline(phase)
	if res, err := p.Handle(context.Background(), f.msg(v, 1, true)); err != nil || res != (events.Result{Delay: true}) {
		t.Fatalf("redelivered: res %+v err %v", res, err)
	}
	// The delayed copy comes back as a fresh delivery: it must not be acked away
	// while the lease is still active, or a crashed run is never recovered.
	if res, err := p.Handle(context.Background(), f.msg(v, 1, false)); err != nil || res != (events.Result{Delay: true}) {
		t.Fatalf("delayed copy: res %+v err %v", res, err)
	}
	if phase.calls.Load() != 0 {
		t.Fatalf("phase ran %d times while leased", phase.calls.Load())
	}
}

func TestPipeline_ExpiredLeaseReruns(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	lease := testNow.Add(-time.Second)
	f.WithRowPhase(t, v, versionprocessing.PhaseIndexing, versionprocessing.StatusRunning, 1, &lease)
	phase := &fakePhase{}
	m := f.msg(v, 1, true)
	m.Phase = events.PhaseIndexing
	if _, err := f.pipeline(phase).Handle(context.Background(), m); err != nil || phase.calls.Load() != 1 {
		t.Fatalf("err %v calls %d", err, phase.calls.Load())
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusCompleted {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_ConcurrentRowCreation(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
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
	f.Row(t, v) // exactly one row, or Only fails
}

func TestPipeline_FailedRowWithoutReplayIsDone(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusFailed, 3, nil)
	phase := &fakePhase{}
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 3, false))
	if err != nil || res != (events.Result{}) || phase.calls.Load() != 0 {
		t.Fatalf("res %+v err %v calls %d", res, err, phase.calls.Load())
	}
}

func TestPipeline_StaleSameAttemptRetryIsDropped(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusRetrying, 2, nil)
	phase := &fakePhase{}
	p := f.pipeline(phase)
	// A second copy of attempt 2 (fresh delivery) after attempt 2 already failed: drop it.
	if res, err := p.Handle(context.Background(), f.msg(v, 2, false)); err != nil || res != (events.Result{}) || phase.calls.Load() != 0 {
		t.Fatalf("fresh copy: res %+v err %v calls %d", res, err, phase.calls.Load())
	}
	// A redelivery of attempt 2 may be the only copy (its retry publish failed): run it.
	if _, err := p.Handle(context.Background(), f.msg(v, 2, true)); err != nil || phase.calls.Load() != 1 {
		t.Fatalf("redelivery: err %v calls %d", err, phase.calls.Load())
	}
}

// blockingPhase waits until its context is done, then fails with the context error.
type blockingPhase struct{}

func (blockingPhase) Run(ctx context.Context, _ *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	<-ctx.Done()
	return processing.PhaseOutcome{}, ctx.Err()
}

func TestPipeline_TimeoutIsRecorded(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res, err := f.pipeline(blockingPhase{}).Handle(ctx, f.msg(v, 1, false))
	if err == nil || res.Attempt != 1 {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.Row(t, v)
	if row.Status != versionprocessing.StatusRetrying || row.LastError == nil || row.LeaseUntil != nil {
		t.Fatalf("row = %+v, want retrying with last_error", row)
	}
}

// takeoverPhase simulates another delivery claiming the row while it runs.
type takeoverPhase struct {
	client *ent.Client
	rowOf  func() *ent.VersionProcessing
}

func (p takeoverPhase) Run(ctx context.Context, _ *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	row := p.rowOf()
	p.client.VersionProcessing.UpdateOneID(row.ID).SetAttempts(row.Attempts + 1).SetLeaseUntil(testNow.Add(time.Hour)).ExecX(ctx)
	return processing.PhaseOutcome{}, nil
}

func TestPipeline_RecordSkippedWhenRowTakenOver(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	phase := takeoverPhase{client: f.Client, rowOf: func() *ent.VersionProcessing { return f.Row(t, v) }}
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, false))
	if err != nil || res != (events.Result{}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusRunning || row.Attempts != 2 {
		t.Fatalf("row = %+v, want the other delivery's running claim untouched", row)
	}
}

func TestPipeline_ShutdownReleasesRow(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusRetrying, 1, nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	time.AfterFunc(100*time.Millisecond, func() { cancel(events.ErrShutdown) })
	_, err := f.pipeline(blockingPhase{}).Handle(ctx, f.msg(v, 2, false))
	if !errors.Is(err, events.ErrShutdown) {
		t.Fatalf("err = %v, want ErrShutdown", err)
	}
	row := f.Row(t, v)
	if row.Status != versionprocessing.StatusRetrying || row.Attempts != 1 || row.LeaseUntil != nil {
		t.Fatalf("row = %+v, want retrying, attempts 1, no lease", row)
	}
}

func TestPipeline_ShutdownAfterTakeoverIsDone(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	ctx, cancel := context.WithCancelCause(context.Background())
	phase := phaseFunc(func(ctx context.Context) (processing.PhaseOutcome, error) {
		row := f.Row(t, v)
		f.Client.VersionProcessing.UpdateOneID(row.ID).SetAttempts(row.Attempts + 1).SetLeaseUntil(testNow.Add(time.Hour)).ExecX(context.Background())
		cancel(events.ErrShutdown)
		return processing.PhaseOutcome{}, context.Cause(ctx)
	})
	res, err := f.pipeline(phase).Handle(ctx, f.msg(v, 1, false))
	if err != nil || res != (events.Result{}) {
		t.Fatalf("res %+v err %v, want done", res, err)
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusRunning || row.Attempts != 2 {
		t.Fatalf("row = %+v, want the other delivery's claim untouched", row)
	}
}

func TestPipeline_ShutdownBeforeClaimRequeues(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusPending, 0, nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(events.ErrShutdown)
	phase := &fakePhase{}
	_, err := f.pipeline(phase).Handle(ctx, f.msg(v, 1, false))
	if !errors.Is(err, events.ErrShutdown) || phase.calls.Load() != 0 {
		t.Fatalf("err = %v calls %d, want ErrShutdown and no run", err, phase.calls.Load())
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusPending || row.Attempts != 0 {
		t.Fatalf("row = %+v, want untouched", row)
	}
}

func TestPipeline_PhaseLeaseOverride(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	var lease *time.Time
	phase := phaseFunc(func(context.Context) (processing.PhaseOutcome, error) {
		lease = f.Row(t, v).LeaseUntil
		return processing.PhaseOutcome{}, nil
	})
	p := f.pipeline(phase)
	p.opts.PhaseLeases = map[events.Phase]time.Duration{events.PhaseDeduplication: 2 * time.Hour}
	if _, err := p.Handle(context.Background(), f.msg(v, 1, false)); err != nil {
		t.Fatal(err)
	}
	if lease == nil || !lease.Equal(testNow.Add(2*time.Hour)) {
		t.Fatalf("lease = %v, want %v", lease, testNow.Add(2*time.Hour))
	}
}

func TestPipeline_UnavailableReleasesWithoutSpendingAttempt(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusRetrying, 1, nil)
	phase := &fakePhase{err: fmt.Errorf("convert: docling down: %w", processing.ErrUnavailable)}
	p := f.pipeline(phase)
	// Repeats while the dependency is down; the attempts never run out.
	for i := 0; i < 5; i++ {
		res, err := p.Handle(context.Background(), f.msg(v, 2, false))
		if err != nil || res != (events.Result{Delay: true, Attempt: 2}) {
			t.Fatalf("run %d: res %+v err %v, want Delay and no error", i, res, err)
		}
		row := f.Row(t, v)
		if row.Status != versionprocessing.StatusRetrying || row.Attempts != 1 || row.LeaseUntil != nil ||
			row.LastError == nil || !strings.Contains(*row.LastError, "docling down") || row.FinishedAt != nil {
			t.Fatalf("run %d: row = %+v, want retrying, attempts 1, no lease, last_error set", i, row)
		}
	}
	if phase.calls.Load() != 5 {
		t.Fatalf("calls = %d, want 5", phase.calls.Load())
	}
}

func TestPipeline_UnavailableOnLastAttemptDoesNotFail(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusRetrying, 2, nil)
	res, err := f.pipeline(&fakePhase{err: processing.ErrUnavailable}).Handle(context.Background(), f.msg(v, 3, false))
	if err != nil || res != (events.Result{Delay: true, Attempt: 3}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusRetrying || row.Attempts != 2 {
		t.Fatalf("row = %+v, want retrying with attempts 2", row)
	}
}

// attemptRecorder fails with errs[i] on call i (nil past the end) and
// records the row's attempts seen during each call.
type attemptRecorder struct {
	f        *fixture
	t        *testing.T
	v        *ent.ObjectVersion
	errs     []error
	attempts []int
}

func (r *attemptRecorder) Run(context.Context, *ent.ObjectVersion, events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	i := len(r.attempts)
	r.attempts = append(r.attempts, r.f.Row(r.t, r.v).Attempts)
	if i < len(r.errs) {
		return processing.PhaseOutcome{}, r.errs[i]
	}
	return processing.PhaseOutcome{}, nil
}

func TestPipeline_UnavailableDelayedCopyRunsAtSameAttempt(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusRetrying, 1, nil)
	phase := &attemptRecorder{f: f, t: t, v: v, errs: []error{processing.ErrUnavailable}}
	p := f.pipeline(phase)
	res, err := p.Handle(context.Background(), f.msg(v, 2, false))
	if err != nil || res != (events.Result{Delay: true, Attempt: 2}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusRetrying || row.Attempts != 1 {
		t.Fatalf("row = %+v, want retrying attempts 1", row)
	}
	// The delayed copy is a fresh message carrying Result.Attempt.
	if _, err := p.Handle(context.Background(), f.msg(v, 2, false)); err != nil {
		t.Fatal(err)
	}
	if len(phase.attempts) != 2 || phase.attempts[1] != 2 {
		t.Fatalf("attempts seen = %v, want the copy to run at attempt 2", phase.attempts)
	}
}

func TestPipeline_UnavailableKeepsReplay(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusFailed, 4, nil)
	phase := &attemptRecorder{f: f, t: t, v: v, errs: []error{processing.ErrUnavailable}}
	p := f.pipeline(phase)
	m := f.msg(v, 4, false)
	m.Replayed = true
	res, err := p.Handle(context.Background(), m)
	if err != nil || res != (events.Result{Delay: true, Attempt: 1}) {
		t.Fatalf("res %+v err %v, want Delay at attempt 1", res, err)
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusRetrying || row.Attempts != 0 || row.LeaseUntil != nil || row.LastError == nil {
		t.Fatalf("row = %+v, want retrying attempts 0", row)
	}
	// The delayed copy has no x-death (not replayed) and attempt 1: it must run.
	if _, err := p.Handle(context.Background(), f.msg(v, 1, false)); err != nil {
		t.Fatal(err)
	}
	if len(phase.attempts) != 2 || phase.attempts[1] != 1 {
		t.Fatalf("attempts seen = %v, want the copy to run at attempt 1", phase.attempts)
	}
}

func TestPipeline_ShutdownRestoresReplayedFailedRow(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusFailed, 4, nil)
	finished := testNow.Add(-time.Hour)
	f.Client.VersionProcessing.UpdateOneID(f.Row(t, v).ID).SetFinishedAt(finished).ExecX(context.Background())
	ctx, cancel := context.WithCancelCause(context.Background())
	time.AfterFunc(100*time.Millisecond, func() { cancel(events.ErrShutdown) })
	m := f.msg(v, 4, false)
	m.Replayed = true
	if _, err := f.pipeline(blockingPhase{}).Handle(ctx, m); !errors.Is(err, events.ErrShutdown) {
		t.Fatalf("err = %v, want ErrShutdown", err)
	}
	row := f.Row(t, v)
	if row.Status != versionprocessing.StatusFailed || row.Attempts != 4 || row.LeaseUntil != nil ||
		row.FinishedAt == nil || !row.FinishedAt.Equal(finished) {
		t.Fatalf("row = %+v, want failed, attempts 4, finished_at restored, no lease", row)
	}
	// The requeued delivery keeps its x-death: the replay restarts at attempt 1.
	phase := &attemptRecorder{f: f, t: t, v: v}
	m.Redelivered = true
	if _, err := f.pipeline(phase).Handle(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(phase.attempts) != 1 || phase.attempts[0] != 1 {
		t.Fatalf("attempts seen = %v, want the replay to restart at attempt 1", phase.attempts)
	}
}

func TestPipeline_UnavailableAfterTakeoverIsDone(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "c", 1)
	phase := phaseFunc(func(ctx context.Context) (processing.PhaseOutcome, error) {
		row := f.Row(t, v)
		f.Client.VersionProcessing.UpdateOneID(row.ID).SetAttempts(row.Attempts + 1).SetLeaseUntil(testNow.Add(time.Hour)).ExecX(context.Background())
		return processing.PhaseOutcome{}, processing.ErrUnavailable
	})
	res, err := f.pipeline(phase).Handle(context.Background(), f.msg(v, 1, false))
	if err != nil || res != (events.Result{}) {
		t.Fatalf("res %+v err %v, want done", res, err)
	}
	if row := f.Row(t, v); row.Status != versionprocessing.StatusRunning || row.Attempts != 2 || row.LastError != nil {
		t.Fatalf("row = %+v, want the other delivery's claim untouched", row)
	}
}

// phaseFunc adapts a function to processing.Phase.
type phaseFunc func(ctx context.Context) (processing.PhaseOutcome, error)

func (f phaseFunc) Run(ctx context.Context, _ *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	return f(ctx)
}

var testNow = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fixture adds pipeline helpers to the shared testutil fixture.
type fixture struct{ *testutil.Fixture }

func newFixture(t *testing.T) *fixture { return &fixture{testutil.NewFixture(t)} }

// fakePhase counts calls and returns a configured outcome.
type fakePhase struct {
	calls   atomic.Int32
	outcome processing.PhaseOutcome
	err     error
}

func (p *fakePhase) Run(context.Context, *ent.ObjectVersion, events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	p.calls.Add(1)
	return p.outcome, p.err
}

func (f *fixture) pipeline(phase processing.Phase) *Pipeline {
	return NewPipeline(f.Client, PipelineOptions{
		Phases:      map[events.Phase]processing.Phase{events.PhaseDeduplication: phase, events.PhaseConversion: phase, events.PhaseEmbedding: phase, events.PhaseIndexing: phase},
		MaxAttempts: 3,
		LeaseTTL:    time.Minute,
		Now:         func() time.Time { return testNow },
		Logger:      quietLogger(),
	})
}

func (f *fixture) msg(v *ent.ObjectVersion, attempt int, redelivered bool) events.Message {
	return events.Message{Phase: events.PhaseDeduplication, Attempt: attempt, Redelivered: redelivered, Event: f.Event(v)}
}
