package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// SearchResult stores one ranked hit from a search. Its source version ID is
// intentionally not a foreign key so history survives version deletion.
type SearchResult struct {
	ent.Schema
}

func (SearchResult) Fields() []ent.Field {
	return []ent.Field{
		field.Int("rank").Positive().Immutable(),
		field.Float("score").Immutable(),
		// version_id is deliberately not a foreign key: deleting a document
		// must not rewrite search history.
		field.UUID("version_id", uuid.UUID{}).Immutable(),
		field.Int("chunk_position").NonNegative().Immutable(),
	}
}

func (SearchResult) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("search", Search.Type).Ref("results").Unique().Required().Immutable(),
	}
}

func (SearchResult) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("rank").Edges("search").Unique(),
		// Led by the search: cascades from searches.
		index.Edges("search"),
	}
}
