package sink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultNotionAPIBaseURL is the default Notion REST API base URL.
	DefaultNotionAPIBaseURL = "https://api.notion.com"
	// DefaultNotionVersion is the default Notion-Version header.
	DefaultNotionVersion = "2022-06-28"
	// DefaultMaxRetries is the default number of retries on safe retryable errors.
	DefaultMaxRetries = 3
	// DefaultBaseBackoff is the initial exponential backoff delay.
	DefaultBaseBackoff = 250 * time.Millisecond
	// maxBlocksPerAppend is Notion's per-request limit on PATCH /v1/blocks/{id}/children.
	maxBlocksPerAppend = 100
)

// APIError represents an error response returned by the Notion HTTP API.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("notion api %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("notion api %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("notion api %d", e.StatusCode)
}

// IsRetryable reports whether this Notion API error is retryable for an idempotent request.
func (e *APIError) IsRetryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// ClientConfig configures a NotionClient.
type ClientConfig struct {
	BaseURL       string
	Token         string
	NotionVersion string
	HTTPClient    *http.Client
	// MaxRetries sets retry count for safe/idempotent calls and explicit 429s.
	// Zero defaults to DefaultMaxRetries; negative disables retries.
	MaxRetries  int
	BaseBackoff time.Duration
}

// NotionClient is a focused HTTP client for Notion's REST and File Upload APIs
// with idempotency-aware retry rules, 429 Retry-After handling, and strict
// context cancellation.
//
// Retry policy:
//   - Safe/idempotent operations (GET, PATCH /v1/pages/{id}, POST /v1/databases/{id}/query)
//     retry on transport errors, 5xx, and 429 Too Many Requests.
//   - Non-idempotent write operations (POST /v1/pages, PATCH /v1/blocks/{id}/children,
//     POST /v1/file_uploads, POST /v1/file_uploads/{id}/send) NEVER blindly retry on
//     transport errors or ambiguous 5xx responses; they retry ONLY on explicit 429
//     (pre-execution rate-limit rejection).
type NotionClient struct {
	baseURL       string
	token         string
	notionVersion string
	httpClient    *http.Client
	maxRetries    int
	baseBackoff   time.Duration
}

// NewNotionClient constructs a NotionClient from ClientConfig.
func NewNotionClient(cfg ClientConfig) (*NotionClient, error) {
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("notion token must not be empty")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultNotionAPIBaseURL
	}
	version := strings.TrimSpace(cfg.NotionVersion)
	if version == "" {
		version = DefaultNotionVersion
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	maxRetries := cfg.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = DefaultMaxRetries
	}
	baseBackoff := cfg.BaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = DefaultBaseBackoff
	}

	return &NotionClient{
		baseURL:       baseURL,
		token:         token,
		notionVersion: version,
		httpClient:    httpClient,
		maxRetries:    maxRetries,
		baseBackoff:   baseBackoff,
	}, nil
}

// PageParent specifies the parent database for a newly created Notion page.
type PageParent struct {
	DatabaseID string `json:"database_id"`
}

// PageTemplate instructs Notion to instantiate a native database page template.
type PageTemplate struct {
	Type       string `json:"type"`
	TemplateID string `json:"template_id"`
}

// ExternalFile references an external URL (e.g., curated public-domain Wikimedia/NASA cover).
type ExternalFile struct {
	URL string `json:"url"`
}

// HostedFile represents a Notion-hosted file returned by GET /v1/pages and
// GET /v1/blocks/{id}/children with a rotating temporary signed URL.
type HostedFile struct {
	URL        string `json:"url"`
	ExpiryTime string `json:"expiry_time,omitempty"`
}

// FileUploadRef references an uploaded Notion file_upload ID (write-time only).
type FileUploadRef struct {
	ID string `json:"id"`
}

// PageCover represents a Notion page cover (external URL, Notion-hosted file, or file_upload).
type PageCover struct {
	Type       string         `json:"type"`
	External   *ExternalFile  `json:"external,omitempty"`
	File       *HostedFile    `json:"file,omitempty"`
	FileUpload *FileUploadRef `json:"file_upload,omitempty"`
}

// DatabasePropertySchema describes a single property in a Notion database schema.
type DatabasePropertySchema struct {
	ID   string `json:"id,omitempty"`
	Type string `json:"type"`
}

// DatabaseRecord is the minimal response returned by GET /v1/databases/{id}.
type DatabaseRecord struct {
	ID         string                            `json:"id"`
	Properties map[string]DatabasePropertySchema `json:"properties"`
}

