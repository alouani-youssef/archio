package schema

import (
	"fmt"

	"archio/internal/embeddings"
	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/pgvector/pgvector-go"
)

// Chunk stores one version's semantic-search text and optional embedding.
type Chunk struct {
	ent.Schema
}

func (Chunk) Fields() []ent.Field {
	return []ent.Field{
		field.Int("position").NonNegative(),
		field.Text("content").NotEmpty(),
		field.JSON("headings", []string{}).Optional(),
		field.JSON("pages", []int{}).Optional(),
		field.Other("embedding", &pgvector.Vector{}).Optional().Nillable().SchemaType(map[string]string{
			dialect.Postgres: fmt.Sprintf("vector(%d)", embeddings.Dimensions),
		}),
	}
}

func (Chunk) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("version", ObjectVersion.Type).Ref("chunks").Unique().Required(),
	}
}

// The HNSW index on embedding is created by database.Migrate; Ent cannot
// express an index with an operator class.
func (Chunk) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("position").Edges("version").Unique(),
	}
}
