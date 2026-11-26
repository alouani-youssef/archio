package worker

import (
	"context"
	"fmt"
	"log/slog"

	"archio/internal/ent"
	"archio/internal/events"
	"archio/internal/storage"
)

// VersionHandler handles object.version.created events. It is the seam where
// metadata extraction, processing and chunking will plug in; for now it only
// loads the version and logs it.
type VersionHandler struct {
	client  *ent.Client
	storage storage.Storage // read access to version bytes for future processing steps
	logger  *slog.Logger
}

// NewVersionHandler returns a handler backed by client and blobs.
func NewVersionHandler(client *ent.Client, blobs storage.Storage, logger *slog.Logger) *VersionHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &VersionHandler{client: client, storage: blobs, logger: logger}
}

// Handle implements events.Handler. A version deleted since the event was
// published is logged and treated as done.
func (h *VersionHandler) Handle(ctx context.Context, e events.ObjectVersionCreatedEvent) error {
	version, err := h.client.ObjectVersion.Get(ctx, e.VersionID)
	if ent.IsNotFound(err) {
		h.logger.Info("version no longer exists, skipping", "versionId", e.VersionID, "objectKey", e.ObjectKey)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load version %s: %w", e.VersionID, err)
	}
	h.logger.Info("received version",
		"versionId", version.ID,
		"objectKey", e.ObjectKey,
		"bucket", e.BucketName,
		"size", version.Size,
		"contentType", version.ContentType,
	)
	return nil
}
