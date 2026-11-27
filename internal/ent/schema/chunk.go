package schema

import (
	"fmt"

	"archio/internal/chunkquality"
	"archio/internal/embeddings"
	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/pgvector/pgvector-go"
)

// Chunk stores an ordered passage extracted from one object version, including
// headings, page references, its quality verdict and an optional vector for
// semantic search.
type Chunk struct {
	ent.Schema
}

func (Chunk) Fields() []ent.Field {
	return []ent.Field{
		field.Int("position").NonNegative(),
		field.Text("content").NotEmpty(),
		field.JSON("headings", []string{}).Optional(),
		field.JSON("pages", []int{}).Optional(),
		// quality is NULL until the quality phase assesses the chunk.
		field.Enum("quality").Values("accepted", "flagged", "rejected").Optional().Nillable(),
		// quality_reasons lists every rule the chunk failed; empty when accepted.
		field.JSON("quality_reasons", []chunkquality.Reason{}).Optional(),
		// term_count is the number of index terms (with repeats) of the chunk,
		// its BM25 length; NULL until the indexing phase counts it.
		field.Int("term_count").Optional().Nillable().NonNegative(),
		field.Other("embedding", &pgvector.Vector{}).Optional().Nillable().SchemaType(map[string]string{
			dialect.Postgres: fmt.Sprintf("vector(%d)", embeddings.Dimensions),
		}),
	}
}

func (Chunk) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("version", ObjectVersion.Type).Ref("chunks").Unique().Required(),
		edge.To("terms", ChunkTerm.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

// chunks_embedding_hnsw is the cosine-distance ANN index over embeddings.
// Ent owns it so migrations (which drop unknown indexes) keep it.
func (Chunk) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("position").Edges("version").Unique(),
		// Led by the version: per-version loads and cascades from object_versions.
		index.Edges("version"),
		index.Fields("embedding").StorageKey("chunks_embedding_hnsw").Annotations(
			entsql.IndexTypes(map[string]string{dialect.Postgres: "hnsw"}),
			entsql.OpClass("vector_cosine_ops"),
		),
	}
}
