// Package docling is a client for docling-serve's asynchronous API.
package docling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"archio/internal/processing"
)

const (
	defaultPollInterval = 2 * time.Second

	chunkTokenizer = "ibm-granite/granite-embedding-278m-multilingual"
	chunkMaxTokens = "512"

	maxBodyRead = 256 << 20 // upper bound on a response we decode
)

// ErrPermanent marks failures that retrying will not fix (bad or unsupported input).
var ErrPermanent = errors.New("docling: permanent conversion failure")

// Config configures a Client.
type Config struct {
	BaseURL      string
	APIKey       string
	PollInterval time.Duration // default 2s
	HTTPClient   *http.Client  // default: no overall timeout, ctx bounds requests
	// DocumentTimeout is sent to docling as its per-document processing limit,
	// so a task left behind by a cancelled conversion stops on its own.
	// Zero sends none. Sent in whole seconds.
	DocumentTimeout time.Duration
}

// Client talks to docling-serve.
type Client struct {
	base string
	key  string
	poll time.Duration
	hc   *http.Client
	// docTimeout is DocumentTimeout in seconds as a form value; empty sends none.
	docTimeout string
}

// Chunk is one retrieval chunk produced by docling's hybrid chunker.
type Chunk struct {
	Text     string
	Headings []string
	Pages    []int
}

// Result is the outcome of converting one file.
type Result struct {
	Markdown string
	Document json.RawMessage // DoclingDocument JSON
	Chunks   []Chunk
}

// NewClient builds a Client from cfg.
func NewClient(cfg Config) *Client {
	c := &Client{
		base: strings.TrimRight(cfg.BaseURL, "/"),
		key:  cfg.APIKey,
		poll: cfg.PollInterval,
		hc:   cfg.HTTPClient,
	}
	if c.poll <= 0 {
		c.poll = defaultPollInterval
	}
	if c.hc == nil {
		c.hc = &http.Client{}
	}
	if secs := int64(cfg.DocumentTimeout / time.Second); secs > 0 {
		c.docTimeout = strconv.FormatInt(secs, 10)
	}
	return c
}

// Ping checks docling-serve's health endpoint.
func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, "/health", nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docling: health returned %s", resp.Status)
	}
	return nil
}

