package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// VersionContent stores Markdown extracted from one object version, including
// valid empty content when a converted document contains no text.
type VersionContent struct {
	ent.Schema
}

func (VersionContent) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "version_content"}}
}

func (VersionContent) Fields() []ent.Field {
	return []ent.Field{
		// markdown may legitimately be empty (a document with no text).
		field.Text("markdown"),
		field.Time("created_at").Default(time.Now).Immutable(),
	}
}

func (VersionContent) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("version", ObjectVersion.Type).Ref("content").Unique().Required().Immutable(),
	}
}

func (VersionContent) Indexes() []ent.Index {
	return []ent.Index{
		index.Edges("version").Unique(),
	}
}