// CreatePageRequest is the payload for POST /v1/pages.
type CreatePageRequest struct {
	Parent     PageParent     `json:"parent"`
	Properties map[string]any `json:"properties"`
	Cover      *PageCover     `json:"cover,omitempty"`
	Children   []any          `json:"children,omitempty"`
	Template   *PageTemplate  `json:"template,omitempty"`
}

// UpdatePageRequest is the payload for PATCH /v1/pages/{page_id}.
type UpdatePageRequest struct {
	Properties map[string]any `json:"properties,omitempty"`
	Cover      *PageCover     `json:"cover,omitempty"`
}

// PageResponse is the minimal response returned by Notion page create/update endpoints.
type PageResponse struct {
	ID  string `json:"id"`
	URL string `json:"url,omitempty"`
}

// PageRecord is the page representation returned by GET /v1/pages/{id} and
// POST /v1/databases/{id}/query.
type PageRecord struct {
	ID         string         `json:"id"`
	URL        string         `json:"url,omitempty"`
	Cover      *PageCover     `json:"cover,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

// RichTextItem is a minimal Notion rich_text item used for inspecting callouts.
type RichTextItem struct {
	PlainText string `json:"plain_text,omitempty"`
	Text      *struct {
		Content string `json:"content,omitempty"`
	} `json:"text,omitempty"`
}

// FileBlockData is the file payload on a Notion file block.
// Per Notion's Retrieving Files contract, attached file_uploads are returned as
// type "file" with a temporary signed URL and durable caption rich_text.
type FileBlockData struct {
	Type       string         `json:"type"`
	File       *HostedFile    `json:"file,omitempty"`
	FileUpload *FileUploadRef `json:"file_upload,omitempty"`
	Name       string         `json:"name,omitempty"`
	Caption    []RichTextItem `json:"caption,omitempty"`
}

// CalloutBlockData is the callout payload on a Notion callout block.
type CalloutBlockData struct {
	RichText []RichTextItem `json:"rich_text,omitempty"`
}

// BlockRecord is the block representation returned by GET /v1/blocks/{id}/children.
type BlockRecord struct {
	ID      string            `json:"id"`
	Type    string            `json:"type"`
	File    *FileBlockData    `json:"file,omitempty"`
	Callout *CalloutBlockData `json:"callout,omitempty"`
}

// CreateFileUploadRequest is the payload for POST /v1/file_uploads.
type CreateFileUploadRequest struct {
	Mode        string `json:"mode"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
}

// FileUploadResponse is the response returned by Notion File Upload endpoints.
type FileUploadResponse struct {
	ID        string `json:"id"`
	Status    string `json:"status,omitempty"`
	UploadURL string `json:"upload_url,omitempty"`
}

// CreatePage calls POST /v1/pages (non-idempotent: retries ONLY on explicit 429).
func (c *NotionClient) CreatePage(ctx context.Context, req CreatePageRequest) (PageResponse, error) {
	var resp PageResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/pages", req, false, &resp); err != nil {
		return PageResponse{}, err
	}
	if resp.ID == "" {
		return PageResponse{}, errors.New("notion create page returned empty page id")
	}
	return resp, nil
}

// GetPage calls GET /v1/pages/{pageID} (idempotent).
func (c *NotionClient) GetPage(ctx context.Context, pageID string) (PageRecord, error) {
	if strings.TrimSpace(pageID) == "" {
		return PageRecord{}, errors.New("page id must not be empty")
	}
	var resp PageRecord
	if err := c.doJSON(ctx, http.MethodGet, "/v1/pages/"+pageID, nil, true, &resp); err != nil {
		return PageRecord{}, err
	}
	return resp, nil
}

// UpdatePage calls PATCH /v1/pages/{pageID} (idempotent).
func (c *NotionClient) UpdatePage(ctx context.Context, pageID string, req UpdatePageRequest) (PageResponse, error) {
	if strings.TrimSpace(pageID) == "" {
		return PageResponse{}, errors.New("page id must not be empty")
	}
	var resp PageResponse
	if err := c.doJSON(ctx, http.MethodPatch, "/v1/pages/"+pageID, req, true, &resp); err != nil {
		return PageResponse{}, err
	}
	return resp, nil
}

// GetDatabase calls GET /v1/databases/{databaseID} (idempotent) for schema preflight.
func (c *NotionClient) GetDatabase(ctx context.Context, databaseID string) (DatabaseRecord, error) {
	if strings.TrimSpace(databaseID) == "" {
		return DatabaseRecord{}, errors.New("database id must not be empty")
	}
	var resp DatabaseRecord
	if err := c.doJSON(ctx, http.MethodGet, "/v1/databases/"+databaseID, nil, true, &resp); err != nil {
		return DatabaseRecord{}, err
	}
	return resp, nil
}

