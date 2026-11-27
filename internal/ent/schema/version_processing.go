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

// VersionProcessing stores the pipeline phase, status, retries and lease for
// one object version. It is the source of truth for processing progress and
// may link a skipped duplicate to the version it duplicates.
type VersionProcessing struct {
	ent.Schema
}

func (VersionProcessing) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "version_processing"}}
}

func (VersionProcessing) Fields() []ent.Field {
	return []ent.Field{
		// phase values must match events.Phases.
		field.Enum("phase").Values("deduplication", "conversion", "quality", "embedding", "indexing"),
		field.Enum("status").Values("pending", "running", "retrying", "completed", "failed", "skipped").Default("pending"),
		// skip_reason is set only when status is skipped.
		field.Enum("skip_reason").Values("duplicate", "unsupported_content_type").Optional().Nillable(),
		field.Int("attempts").Default(0).NonNegative(),
		field.Text("last_error").Optional().Nillable(),
		field.Time("lease_until").Optional().Nillable(),
		field.Time("started_at").Optional().Nillable(),
		field.Time("finished_at").Optional().Nillable(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

func (VersionProcessing) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("version", ObjectVersion.Type).Ref("processing").Unique().Required().Immutable(),
		edge.From("duplicate_of", ObjectVersion.Type).Ref("duplicates").Unique(),
	}
}

func (VersionProcessing) Indexes() []ent.Index {
	return []ent.Index{
		index.Edges("version").Unique(),
		index.Fields("status", "phase"),
	}
}
