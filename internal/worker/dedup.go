package worker

import (
	"context"
	"fmt"

	"archio/internal/ent"
	"archio/internal/ent/bucket"
	"archio/internal/ent/object"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
)

// Deduplication skips a version whose content (sha256 and size) matches an
// already completed version in the same bucket. Only completed originals
// count, so concurrent identical uploads are both processed.
type Deduplication struct {
	client *ent.Client
}

// NewDeduplication returns the deduplication phase.
func NewDeduplication(client *ent.Client) *Deduplication {
	return &Deduplication{client: client}
}

// Run implements Phase. Matching never crosses buckets (or groups).
func (d *Deduplication) Run(ctx context.Context, v *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (PhaseOutcome, error) {
	// The bucket comes from the version itself, not the event payload.
	bucketID, err := v.QueryObject().QueryBucket().OnlyID(ctx)
	if err != nil {
		return PhaseOutcome{}, fmt.Errorf("load bucket of version: %w", err)
	}
	original, err := d.client.ObjectVersion.Query().
		Where(
			objectversion.IDNEQ(v.ID),
			objectversion.ChecksumSha256(v.ChecksumSha256),
			objectversion.Size(v.Size),
			objectversion.HasObjectWith(object.HasBucketWith(bucket.ID(bucketID))),
			objectversion.HasProcessingWith(versionprocessing.StatusEQ(versionprocessing.StatusCompleted)),
		).
		Order(ent.Asc(objectversion.FieldCreatedAt), ent.Asc(objectversion.FieldID)).
		First(ctx)
	if ent.IsNotFound(err) {
		return PhaseOutcome{}, nil
	}
	if err != nil {
		return PhaseOutcome{}, fmt.Errorf("find duplicate: %w", err)
	}
	reason := versionprocessing.SkipReasonDuplicate
	return PhaseOutcome{Skip: &reason, DuplicateOf: &original.ID}, nil
}
