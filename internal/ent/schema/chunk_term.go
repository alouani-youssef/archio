package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// ChunkTerm is how often one index term occurs in one searchable chunk. It
// is written once when the chunk is indexed and never updated.
type ChunkTerm struct {
	ent.Schema
}

func (ChunkTerm) Fields() []ent.Field {
	return []ent.Field{
		field.Int("chunk_id").Immutable(),
		field.Text("term").NotEmpty().Immutable(),
		field.Int("tf").Positive().Immutable(),
	}
}

func (ChunkTerm) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("chunk", Chunk.Type).Ref("terms").Field("chunk_id").Unique().Required().Immutable(),
	}
}

// The (chunk, term) unique index also serves the query-time tf lookups.
func (ChunkTerm) Indexes() []ent.Index {
	return []ent.Index{index.Fields("chunk_id", "term").Unique()}
}
