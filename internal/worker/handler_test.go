package worker

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"archio/internal/events"
	"archio/internal/testutil"
	"github.com/google/uuid"
)

func TestVersionHandler(t *testing.T) {
	client := testutil.OpenDB(t)
	ctx := context.Background()

	group, err := client.Group.Create().SetName(testutil.Unique("grp")).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := client.Bucket.Create().SetName(testutil.Unique("bkt")).SetGroup(group).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	object, err := client.Object.Create().SetIdentifier("docs/a.txt").SetBucket(bucket).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	version, err := client.ObjectVersion.Create().
		SetObject(object).SetSize(5).SetChecksumSha256("abc").
		SetContentType("text/plain").SetStorageKey("k").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	h := NewVersionHandler(client, nil, slog.New(slog.NewTextHandler(&logs, nil)))

	if err := h.Handle(ctx, events.ObjectVersionCreatedEvent{VersionID: version.ID, ObjectKey: "docs/a.txt"}); err != nil {
		t.Fatalf("existing version: %v", err)
	}
	if !strings.Contains(logs.String(), "received version") || !strings.Contains(logs.String(), version.ID.String()) {
		t.Fatalf("missing log for existing version: %s", logs.String())
	}

	logs.Reset()
	missing := uuid.New()
	if err := h.Handle(ctx, events.ObjectVersionCreatedEvent{VersionID: missing}); err != nil {
		t.Fatalf("missing version should be acked, got %v", err)
	}
	if !strings.Contains(logs.String(), "no longer exists") {
		t.Fatalf("missing log for deleted version: %s", logs.String())
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.Handle(cancelled, events.ObjectVersionCreatedEvent{VersionID: version.ID}); err == nil {
		t.Fatal("expected error when the database call fails")
	}
}
