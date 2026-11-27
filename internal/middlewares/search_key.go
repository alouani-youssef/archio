package middlewares

import (
	"context"
	"net/http"
	"strings"
	"time"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/ent/searchkey"
	apperr "archio/pkg/errors"
)

const searchKeyPrefix = "sk_"

var errBadToken = apperr.New(http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")

// SearchKeyAuth authenticates Bearer search keys (sk_...) and stores the key,
// its group and its bucket in the context. Other tokens, unknown keys and
// revoked keys are all rejected with the same 401.
func SearchKeyAuth(client *ent.Client) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
			token = strings.TrimSpace(token)
			if !found || !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(token, searchKeyPrefix) {
				apperr.Write(w, errBadToken)
				return
			}
			k, err := client.SearchKey.Query().
				Where(searchkey.KeyHash(auth.HashKey(token)), searchkey.RevokedAtIsNil()).
				WithBucket(func(q *ent.BucketQuery) { q.WithGroup() }).
				Only(r.Context())
			if err != nil {
				if ent.IsNotFound(err) {
					apperr.Write(w, errBadToken)
				} else {
					apperr.Write(w, err)
				}
				return
			}
			b := k.Edges.Bucket
			if b == nil || b.Edges.Group == nil {
				apperr.Write(w, errBadToken)
				return
			}
			// Best effort: a failed bookkeeping write never fails the request.
			tctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			_ = client.SearchKey.UpdateOneID(k.ID).SetLastUsedAt(time.Now()).Exec(tctx)
			cancel()

			p := auth.SearchPrincipal{KeyID: k.ID, GroupID: b.Edges.Group.ID, BucketID: b.ID}
			next.ServeHTTP(w, r.WithContext(auth.WithSearchKey(r.Context(), p)))
		})
	}
}
