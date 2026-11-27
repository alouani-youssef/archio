// Package embeddings is a small client for a Text Embeddings Inference server.
package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Dimensions is the vector size of ibm-granite/granite-embedding-278m-multilingual.
const Dimensions = 768

// MaxBatch is the most inputs the client sends in one request. It matches
// TEI's default --max-client-batch-size (32); larger requests are rejected.
const MaxBatch = 32

const defaultTimeout = 2 * time.Minute

// ErrUnavailable marks failures that are worth retrying: network errors, 5xx and 429.
var ErrUnavailable = errors.New("embeddings: service unavailable")

// Config configures a Client.
type Config struct {
	BaseURL    string
	BatchSize  int
	HTTPClient *http.Client
}

// Client embeds texts through a TEI server.
type Client struct {
	baseURL   string
	batchSize int
	http      *http.Client
}

// New builds a Client. BatchSize is clamped to [1, MaxBatch], with 0 or less
// meaning MaxBatch; a nil HTTPClient gets a default with a timeout.
func New(cfg Config) *Client {
	c := &Client{
		baseURL:   strings.TrimRight(cfg.BaseURL, "/"),
		batchSize: cfg.BatchSize,
		http:      cfg.HTTPClient,
	}
	if c.batchSize <= 0 || c.batchSize > MaxBatch {
		c.batchSize = MaxBatch
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: defaultTimeout}
	}
	return c
}

// Embed returns one vector per text, in input order, sending at most BatchSize texts per request.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += c.batchSize {
		end := min(start+c.batchSize, len(texts))
		vectors, err := c.embedBatch(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, vectors...)
	}
	return out, nil
}

func (c *Client) embedBatch(ctx context.Context, batch []string) ([][]float32, error) {
	payload, err := json.Marshal(struct {
		Inputs   []string `json:"inputs"`
		Truncate bool     `json:"truncate"`
	}{batch, true})
	if err != nil {
		return nil, fmt.Errorf("embeddings: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/embed", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("embeddings: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	if err := statusError(resp); err != nil {
		return nil, err
	}

	var vectors [][]float32
	if err := json.NewDecoder(resp.Body).Decode(&vectors); err != nil {
		return nil, fmt.Errorf("embeddings: decode response: %w", err)
	}
	if len(vectors) != len(batch) {
		return nil, fmt.Errorf("embeddings: got %d vectors for %d inputs", len(vectors), len(batch))
	}
	for i, v := range vectors {
		if len(v) != Dimensions {
			return nil, fmt.Errorf("embeddings: vector %d has %d dimensions, want %d", i, len(v), Dimensions)
		}
	}
	return vectors, nil
}

// Ping checks that the server is ready.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return fmt.Errorf("embeddings: build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer resp.Body.Close()
	return statusError(resp)
}

func statusError(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("%w: status %d: %s", ErrUnavailable, resp.StatusCode, snippet)
	}
	return fmt.Errorf("embeddings: status %d: %s", resp.StatusCode, snippet)
}

// transportError keeps the caller's own cancellation or deadline distinct from a service outage.
func transportError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("embeddings: %w", errors.Join(ctxErr, err))
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}
