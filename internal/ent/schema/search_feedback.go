package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// SearchFeedback stores a relevance rating and optional comment for one ranked
// result in a stored search.
type SearchFeedback struct {
	ent.Schema
}

func (SearchFeedback) Fields() []ent.Field {
	return []ent.Field{
		field.Int("rank").Positive().Immutable(),
		field.Enum("rating").Values("relevant", "not_relevant"),
		field.Text("comment").Optional().Nillable(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now),
	}
}

func (SearchFeedback) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("search", Search.Type).Ref("feedback").Unique().Required().Immutable(),
	}
}

func (SearchFeedback) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("rank").Edges("search").Unique(),
		// Led by the search: cascades from searches.
		index.Edges("search"),
	}
}