// Convert turns the file into Markdown, a DoclingDocument and chunks. It runs two
// docling tasks (convert, then hybrid chunking), each uploading the whole body.
func (c *Client) Convert(ctx context.Context, filename string, body io.ReadSeeker) (*Result, error) {
	convFields := [][2]string{{"to_formats", "md"}, {"to_formats", "json"}}
	chunkFields := [][2]string{{"chunking_tokenizer", chunkTokenizer}, {"chunking_max_tokens", chunkMaxTokens}}
	if c.docTimeout != "" {
		convFields = append(convFields, [2]string{"document_timeout", c.docTimeout})
		chunkFields = append(chunkFields, [2]string{"convert_document_timeout", c.docTimeout})
	}
	convOut, err := c.runTask(ctx, "/v1/convert/file/async", filename, body, convFields)
	if err != nil {
		return nil, fmt.Errorf("docling convert: %w", err)
	}
	var cr struct {
		Status   string `json:"status"`
		Document struct {
			MD   *string         `json:"md_content"`
			JSON json.RawMessage `json:"json_content"`
		} `json:"document"`
		Errors []struct {
			Message string `json:"error_message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(convOut.result, &cr); err != nil {
		return nil, fmt.Errorf("docling convert: decode result: %w", err)
	}
	switch cr.Status {
	case "success", "partial_success":
	case "skipped", "failure":
		msgs := make([]string, 0, len(cr.Errors))
		for _, e := range cr.Errors {
			msgs = append(msgs, e.Message)
		}
		return nil, fmt.Errorf("docling convert: document %s: %s: %w", cr.Status, strings.Join(msgs, "; "), ErrPermanent)
	default:
		return nil, fmt.Errorf("docling convert: unexpected result status %q", cr.Status)
	}
	res := &Result{}
	if cr.Document.MD != nil {
		res.Markdown = *cr.Document.MD
	}
	if string(cr.Document.JSON) != "null" {
		res.Document = cr.Document.JSON
	}

	chunkOut, err := c.runTask(ctx, "/v1/chunk/hybrid/file/async", filename, body, chunkFields)
	if err != nil {
		return nil, fmt.Errorf("docling chunk: %w", err)
	}
	var kr struct {
		Chunks []struct {
			Text     string   `json:"text"`
			Headings []string `json:"headings"`
			Pages    []int    `json:"page_numbers"`
		} `json:"chunks"`
	}
	if err := json.Unmarshal(chunkOut.result, &kr); err != nil {
		return nil, fmt.Errorf("docling chunk: decode result: %w", err)
	}
	if chunkOut.pollFailed && len(kr.Chunks) == 0 {
		return nil, fmt.Errorf("docling chunk: task failed: %s", chunkOut.message)
	}
	for _, k := range kr.Chunks {
		res.Chunks = append(res.Chunks, Chunk{Text: k.Text, Headings: k.Headings, Pages: k.Pages})
	}
	return res, nil
}

type taskOutcome struct {
	result     []byte
	pollFailed bool
	message    string
}

type taskStatus struct {
	TaskID  string `json:"task_id"`
	Status  string `json:"task_status"`
	Message string `json:"error_message"`
}

// runTask submits one file, polls until it finishes and returns the raw result.
func (c *Client) runTask(ctx context.Context, path, filename string, body io.ReadSeeker, fields [][2]string) (*taskOutcome, error) {
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind file: %w", err)
	}
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			for _, f := range fields {
				if err := mw.WriteField(f[0], f[1]); err != nil {
					return err
				}
			}
			part, err := mw.CreateFormFile("files", filename)
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, body); err != nil {
				return err
			}
			return mw.Close()
		}()
		_ = pw.CloseWithError(err) // nil err closes normally
	}()
	resp, err := c.do(ctx, http.MethodPost, path, pr, mw.FormDataContentType())
	_ = pr.CloseWithError(io.ErrClosedPipe) // unblock the writer if the request ended early
	if err != nil {
		return nil, err
	}
	var sub taskStatus
	if err := c.readJSON(resp, &sub, "submit"); err != nil {
		return nil, err
	}
	if sub.TaskID == "" {
		return nil, errors.New("submit returned no task_id")
	}

	id := url.PathEscape(sub.TaskID)
	for {
		resp, err := c.do(ctx, http.MethodGet, "/v1/status/poll/"+id, nil, "")
		if err != nil {
			return nil, err
		}
		var st taskStatus
		if err := c.readJSON(resp, &st, "poll"); err != nil {
			return nil, err
		}
		switch st.Status {
		case "success", "failure":
			out := &taskOutcome{pollFailed: st.Status == "failure", message: st.Message}
			raw, err := c.fetchResult(ctx, id)
			if err != nil {
				if out.pollFailed {
					return nil, fmt.Errorf("task failed (%s) and result unavailable: %w", st.Message, err)
				}
				return nil, err
			}
			out.result = raw
			if out.pollFailed && !json.Valid(raw) {
				return nil, fmt.Errorf("task failed (%s) and result unreadable", st.Message)
			}
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for docling task: %w", ctx.Err())
		case <-time.After(c.poll):
		}
	}
}

func (c *Client) fetchResult(ctx context.Context, id string) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/result/"+id, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError("result", resp)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyRead))
	if err != nil {
		return nil, fmt.Errorf("read result: %w", err)
	}
	return b, nil
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.key != "" {
		req.Header.Set("X-Api-Key", c.key)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			// The caller gave up (deadline or shutdown); docling is not to blame.
			return nil, fmt.Errorf("docling request %s %s: %w", method, path, err)
		}
		// Refused, reset or timed out on the transport: docling is unreachable.
		return nil, fmt.Errorf("docling request %s %s: %w (%w)", method, path, err, processing.ErrUnavailable)
	}
	return resp, nil
}

// readJSON decodes a 200 response; other statuses become classified errors.
func (c *Client) readJSON(resp *http.Response, v any, what string) error {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return statusError(what, resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyRead)).Decode(v); err != nil {
		return fmt.Errorf("decode %s response: %w", what, err)
	}
	return nil
}

// statusError classifies a non-200 response. 502/503/504 mean docling is down
// (processing.ErrUnavailable). A submit 4xx (except 401/403/404/408/429) is
// permanent; auth problems are configuration errors and stay retryable.
func statusError(what string, resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := fmt.Sprintf("%s: docling returned %s: %s", what, resp.Status, strings.TrimSpace(string(snippet)))
	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return fmt.Errorf("%s (docling rejected the API key; check DOCLING_API_KEY configuration)", msg)
	case code == http.StatusBadGateway, code == http.StatusServiceUnavailable, code == http.StatusGatewayTimeout:
		return fmt.Errorf("%s: %w", msg, processing.ErrUnavailable)
	case code == http.StatusNotFound, code == http.StatusRequestTimeout, code == http.StatusTooManyRequests:
		return errors.New(msg)
	case what == "submit" && code >= 400 && code < 500:
		return fmt.Errorf("%s: %w", msg, ErrPermanent)
	}
	return errors.New(msg)
}
