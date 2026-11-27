package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"archio/internal/ent"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/processing"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
)

const (
	// maxLastErrorBytes bounds the stored last_error.
	maxLastErrorBytes = 4096
	// recordTimeout bounds writing a phase result after the handler context ended.
	recordTimeout = 10 * time.Second
)

// PipelineOptions configures a Pipeline.
type PipelineOptions struct {
	// Phases maps every phase in events.Phases to its implementation.
	Phases map[events.Phase]processing.Phase
	// MaxAttempts is the topology's attempt limit; the last failing attempt marks the row failed.
	MaxAttempts int
	// LeaseTTL is how long a running phase owns the row; pass the handler timeout.
	LeaseTTL time.Duration
	// PhaseLeases overrides LeaseTTL per phase.
	PhaseLeases map[events.Phase]time.Duration
	// Now defaults to time.Now.
	Now func() time.Time
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// Pipeline is the events.Handler that drives a version through its phases,
// using the version_processing row as the source of truth.
type Pipeline struct {
	client *ent.Client
	opts   PipelineOptions
}

// NewPipeline returns a Pipeline over client.
func NewPipeline(client *ent.Client, opts PipelineOptions) *Pipeline {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Pipeline{client: client, opts: opts}
}

// claim is the decision taken under the row lock.
type claim struct {
	run     bool
	attempt int
	result  events.Result
	rowID   int
	lease   time.Time // the lease written by this claim; record only writes while it still holds
	// prevStatus, prevAttempts and prevFinishedAt are the row's state before
	// this claim, restored when shutdown interrupts the phase.
	prevStatus     versionprocessing.Status
	prevAttempts   int
	prevFinishedAt *time.Time
}

// Handle implements events.Handler.
func (p *Pipeline) Handle(ctx context.Context, m events.Message) (events.Result, error) {
	log := p.opts.Logger.With("versionId", m.Event.VersionID, "phase", m.Phase, "attempt", m.Attempt)
	phase, ok := p.opts.Phases[m.Phase]
	if !ok {
		return events.Result{}, fmt.Errorf("no implementation for phase %q", m.Phase)
	}
	version, err := p.client.ObjectVersion.Get(ctx, m.Event.VersionID)
	if ent.IsNotFound(err) {
		log.Info("version no longer exists, skipping")
		return events.Result{}, nil
	}
	if err != nil {
		return events.Result{}, interrupted(ctx, fmt.Errorf("load version: %w", err))
	}

	c, err := p.claim(ctx, version.ID, m)
	if err != nil {
		return events.Result{}, interrupted(ctx, fmt.Errorf("claim processing row: %w", err))
	}
	if !c.run {
		log.Debug("nothing to run", "result", c.result)
		return c.result, nil
	}

	outcome, runErr := phase.Run(ctx, version, m.Event)
	// Record even when the handler deadline has passed, so timeouts are stored.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if runErr != nil && errors.Is(context.Cause(ctx), events.ErrShutdown) {
		// Interrupted, not failed: put the row back exactly as it was. The
		// requeued delivery keeps its headers (x-death included), so it takes
		// the same decision again.
		owned, err := p.restore(recordCtx, c)
		if err != nil {
			return events.Result{}, fmt.Errorf("release processing row: %w (phase interrupted: %w)", err, events.ErrShutdown)
		}
		if !owned {
			log.Warn("row was taken over by another delivery, discarding this interrupted run", "error", runErr)
			return events.Result{}, nil
		}
		log.Info("phase interrupted by shutdown, row released", "error", runErr)
		return events.Result{}, fmt.Errorf("phase interrupted: %w", events.ErrShutdown)
	}
	if errors.Is(runErr, processing.ErrUnavailable) {
		// A dependency is down: the document is not at fault, so hand the row
		// back without spending the attempt and try again after the first
		// retry delay. This repeats for as long as the outage lasts.
		owned, err := p.releaseForRetry(recordCtx, c, runErr)
		if err != nil {
			return events.Result{Attempt: c.attempt}, fmt.Errorf("release processing row: %w (phase failed: %w)", err, runErr)
		}
		if !owned {
			log.Warn("row was taken over by another delivery, discarding this result", "error", runErr)
			return events.Result{}, nil
		}
		log.Warn("dependency unavailable, row released and retry delayed without spending an attempt", "error", runErr)
		// The delayed copy is a new message (no x-death, not redelivered); it
		// carries this claim's attempt, which is above the row's, so it runs
		// at the same attempt (a DLQ replay stays a replay at attempt 1).
		return events.Result{Delay: true, Attempt: c.attempt}, nil
	}
	if runErr == nil {
		runErr = validateOutcome(outcome)
	}
	res, owned, err := p.record(recordCtx, c, m.Phase, outcome, runErr)
	if err != nil {
		return events.Result{Attempt: c.attempt}, fmt.Errorf("record phase result: %w", err)
	}
	if !owned {
		log.Warn("row was taken over by another delivery, discarding this result", "error", runErr)
		return events.Result{}, nil
	}
	if runErr != nil {
		return events.Result{Attempt: c.attempt}, runErr
	}
	return res, nil
}