// QueryDatabase calls POST /v1/databases/{databaseID}/query (read-only/idempotent),
// following pagination cursors until all matching pages are collected.
func (c *NotionClient) QueryDatabase(ctx context.Context, databaseID string, filter map[string]any) ([]PageRecord, error) {
	if strings.TrimSpace(databaseID) == "" {
		return nil, errors.New("database id must not be empty")
	}
	var all []PageRecord
	cursor := ""
	for {
		payload := map[string]any{}
		if len(filter) > 0 {
			payload["filter"] = filter
		}
		if cursor != "" {
			payload["start_cursor"] = cursor
		}
		var resp struct {
			Results    []PageRecord `json:"results"`
			HasMore    bool         `json:"has_more"`
			NextCursor string       `json:"next_cursor"`
		}
		if err := c.doJSON(ctx, http.MethodPost, "/v1/databases/"+databaseID+"/query", payload, true, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Results...)
		if !resp.HasMore || resp.NextCursor == "" {
			break
		}
		cursor = resp.NextCursor
	}
	return all, nil
}

// ListBlockChildren calls GET /v1/blocks/{blockID}/children (idempotent),
// following pagination cursors until all child blocks are collected.
func (c *NotionClient) ListBlockChildren(ctx context.Context, blockID string) ([]BlockRecord, error) {
	if strings.TrimSpace(blockID) == "" {
		return nil, errors.New("block id must not be empty")
	}
	var all []BlockRecord
	cursor := ""
	for {
		path := "/v1/blocks/" + blockID + "/children"
		if cursor != "" {
			path += "?start_cursor=" + url.QueryEscape(cursor)
		}
		var resp struct {
			Results    []BlockRecord `json:"results"`
			HasMore    bool          `json:"has_more"`
			NextCursor string        `json:"next_cursor"`
		}
		if err := c.doJSON(ctx, http.MethodGet, path, nil, true, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Results...)
		if !resp.HasMore || resp.NextCursor == "" {
			break
		}
		cursor = resp.NextCursor
	}
	return all, nil
}

// AppendBlockChildren calls PATCH /v1/blocks/{blockID}/children (non-idempotent:
// retries ONLY on explicit 429), automatically chunking into batches of at most 100 blocks.
func (c *NotionClient) AppendBlockChildren(ctx context.Context, blockID string, children []any) error {
	if len(children) == 0 {
		return nil
	}
	if strings.TrimSpace(blockID) == "" {
		return errors.New("block id must not be empty")
	}
	for start := 0; start < len(children); start += maxBlocksPerAppend {
		end := start + maxBlocksPerAppend
		if end > len(children) {
			end = len(children)
		}
		payload := map[string]any{"children": children[start:end]}
		if err := c.doJSON(ctx, http.MethodPatch, "/v1/blocks/"+blockID+"/children", payload, false, nil); err != nil {
			return err
		}
	}
	return nil
}

// CreateFileUpload initiates a single-part upload via POST /v1/file_uploads
// (non-idempotent: retries ONLY on explicit 429).
func (c *NotionClient) CreateFileUpload(ctx context.Context, req CreateFileUploadRequest) (FileUploadResponse, error) {
	if req.Mode == "" {
		req.Mode = "single_part"
	}
	var resp FileUploadResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/file_uploads", req, false, &resp); err != nil {
		return FileUploadResponse{}, err
	}
	if resp.ID == "" {
		return FileUploadResponse{}, errors.New("notion create file upload returned empty id")
	}
	return resp, nil
}

