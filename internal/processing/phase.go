// Package processing defines the contract shared by the worker's processing phases.
package processing

import (
	"context"
	"errors"

	"archio/internal/ent"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"github.com/google/uuid"
)

// ErrUnavailable marks a failure caused by a dependency being down or
// unreachable (connection errors, gateway errors). The pipeline hands the
// version back and retries later without spending an attempt.
var ErrUnavailable = errors.New("processing: dependency unavailable")

// Phase runs one processing step for a version. It must be idempotent: a
// crash after it ran but before its result was recorded runs it again.
type Phase interface {
	Run(ctx context.Context, v *ent.ObjectVersion, e events.ObjectVersionCreatedEvent) (PhaseOutcome, error)
}

// PhaseOutcome is a phase's result. The zero value means success; Skip stops
// the pipeline with that reason (DuplicateOf only with SkipReasonDuplicate).
type PhaseOutcome struct {
	Skip        *versionprocessing.SkipReason
	DuplicateOf *uuid.UUID
}