// claim locks (creating if needed) the row, decides whether this message
// should run the phase, and if so marks the row running under a lease.
func (p *Pipeline) claim(ctx context.Context, versionID uuid.UUID, m events.Message) (c claim, err error) {
	tx, err := p.client.Tx(ctx)
	if err != nil {
		return c, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	row, err := lockRow(ctx, tx, versionID)
	if ent.IsNotFound(err) {
		err = tx.VersionProcessing.Create().
			SetVersionID(versionID).
			SetPhase(versionprocessing.Phase(events.Phases[0])).
			OnConflict(entsql.ConflictColumns(versionprocessing.VersionColumn)).
			DoNothing().
			Exec(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return c, fmt.Errorf("create row: %w", err)
		}
		row, err = lockRow(ctx, tx, versionID)
	}
	if err != nil {
		return c, err
	}

	now := p.opts.Now()
	samePhase := events.Phase(row.Phase) == m.Phase
	c.rowID, c.prevStatus, c.prevAttempts, c.prevFinishedAt = row.ID, row.Status, row.Attempts, row.FinishedAt
	switch {
	case row.Status == versionprocessing.StatusCompleted || row.Status == versionprocessing.StatusSkipped:
		// Done already.
	case !samePhase:
		// The row is authoritative: forward to the phase it is in unless it ended there.
		if row.Status != versionprocessing.StatusFailed {
			c.result = events.Result{Next: events.Phase(row.Phase)}
		}
	case row.Status == versionprocessing.StatusFailed:
		// Only an operator replay from the DLQ restarts a failed phase; any
		// other copy is a leftover duplicate.
		if m.Replayed {
			c.run, c.attempt = true, 1
		}
	case row.Status == versionprocessing.StatusRunning && row.LeaseUntil != nil && row.LeaseUntil.After(now):
		// Another delivery owns the phase. This copy may be the only one left
		// (its owner crashed), so keep bringing it back until the lease ends.
		c.result = events.Result{Delay: true}
	case m.Attempt < row.Attempts:
		// Stale duplicate of an attempt that already moved on.
	case row.Status == versionprocessing.StatusRetrying && m.Attempt == row.Attempts && !m.Redelivered:
		// A second copy of an attempt that already failed and scheduled its
		// retry (e.g. its ack was lost). A redelivery is kept: its retry
		// publish may have failed, making it the only copy.
	default:
		c.run, c.attempt = true, max(m.Attempt, row.Attempts, 1)
	}
	if !c.run {
		return c, tx.Commit()
	}
	// Postgres stores microseconds; truncate so record's ownership check matches.
	c.lease = now.Add(p.leaseTTL(m.Phase)).Truncate(time.Microsecond)
	upd := tx.VersionProcessing.UpdateOneID(row.ID).
		SetStatus(versionprocessing.StatusRunning).
		SetAttempts(c.attempt).
		SetLeaseUntil(c.lease).
		ClearFinishedAt()
	if row.StartedAt == nil {
		upd.SetStartedAt(now)
	}
	if err = upd.Exec(ctx); err != nil {
		return c, err
	}
	return c, tx.Commit()
}

// interrupted adds ErrShutdown to err when shutdown cancelled ctx, so a step
// cut short before the phase ran is requeued instead of retried.
func interrupted(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), events.ErrShutdown) && !errors.Is(err, events.ErrShutdown) {
		return fmt.Errorf("%w (%w)", err, events.ErrShutdown)
	}
	return err
}

// leaseTTL is PhaseLeases[phase] when positive, else LeaseTTL.
func (p *Pipeline) leaseTTL(phase events.Phase) time.Duration {
	if d := p.opts.PhaseLeases[phase]; d > 0 {
		return d
	}
	return p.opts.LeaseTTL
}