// SendFileUpload uploads file bytes via POST /v1/file_uploads/{uploadID}/send
// (non-idempotent: retries ONLY on explicit 429).
func (c *NotionClient) SendFileUpload(ctx context.Context, uploadID, filename, contentType string, data []byte) (FileUploadResponse, error) {
	if strings.TrimSpace(uploadID) == "" {
		return FileUploadResponse{}, errors.New("file upload id must not be empty")
	}
	if strings.TrimSpace(filename) == "" {
		filename = "attachment.bin"
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	h.Set("Content-Type", contentType)
	part, err := writer.CreatePart(h)
	if err != nil {
		return FileUploadResponse{}, fmt.Errorf("create multipart file part: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return FileUploadResponse{}, fmt.Errorf("write multipart file bytes: %w", err)
	}
	if err := writer.Close(); err != nil {
		return FileUploadResponse{}, fmt.Errorf("close multipart writer: %w", err)
	}

	bodyBytes := buf.Bytes()
	mpContentType := writer.FormDataContentType()

	var resp FileUploadResponse
	if err := c.doWithRetry(ctx, http.MethodPost, "/v1/file_uploads/"+uploadID+"/send", mpContentType, bodyBytes, false, &resp); err != nil {
		return FileUploadResponse{}, err
	}
	return resp, nil
}

// UploadFile performs the two-step Notion File Upload flow (create + send)
// and returns the uploaded Notion file_upload ID.
func (c *NotionClient) UploadFile(ctx context.Context, filename, contentType string, data []byte) (string, error) {
	created, err := c.CreateFileUpload(ctx, CreateFileUploadRequest{
		Mode:        "single_part",
		Filename:    filename,
		ContentType: contentType,
	})
	if err != nil {
		return "", fmt.Errorf("create file upload %q: %w", filename, err)
	}
	if _, err := c.SendFileUpload(ctx, created.ID, filename, contentType, data); err != nil {
		return "", fmt.Errorf("send file upload %q (%s): %w", filename, created.ID, err)
	}
	return created.ID, nil
}

func (c *NotionClient) doJSON(ctx context.Context, method, path string, reqBody any, idempotent bool, out any) error {
	var bodyBytes []byte
	if reqBody != nil {
		var err error
		bodyBytes, err = json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal notion request %s %s: %w", method, path, err)
		}
	}
	return c.doWithRetry(ctx, method, path, "application/json", bodyBytes, idempotent, out)
}

func (c *NotionClient) doWithRetry(ctx context.Context, method, path, contentType string, bodyBytes []byte, idempotent bool, out any) error {
	reqURL := c.baseURL + path

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}

		req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
		if err != nil {
			return fmt.Errorf("build notion request %s %s: %w", method, path, err)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Notion-Version", c.notionVersion)
		if contentType != "" && len(bodyBytes) > 0 {
			req.Header.Set("Content-Type", contentType)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Non-idempotent writes must NEVER blindly retry on transport errors
			// (the server may have already persisted the write before the drop).
			if !idempotent || attempt == c.maxRetries {
				return fmt.Errorf("notion %s %s failed after %d attempt(s): %w", method, path, attempt+1, err)
			}
			if waitErr := sleepWithContext(ctx, c.backoffDuration(attempt)); waitErr != nil {
				return waitErr
			}
			continue
		}

		respBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !idempotent || attempt == c.maxRetries {
				return fmt.Errorf("read notion response %s %s: %w", method, path, readErr)
			}
			if waitErr := sleepWithContext(ctx, c.backoffDuration(attempt)); waitErr != nil {
				return waitErr
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(respBytes) > 0 {
				if err := json.Unmarshal(respBytes, out); err != nil {
					return fmt.Errorf("decode notion response %s %s: %w", method, path, err)
				}
			}
			return nil
		}

		apiErr := parseAPIError(resp.StatusCode, resp.Header.Get("Retry-After"), respBytes)
		// Explicit 429 Too Many Requests is a pre-execution rejection and safe to retry.
		// Ambiguous 5xx responses are ONLY retried for idempotent operations.
		canRetry := apiErr.StatusCode == http.StatusTooManyRequests || (idempotent && apiErr.StatusCode >= 500)
		if !canRetry || attempt == c.maxRetries {
			return apiErr
		}

		delay := c.backoffDuration(attempt)
		if apiErr.StatusCode == http.StatusTooManyRequests && apiErr.RetryAfter > 0 {
			delay = apiErr.RetryAfter
		}
		if waitErr := sleepWithContext(ctx, delay); waitErr != nil {
			return waitErr
		}
	}

	return fmt.Errorf("notion %s %s exhausted retries", method, path)
}

func (c *NotionClient) backoffDuration(attempt int) time.Duration {
	shift := attempt
	if shift > 6 {
		shift = 6
	}
	return c.baseBackoff << shift
}

func parseAPIError(statusCode int, retryAfterHeader string, body []byte) *APIError {
	apiErr := &APIError{
		StatusCode: statusCode,
		RetryAfter: parseRetryAfter(retryAfterHeader),
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && (payload.Code != "" || payload.Message != "") {
		apiErr.Code = payload.Code
		apiErr.Message = payload.Message
	} else {
		apiErr.Message = strings.TrimSpace(string(body))
	}
	return apiErr
}

func parseRetryAfter(raw string) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(trimmed, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	if ts, err := http.ParseTime(trimmed); err == nil {
		if d := time.Until(ts); d > 0 {
			return d
		}
	}
	return 0
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
