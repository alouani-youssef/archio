package auth

import (
	"context"

	"github.com/google/uuid"
)

// Principal identifies the API key behind a request and the one bucket it
// is scoped to.
type Principal struct {
	KeyID      uuid.UUID
	GroupID    uuid.UUID
	BucketID   int
	BucketName string
}

type principalKey struct{}

// WithPrincipal returns a context carrying the authenticated API key.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the authenticated API key principal, if any.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}
