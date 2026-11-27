package auth

import (
	"context"

	"github.com/google/uuid"
)

type groupKey struct{}

// WithGroup returns a context carrying the authenticated group ID.
func WithGroup(ctx context.Context, groupID uuid.UUID) context.Context {
	return context.WithValue(ctx, groupKey{}, groupID)
}

// GroupFrom returns the authenticated group ID, if any.
func GroupFrom(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(groupKey{}).(uuid.UUID)
	return id, ok
}

// SearchPrincipal identifies the search key behind a request and the bucket
// it is scoped to.
type SearchPrincipal struct {
	KeyID    uuid.UUID
	GroupID  uuid.UUID
	BucketID int
}

type searchKeyCtx struct{}

// WithSearchKey returns a context carrying the authenticated search key.
func WithSearchKey(ctx context.Context, p SearchPrincipal) context.Context {
	return context.WithValue(ctx, searchKeyCtx{}, p)
}

// SearchKeyFrom returns the authenticated search key principal, if any.
func SearchKeyFrom(ctx context.Context) (SearchPrincipal, bool) {
	p, ok := ctx.Value(searchKeyCtx{}).(SearchPrincipal)
	return p, ok
}
