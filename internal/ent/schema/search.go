package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// Search records a bucket-scoped semantic search request, its immutable query
// parameters and outcome, and the key that authorized the request.
type Search struct {
	ent.Schema
}

func (Search) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New),
		field.Text("query").NotEmpty().Immutable(),
		// params holds contentTypes, metadata filters, limit, allVersions and groupBy.
		field.JSON("params", map[string]any{}).Immutable(),
		field.Int("result_count").NonNegative().Immutable(),
		field.Int("latency_ms").NonNegative().Immutable(),
		field.Time("created_at").Default(time.Now).Immutable(),
		// The bucket edge's column, declared as a field so the index below can
		// lead with it (Ent orders index fields before edges).
		field.Int("bucket_id").StorageKey("bucket_searches").Immutable(),
	}
}

func (Search) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("bucket", Bucket.Type).Ref("searches").Field("bucket_id").Unique().Required().Immutable(),
		// Search keys are revoked, never deleted, so the key stays referenced.
		edge.From("search_key", SearchKey.Type).Ref("searches").Unique().Required().Immutable(),
		edge.To("results", SearchResult.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("feedback", SearchFeedback.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

func (Search) Indexes() []ent.Index {
	return []ent.Index{
		// Led by the bucket: metrics scan one bucket's time range, and bucket deletes cascade.
		index.Fields("bucket_id", "created_at"),
	}
}
