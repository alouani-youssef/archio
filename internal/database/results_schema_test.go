package database_test

import (
	"context"
	"reflect"
	"testing"

	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/metadata"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versioncontent"
	"archio/internal/testutil"
)

func TestResults_DeletedWithVersion(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()
	v := newTestVersion(t, client, "a")
	client.Chunk.Create().SetPosition(0).SetContent("one").SetVersion(v).ExecX(ctx)
	client.Chunk.Create().SetPosition(1).SetContent("two").SetVersion(v).ExecX(ctx)
	client.MetaData.Create().SetPropertyIri("https://schema.org/name").SetVersion(v).ExecX(ctx)
	client.VersionContent.Create().SetMarkdown("# hi").SetVersion(v).ExecX(ctx)

	client.ObjectVersion.DeleteOne(v).ExecX(ctx)

	if n := client.Chunk.Query().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).CountX(ctx); n != 0 {
		t.Fatalf("chunks = %d, want 0", n)
	}
	if n := client.MetaData.Query().Where(metadata.HasVersionWith(objectversion.ID(v.ID))).CountX(ctx); n != 0 {
		t.Fatalf("metadata = %d, want 0", n)
	}
	if n := client.VersionContent.Query().Where(versioncontent.HasVersionWith(objectversion.ID(v.ID))).CountX(ctx); n != 0 {
		t.Fatalf("content = %d, want 0", n)
	}
}

func TestChunk_UniquePositionPerVersion(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()
	a := newTestVersion(t, client, "a")
	b := newTestVersion(t, client, "b")
	client.Chunk.Create().SetPosition(0).SetContent("x").SetVersion(a).ExecX(ctx)
	err := client.Chunk.Create().SetPosition(0).SetContent("y").SetVersion(a).Exec(ctx)
	if !ent.IsConstraintError(err) {
		t.Fatalf("duplicate position err = %v, want constraint error", err)
	}
	client.Chunk.Create().SetPosition(0).SetContent("z").SetVersion(b).ExecX(ctx)
}

func TestVersionContent_OnePerVersion(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()
	v := newTestVersion(t, client, "a")
	client.VersionContent.Create().SetMarkdown("").SetVersion(v).ExecX(ctx)
	err := client.VersionContent.Create().SetMarkdown("again").SetVersion(v).Exec(ctx)
	if !ent.IsConstraintError(err) {
		t.Fatalf("second content err = %v, want constraint error", err)
	}
}

func TestChunk_HeadingsAndPagesRoundTrip(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()
	v := newTestVersion(t, client, "a")
	c := client.Chunk.Create().SetPosition(0).SetContent("x").SetVersion(v).
		SetHeadings([]string{"A", "B"}).SetPages([]int{1, 2}).SaveX(ctx)
	// Select only the round-tripped columns: scanning a NULL embedding into
	// pgvector.Vector currently fails (embedding is reworked in a later task).
	got := client.Chunk.Query().Where(chunk.ID(c.ID)).Select(chunk.FieldHeadings, chunk.FieldPages).OnlyX(ctx)
	if !reflect.DeepEqual(got.Headings, []string{"A", "B"}) || !reflect.DeepEqual(got.Pages, []int{1, 2}) {
		t.Fatalf("got headings %v pages %v", got.Headings, got.Pages)
	}
}
