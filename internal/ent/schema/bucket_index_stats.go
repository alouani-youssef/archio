package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// BucketIndexStats holds a bucket's corpus totals for BM25: the number of
// indexed chunks and the sum of their term counts.
type BucketIndexStats struct {
	ent.Schema
}

func (BucketIndexStats) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "bucket_index_stats"}}
}

func (BucketIndexStats) Fields() []ent.Field {
	return []ent.Field{
		field.Int("bucket_id").Unique().Immutable(),
		field.Int("chunks").NonNegative().Default(0),
		field.Int64("terms").NonNegative().Default(0),
	}
}

func (BucketIndexStats) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("bucket", Bucket.Type).Ref("index_stats").Field("bucket_id").Unique().Required().Immutable(),
	}
}
