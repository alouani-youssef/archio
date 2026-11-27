package search

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/ent/bucket"
	"archio/internal/ent/predicate"
	"archio/internal/ent/searchkey"
	"archio/internal/modules/buckets"
	apperr "archio/pkg/errors"
	"github.com/google/uuid"
)

const maxNameLength = 100

var errKeyNotFound = apperr.New(http.StatusNotFound, "search_key_not_found", "search key not found")

type keysController struct{ client *ent.Client }

type createRequest struct {
	Name string `json:"name"`
}

type createResponse struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Prefix    string    `json:"prefix"`
	Key       string    `json:"key"`
	CreatedAt time.Time `json:"createdAt"`
}

type keyResponse struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RevokedAt  *time.Time `json:"revokedAt"`
}

type listResponse struct {
	SearchKeys []keyResponse `json:"searchKeys"`
}

// bucketOf resolves the path bucket within the caller's group.
func (c *keysController) bucketOf(r *http.Request) (*ent.Bucket, error) {
	gid, ok := auth.GroupFrom(r.Context())
	if !ok {
		return nil, apperr.New(http.StatusUnauthorized, "unauthorized", "missing or invalid api key")
	}
	return buckets.Resolve(r.Context(), c.client, gid, r.PathValue("bucket"))
}

func (c *keysController) create(w http.ResponseWriter, r *http.Request) {
	b, err := c.bucketOf(r)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	var req createRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		apperr.Write(w, apperr.New(http.StatusBadRequest, "invalid_request", "invalid JSON body"))
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > maxNameLength {
		apperr.Write(w, apperr.New(http.StatusBadRequest, "invalid_request", "name is required and must be at most 100 characters"))
		return
	}
	plaintext, prefix, hash, err := auth.GenerateSearchKey()
	if err != nil {
		apperr.Write(w, err)
		return
	}
	row, err := c.client.SearchKey.Create().
		SetName(name).SetPrefix(prefix).SetKeyHash(hash).SetBucket(b).
		Save(r.Context())
	if err != nil {
		apperr.Write(w, err)
		return
	}
	apperr.WriteJSON(w, http.StatusCreated, createResponse{
		ID: row.ID, Name: row.Name, Prefix: row.Prefix, Key: plaintext, CreatedAt: row.CreatedAt,
	})
}

func (c *keysController) list(w http.ResponseWriter, r *http.Request) {
	b, err := c.bucketOf(r)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	rows, err := c.client.SearchKey.Query().
		Where(searchkey.HasBucketWith(bucketIDEQ(b.ID))).
		Order(ent.Asc(searchkey.FieldCreatedAt)).
		All(r.Context())
	if err != nil {
		apperr.Write(w, err)
		return
	}
	out := listResponse{SearchKeys: make([]keyResponse, 0, len(rows))}
	for _, k := range rows {
		out.SearchKeys = append(out.SearchKeys, keyResponse{
			ID: k.ID, Name: k.Name, Prefix: k.Prefix, CreatedAt: k.CreatedAt,
			LastUsedAt: k.LastUsedAt, RevokedAt: k.RevokedAt,
		})
	}
	apperr.WriteJSON(w, http.StatusOK, out)
}

func (c *keysController) revoke(w http.ResponseWriter, r *http.Request) {
	b, err := c.bucketOf(r)
	if err != nil {
		apperr.Write(w, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		apperr.Write(w, errKeyNotFound)
		return
	}
	k, err := c.client.SearchKey.Query().
		Where(searchkey.ID(id), searchkey.HasBucketWith(bucketIDEQ(b.ID))).
		Only(r.Context())
	if ent.IsNotFound(err) {
		apperr.Write(w, errKeyNotFound)
		return
	}
	if err != nil {
		apperr.Write(w, err)
		return
	}
	if k.RevokedAt == nil { // idempotent: keep the original revocation time
		now := time.Now()
		if err := c.client.SearchKey.UpdateOneID(k.ID).SetRevokedAt(now).Exec(r.Context()); err != nil {
			apperr.Write(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func bucketIDEQ(id int) predicate.Bucket { return bucket.ID(id) }