func lockRow(ctx context.Context, tx *ent.Tx, versionID uuid.UUID) (*ent.VersionProcessing, error) {
	return tx.VersionProcessing.Query().
		Where(versionprocessing.HasVersionWith(objectversion.ID(versionID))).
		ForUpdate().
		Only(ctx)
}

// record stores the phase result and returns how to settle the message. It
// writes only while this claim still owns the row (same status, attempt and
// lease); owned is false when another delivery has taken it over.
func (p *Pipeline) record(ctx context.Context, c claim, phase events.Phase, outcome processing.PhaseOutcome, runErr error) (res events.Result, owned bool, err error) {
	now := p.opts.Now()
	upd := p.ownedBy(c)
	switch {
	case runErr != nil:
		upd.SetLastError(truncateError(runErr.Error()))
		if c.attempt < p.opts.MaxAttempts {
			upd.SetStatus(versionprocessing.StatusRetrying)
		} else {
			upd.SetStatus(versionprocessing.StatusFailed).SetFinishedAt(now)
		}
	case outcome.Skip != nil:
		upd.SetStatus(versionprocessing.StatusSkipped).SetSkipReason(*outcome.Skip).ClearLastError().SetFinishedAt(now)
		if outcome.DuplicateOf != nil {
			upd.SetDuplicateOfID(*outcome.DuplicateOf)
		}
	default:
		if next, ok := phase.Next(); ok {
			upd.SetPhase(versionprocessing.Phase(next)).SetStatus(versionprocessing.StatusPending).SetAttempts(0).ClearLastError()
			res.Next = next
		} else {
			upd.SetStatus(versionprocessing.StatusCompleted).ClearLastError().SetFinishedAt(now)
		}
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return events.Result{}, false, err
	}
	return res, n == 1, nil
}

// restore puts an interrupted claim's row back in its pre-claim state
// (status, attempts, finished_at) with no lease. Like record, it writes only
// while the claim still owns the row.
func (p *Pipeline) restore(ctx context.Context, c claim) (owned bool, err error) {
	upd := p.ownedBy(c).
		SetStatus(c.prevStatus).
		SetAttempts(c.prevAttempts)
	if c.prevFinishedAt != nil {
		upd.SetFinishedAt(*c.prevFinishedAt)
	}
	n, err := upd.Save(ctx)
	return n == 1, err
}

// releaseForRetry hands a claim back without spending its attempt: the row
// goes to retrying with attempts one below the claim's and no lease, so a new
// message at the claim's attempt runs it again. cause is stored as
// last_error. Like record, it writes only while the claim still owns the row.
func (p *Pipeline) releaseForRetry(ctx context.Context, c claim, cause error) (owned bool, err error) {
	n, err := p.ownedBy(c).
		SetStatus(versionprocessing.StatusRetrying).
		SetAttempts(c.attempt - 1).
		SetLastError(truncateError(cause.Error())).
		Save(ctx)
	return n == 1, err
}

// ownedBy is an update of the claimed row that applies only while the claim
// still owns it (same status, attempt and lease), and clears the lease.
func (p *Pipeline) ownedBy(c claim) *ent.VersionProcessingUpdate {
	return p.client.VersionProcessing.Update().
		Where(
			versionprocessing.ID(c.rowID),
			versionprocessing.StatusEQ(versionprocessing.StatusRunning),
			versionprocessing.Attempts(c.attempt),
			versionprocessing.LeaseUntil(c.lease),
		).
		ClearLeaseUntil()
}

// validateOutcome enforces: duplicate_of only with skip reason duplicate.
func validateOutcome(o processing.PhaseOutcome) error {
	if o.DuplicateOf != nil && (o.Skip == nil || *o.Skip != versionprocessing.SkipReasonDuplicate) {
		return errors.New("phase outcome sets duplicate_of without skip reason duplicate")
	}
	if o.Skip != nil && *o.Skip == versionprocessing.SkipReasonDuplicate && o.DuplicateOf == nil {
		return errors.New("phase outcome skips as duplicate without duplicate_of")
	}
	if o.Skip != nil {
		if err := versionprocessing.SkipReasonValidator(*o.Skip); err != nil {
			return err
		}
	}
	return nil
}

// truncateError cuts s to maxLastErrorBytes without splitting a UTF-8 rune.
func truncateError(s string) string {
	if len(s) <= maxLastErrorBytes {
		return s
	}
	return strings.ToValidUTF8(s[:maxLastErrorBytes], "")
}

var _ events.Handler = (*Pipeline)(nil)
