package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"github.com/google/uuid"
)

// ApiKey stores a hashed credential scoped to one bucket: it authorizes every
// bucket-level request (uploads, reads, deletes, search, feedback, metrics).
// The plaintext key is returned at creation and is never persisted; keys are
// only revoked, so the timestamps preserve key history.
type ApiKey struct {
	ent.Schema
}

func (ApiKey) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New),
		field.String("name").NotEmpty(),
		field.String("prefix").NotEmpty(),
		field.String("key_hash").NotEmpty().Unique().Sensitive(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("last_used_at").Optional().Nillable(),
		field.Time("revoked_at").Optional().Nillable(),
	}
}

func (ApiKey) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("bucket", Bucket.Type).Ref("api_keys").Unique().Required(),
		// Keys are only revoked; the cascade only fires when the bucket (and
		// with it every key and search) is deleted.
		edge.To("searches", Search.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}
