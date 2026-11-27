package schema

import (
	"time"

	"archio/internal/schemaorg"
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// Bucket is a named group-owned object collection, represented by schema.org's
// DataCatalog concept. It also scopes API keys and search history.
type Bucket struct {
	ent.Schema
}

func (Bucket) Fields() []ent.Field {
	return []ent.Field{
		field.String("name").NotEmpty().Unique(),
		field.String("schema_type").Default(schemaorg.DataCatalog),
		field.String("description").Optional(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

func (Bucket) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("objects", Object.Type),
		edge.To("api_keys", ApiKey.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("searches", Search.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("terms", BucketTerm.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("index_stats", BucketIndexStats.Type).Unique().Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.From("group", Group.Type).Ref("buckets").Unique().Required(),
	}
}
