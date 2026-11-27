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

// ObjectVersion records one immutable upload of an object, including its
// checksum, byte size, declared content type and storage key.
type ObjectVersion struct {
	ent.Schema
}

func (ObjectVersion) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New),
		field.Int64("size").NonNegative().Immutable(),
		field.String("checksum_sha256").NotEmpty().Immutable(),
		field.String("content_type").NotEmpty().Immutable(),
		field.String("storage_key").NotEmpty().Immutable(),
		field.Time("created_at").Default(time.Now).Immutable(),
	}
}

func (ObjectVersion) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("object", Object.Type).Ref("versions").Unique().Required().Immutable(),
		edge.To("processing", VersionProcessing.Type).Unique().Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("duplicates", VersionProcessing.Type).Annotations(entsql.OnDelete(entsql.SetNull)),
		edge.To("chunks", Chunk.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("metadata", MetaData.Type).Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("content", VersionContent.Type).Unique().Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

func (ObjectVersion) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("created_at").Edges("object"),
		index.Fields("checksum_sha256", "size"),
	}
}
