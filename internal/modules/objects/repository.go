package objects

import (
	"context"
	"fmt"

	"archio/internal/ent"
	"archio/internal/ent/bucket"
	"archio/internal/ent/exactsearchvalue"
	"archio/internal/ent/object"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/predicate"
	"archio/internal/ent/versionprocessing"
	"archio/internal/textindex"
	"github.com/google/uuid"
)

type repository struct {
	client *ent.Client
	// commitHook, when set, wraps transaction commits; tests use it to
	// simulate an ambiguous commit.
	commitHook ent.CommitHook
}

// commitError reports a failed COMMIT. Its outcome is unknown: Postgres may
// have committed, so the version's blob must be kept.
type commitError struct{ err error }

func (e *commitError) Error() string { return fmt.Sprintf("commit object version: %v", e.err) }
func (e *commitError) Unwrap() error { return e.err }

type newVersion struct {
	id          uuid.UUID
	size        int64
	checksum    string
	contentType string
	storageKey  string
}

func inBucket(bucketID int, key string) []predicate.Object {
	return []predicate.Object{object.Identifier(key), object.HasBucketWith(bucket.ID(bucketID))}
}

// createVersion gets or creates the object, adds the version and makes it
// current, all in one transaction. A constraint error means a concurrent
// upload created the object first; the caller may retry. A failed commit is
// returned as *commitError.
func (r *repository) createVersion(ctx context.Context, bucketID int, key string, nv newVersion) (v *ent.ObjectVersion, err error) {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	if r.commitHook != nil {
		tx.OnCommit(r.commitHook)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	o, err := tx.Object.Query().Where(inBucket(bucketID, key)...).Only(ctx)
	switch {
	case ent.IsNotFound(err):
		o, err = tx.Object.Create().SetIdentifier(key).SetBucketID(bucketID).Save(ctx)
	case err == nil:
		// Lock the row before the version's created_at is taken, so the version
		// committed last is both current and newest.
		o, err = tx.Object.UpdateOne(o).Save(ctx)
	}
	if err != nil {
		return nil, err
	}
	v, err = tx.ObjectVersion.Create().
		SetID(nv.id).
		SetSize(nv.size).
		SetChecksumSha256(nv.checksum).
		SetContentType(nv.contentType).
		SetStorageKey(nv.storageKey).
		SetObject(o).
		Save(ctx)
	if err != nil {
		return nil, err
	}
	if err = tx.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseDeduplication).Exec(ctx); err != nil {
		return nil, err
	}
	if err = tx.Object.UpdateOne(o).SetCurrentVersion(v).Exec(ctx); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, &commitError{err: err}
	}
	return v, nil
}

// list returns up to limit+1 objects of the bucket after the cursor key,
// ordered by key, with their current versions loaded.
func (r *repository) list(ctx context.Context, bucketID int, prefix, after string, limit int) ([]*ent.Object, error) {
	q := r.client.Object.Query().Where(object.HasBucketWith(bucket.ID(bucketID)))
	if prefix != "" {
		q.Where(object.IdentifierHasPrefix(prefix))
	}
	if after != "" {
		q.Where(object.IdentifierGT(after))
	}
	return q.WithCurrentVersion().Order(ent.Asc(object.FieldIdentifier)).Limit(limit + 1).All(ctx)
}

// versions returns the object with its versions loaded, newest first.
func (r *repository) versions(ctx context.Context, bucketID int, key string) (*ent.Object, error) {
	return r.client.Object.Query().Where(inBucket(bucketID, key)...).
		WithVersions(func(q *ent.ObjectVersionQuery) {
			q.Order(ent.Desc(objectversion.FieldCreatedAt), ent.Asc(objectversion.FieldID))
		}).Only(ctx)
}

// delete removes the object with its versions and dependent rows in one
// transaction and returns the storage keys of the deleted versions. Versions
// of other objects that were skipped as duplicates of one of them are reset
// to pending deduplication and returned so the caller can announce them.
func (r *repository) delete(ctx context.Context, bucketID int, key string) (storageKeys []string, requeued []requeuedVersion, err error) {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	o, err := tx.Object.Query().Where(inBucket(bucketID, key)...).Only(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err = tx.Object.UpdateOne(o).ClearCurrentVersion().Exec(ctx); err != nil {
		return nil, nil, err
	}
	ofObject := object.ID(o.ID)
	vs, err := tx.ObjectVersion.Query().Where(objectversion.HasObjectWith(ofObject)).All(ctx)
	if err != nil {
		return nil, nil, err
	}
	requeued, err = requeueDuplicates(ctx, tx, vs, ofObject)
	if err != nil {
		return nil, nil, err
	}
	// The versions' chunk counts leave the lexical index before their chunks
	// cascade away.
	vids := make([]uuid.UUID, len(vs))
	for i, v := range vs {
		vids[i] = v.ID
	}
	if err = textindex.Unindex(ctx, tx, bucketID, vids); err != nil {
		return nil, nil, err
	}
	if _, err = tx.VersionProcessing.Delete().Where(versionprocessing.HasVersionWith(objectversion.HasObjectWith(ofObject))).Exec(ctx); err != nil {
		return nil, nil, err
	}
	if _, err = tx.ObjectVersion.Delete().Where(objectversion.HasObjectWith(ofObject)).Exec(ctx); err != nil {
		return nil, nil, err
	}
	if _, err = tx.ExactSearchValue.Delete().Where(exactsearchvalue.HasObjectWith(ofObject)).Exec(ctx); err != nil {
		return nil, nil, err
	}
	if err = tx.Object.DeleteOne(o).Exec(ctx); err != nil {
		return nil, nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, err
	}
	for _, v := range vs {
		storageKeys = append(storageKeys, v.StorageKey)
	}
	return storageKeys, requeued, nil
}

// requeuedVersion is a duplicate that lost its original and starts over.
type requeuedVersion struct {
	key string
	v   *ent.ObjectVersion
}

// requeueDuplicates resets the processing rows of versions (of other objects)
// that duplicate one of vs. It must run before vs are deleted, since that
// would erase the duplicate_of link.
func requeueDuplicates(ctx context.Context, tx *ent.Tx, vs []*ent.ObjectVersion, ofObject predicate.Object) ([]requeuedVersion, error) {
	ids := make([]uuid.UUID, len(vs))
	for i, v := range vs {
		ids[i] = v.ID
	}
	rows, err := tx.VersionProcessing.Query().
		Where(
			versionprocessing.HasDuplicateOfWith(objectversion.IDIn(ids...)),
			versionprocessing.Not(versionprocessing.HasVersionWith(objectversion.HasObjectWith(ofObject))),
		).
		WithVersion(func(q *ent.ObjectVersionQuery) { q.WithObject() }).All(ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	rowIDs := make([]int, len(rows))
	requeued := make([]requeuedVersion, len(rows))
	for i, row := range rows {
		rowIDs[i] = row.ID
		requeued[i] = requeuedVersion{key: row.Edges.Version.Edges.Object.Identifier, v: row.Edges.Version}
	}
	err = tx.VersionProcessing.Update().Where(versionprocessing.IDIn(rowIDs...)).
		SetPhase(versionprocessing.PhaseDeduplication).SetStatus(versionprocessing.StatusPending).SetAttempts(0).
		ClearSkipReason().ClearDuplicateOf().ClearLastError().ClearLeaseUntil().ClearStartedAt().ClearFinishedAt().
		Exec(ctx)
	if err != nil {
		return nil, err
	}
	return requeued, nil
}
