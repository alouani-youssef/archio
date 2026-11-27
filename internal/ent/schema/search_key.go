package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"github.com/google/uuid"
)

// SearchKey stores a hashed credential that authorizes search-only requests
// against one bucket; revocation timestamps preserve key history.
type SearchKey struct {
	ent.Schema
}

func (SearchKey) Fields() []ent.Field {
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

func (SearchKey) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("bucket", Bucket.Type).Ref("search_keys").Unique().Required(),
		// Keys are only revoked; the cascade only fires when the bucket (and
		// with it every key and search) is deleted.
		edge.To("searches", Search.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}
