package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// BucketTerm is the document frequency of one term in a bucket: the number
// of indexed chunks containing it. Rows reaching 0 are deleted.
type BucketTerm struct {
	ent.Schema
}

func (BucketTerm) Fields() []ent.Field {
	return []ent.Field{
		field.Int("bucket_id").Immutable(),
		field.Text("term").NotEmpty().Immutable(),
		field.Int("df").NonNegative(),
	}
}

func (BucketTerm) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("bucket", Bucket.Type).Ref("terms").Field("bucket_id").Unique().Required().Immutable(),
	}
}

func (BucketTerm) Indexes() []ent.Index {
	return []ent.Index{index.Fields("bucket_id", "term").Unique()}
}
