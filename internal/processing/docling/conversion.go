package docling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/metadata"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versioncontent"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/schemaorg"
	"archio/internal/storage"
	"archio/internal/textindex"
	"github.com/google/uuid"
)

// chunkBatch bounds rows per bulk insert (PostgreSQL limits bind parameters).
const chunkBatch = 500

// Converter turns a document into Markdown, a DoclingDocument and chunks.
// *Client satisfies it.
type Converter interface {
	Convert(ctx context.Context, filename string, body io.ReadSeeker) (*Result, error)
}

// Conversion is the processing phase that converts a version with docling and
// stores its Markdown, chunks and metadata.
type Conversion struct {
	client *ent.Client
	blobs  storage.Storage
	conv   Converter
}

// NewConversion returns the conversion phase.
func NewConversion(client *ent.Client, blobs storage.Storage, conv Converter) *Conversion {
	return &Conversion{client: client, blobs: blobs, conv: conv}
}

// processorIRIs are the metadata properties this phase owns; a rerun replaces
// exactly these rows.
var processorIRIs = []string{schemaorg.Name, schemaorg.NumberOfPages, schemaorg.EncodingFormat, schemaorg.WordCount}

// Run implements processing.Phase. It is idempotent: results are replaced in
// one transaction.
func (c *Conversion) Run(ctx context.Context, v *ent.ObjectVersion, _ events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	identifier, err := v.QueryObject().Select("identifier").String(ctx)
	if err != nil {
		return processing.PhaseOutcome{}, fmt.Errorf("load object of version: %w", err)
	}
	if !Supported(v.ContentType, identifier) {
		return unsupported(), nil
	}

	blob, err := c.blobs.Open(ctx, v.StorageKey)
	if err != nil {
		return processing.PhaseOutcome{}, fmt.Errorf("open version bytes: %w", err)
	}
	defer blob.Close()
	res, err := c.conv.Convert(ctx, path.Base(identifier), blob)
	if errors.Is(err, ErrPermanent) {
		return unsupported(), nil
	}
	if err != nil {
		return processing.PhaseOutcome{}, fmt.Errorf("convert: %w", err)
	}

	if err := c.store(ctx, v, resolveType(v.ContentType, identifier), res); err != nil {
		// The version may have been deleted while docling worked; its rows
		// cascade away, so there is nothing left to record.
		if exists, qerr := c.client.ObjectVersion.Query().Where(objectversion.ID(v.ID)).Exist(ctx); qerr == nil && !exists {
			return processing.PhaseOutcome{}, nil
		}
		return processing.PhaseOutcome{}, fmt.Errorf("store conversion result: %w", err)
	}
	return processing.PhaseOutcome{}, nil
}

func unsupported() processing.PhaseOutcome {
	reason := versionprocessing.SkipReasonUnsupportedContentType
	return processing.PhaseOutcome{Skip: &reason}
}

func (c *Conversion) store(ctx context.Context, v *ent.ObjectVersion, contentType string, res *Result) (err error) {
	tx, err := c.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// A rerun replaces the chunks: their counts leave the lexical index first.
	bucketID, err := tx.ObjectVersion.Query().Where(objectversion.ID(v.ID)).QueryObject().QueryBucket().OnlyID(ctx)
	if err != nil {
		return err
	}
	if err = textindex.Unindex(ctx, tx, bucketID, []uuid.UUID{v.ID}); err != nil {
		return err
	}
	if _, err = tx.Chunk.Delete().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).Exec(ctx); err != nil {
		return err
	}
	if _, err = tx.VersionContent.Delete().Where(versioncontent.HasVersionWith(objectversion.ID(v.ID))).Exec(ctx); err != nil {
		return err
	}
	if _, err = tx.MetaData.Delete().Where(metadata.HasVersionWith(objectversion.ID(v.ID)), metadata.PropertyIriIn(processorIRIs...)).Exec(ctx); err != nil {
		return err
	}

	// PostgreSQL text and jsonb reject NUL, so it is stripped everywhere.
	// Chunk content must be non-empty; positions stay contiguous.
	markdown := stripNUL(res.Markdown)
	chunks := make([]Chunk, 0, len(res.Chunks))
	for _, ch := range res.Chunks {
		ch.Text = stripNUL(ch.Text)
		if strings.TrimSpace(ch.Text) == "" {
			continue
		}
		if ch.Headings != nil {
			headings := make([]string, len(ch.Headings))
			for i, h := range ch.Headings {
				headings[i] = stripNUL(h)
			}
			ch.Headings = headings
		}
		chunks = append(chunks, ch)
	}
	if err = tx.VersionContent.Create().SetVersionID(v.ID).SetMarkdown(markdown).Exec(ctx); err != nil {
		return err
	}
	for start := 0; start < len(chunks); start += chunkBatch {
		end := min(start+chunkBatch, len(chunks))
		creates := make([]*ent.ChunkCreate, 0, end-start)
		for i := start; i < end; i++ {
			ch := chunks[i]
			creates = append(creates, tx.Chunk.Create().SetVersionID(v.ID).SetPosition(i).
				SetContent(ch.Text).SetHeadings(nonNil(ch.Headings)).SetPages(nonNilInts(ch.Pages)))
		}
		if err = tx.Chunk.CreateBulk(creates...).Exec(ctx); err != nil {
			return err
		}
	}

	title, pages := documentInfo(res.Document)
	title = strings.TrimSpace(stripNUL(title))
	props := map[string]any{
		schemaorg.EncodingFormat: contentType,
		schemaorg.WordCount:      len(strings.Fields(markdown)),
	}
	if title != "" {
		props[schemaorg.Name] = title
	}
	if pages > 0 {
		props[schemaorg.NumberOfPages] = pages
	}
	iris := make([]string, 0, len(props))
	for iri := range props {
		iris = append(iris, iri)
	}
	sort.Strings(iris)
	for _, iri := range iris {
		if err = tx.MetaData.Create().SetVersionID(v.ID).SetPropertyIri(iri).SetValue(map[string]any{"value": props[iri]}).Exec(ctx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// documentInfo extracts the title and page count from a DoclingDocument.
// Anything unparseable yields zero values; metadata is best effort.
func documentInfo(raw json.RawMessage) (title string, pages int) {
	if len(raw) == 0 {
		return "", 0
	}
	var doc struct {
		Texts []struct {
			Label string `json:"label"`
			Text  string `json:"text"`
		} `json:"texts"`
		Pages map[string]json.RawMessage `json:"pages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", 0
	}
	for _, label := range []string{"title", "section_header"} {
		for _, t := range doc.Texts {
			if t.Label == label && strings.TrimSpace(t.Text) != "" {
				return strings.TrimSpace(t.Text), len(doc.Pages)
			}
		}
	}
	return "", len(doc.Pages)
}

// stripNUL removes NUL characters, which PostgreSQL cannot store in text.
func stripNUL(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilInts(s []int) []int {
	if s == nil {
		return []int{}
	}
	return s
}

var _ processing.Phase = (*Conversion)(nil)
