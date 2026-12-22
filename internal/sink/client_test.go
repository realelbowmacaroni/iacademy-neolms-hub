package sink

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNotionClient_RetriesTransient5xxOnIdempotentCalls(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", r.Header.Get("Authorization"))
		}
		if r.Header.Get("Notion-Version") != DefaultNotionVersion {
			t.Errorf("Notion-Version = %q, want %q", r.Header.Get("Notion-Version"), DefaultNotionVersion)
		}
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"service_unavailable","message":"try again"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"page-123"}`))
	}))
	defer srv.Close()

	client, err := NewNotionClient(ClientConfig{
		BaseURL:     srv.URL,
		Token:       "test-token",
		MaxRetries:  3,
		BaseBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNotionClient: %v", err)
	}

	resp, err := client.UpdatePage(context.Background(), "page-123", UpdatePageRequest{
		Properties: map[string]any{"Name": notionTitleProp("Test")},
	})
	if err != nil {
		t.Fatalf("UpdatePage: %v", err)
	}
	if resp.ID != "page-123" {
		t.Fatalf("resp.ID = %q, want page-123", resp.ID)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

func TestNotionClient_DoesNotRetryNonIdempotentPostOn5xxOrTransportDrop(t *testing.T) {
	t.Run("5xx_no_retry", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal_server_error","message":"ambiguous failure"}`))
		}))
		defer srv.Close()

		client, err := NewNotionClient(ClientConfig{
			BaseURL:     srv.URL,
			Token:       "test-token",
			MaxRetries:  3,
			BaseBackoff: 5 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewNotionClient: %v", err)
		}

		_, err = client.CreatePage(context.Background(), CreatePageRequest{
			Parent:     PageParent{DatabaseID: "db-1"},
			Properties: map[string]any{"Name": notionTitleProp("No Blind Retry")},
		})
		if err == nil {
			t.Fatal("expected error for 500 on CreatePage")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("CreatePage attempts on 500 = %d, want 1 (must not blindly retry non-idempotent POST)", got)
		}
	})

	t.Run("transport_drop_no_retry", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		defer srv.Close()

		client, err := NewNotionClient(ClientConfig{
			BaseURL:     srv.URL,
			Token:       "test-token",
			MaxRetries:  3,
			BaseBackoff: 5 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewNotionClient: %v", err)
		}

		_, err = client.CreatePage(context.Background(), CreatePageRequest{
			Parent:     PageParent{DatabaseID: "db-1"},
			Properties: map[string]any{"Name": notionTitleProp("Dropped Conn")},
		})
		if err == nil {
			t.Fatal("expected transport error on CreatePage")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("CreatePage attempts on transport drop = %d, want 1 (must not blindly retry)", got)
		}
	})
}

func TestNotionClient_Honors429RetryAfter(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0.05")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"rate_limited","message":"slow down"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"page-429-ok"}`))
	}))
	defer srv.Close()

	client, err := NewNotionClient(ClientConfig{
		BaseURL:     srv.URL,
		Token:       "test-token",
		MaxRetries:  2,
		BaseBackoff: 1 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNotionClient: %v", err)
	}

	start := time.Now()
	resp, err := client.CreatePage(context.Background(), CreatePageRequest{
		Parent:     PageParent{DatabaseID: "db-1"},
		Properties: map[string]any{"Name": notionTitleProp("Rate Limited")},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("CreatePage: %v", err)
	}
	if resp.ID != "page-429-ok" {
		t.Fatalf("resp.ID = %q, want page-429-ok", resp.ID)
	}
	if elapsed < 40*time.Millisecond {
		t.Fatalf("elapsed = %v, expected Retry-After wait >= 40ms", elapsed)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

func TestNotionClient_DoesNotRetryNonRetryable4xx(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"validation_error","message":"bad property"}`))
	}))
	defer srv.Close()

	client, err := NewNotionClient(ClientConfig{
		BaseURL:     srv.URL,
		Token:       "test-token",
		MaxRetries:  3,
		BaseBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNotionClient: %v", err)
	}

	_, err = client.CreatePage(context.Background(), CreatePageRequest{
		Parent:     PageParent{DatabaseID: "db-1"},
		Properties: map[string]any{},
	})
	if err == nil {
		t.Fatal("expected error for 400 response")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "validation_error" {
		t.Fatalf("unexpected apiErr: %+v", apiErr)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (must not retry 400)", got)
	}
}

func TestNotionClient_ContextCancellationDuringBackoff(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"rate_limited","message":"wait"}`))
	}))
	defer srv.Close()

	client, err := NewNotionClient(ClientConfig{
		BaseURL:     srv.URL,
		Token:       "test-token",
		MaxRetries:  3,
		BaseBackoff: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewNotionClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	_, err = client.CreatePage(ctx, CreatePageRequest{
		Parent:     PageParent{DatabaseID: "db-1"},
		Properties: map[string]any{},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestNotionClient_FileUploadFlow(t *testing.T) {
	var gotFilename string
	var gotFileBytes []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/file_uploads":
			var req CreateFileUploadRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode create file upload: %v", err)
			}
			if req.Mode != "single_part" || req.Filename != "lecture1.pdf" {
				t.Errorf("unexpected create request: %+v", req)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"upload-abc","status":"pending"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/file_uploads/upload-abc/send":
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
				t.Errorf("Content-Type = %q, want multipart/form-data", r.Header.Get("Content-Type"))
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("ParseMultipartForm: %v", err)
			}
			file, header, err := r.FormFile("file")
			if err != nil {
				t.Errorf("FormFile: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer file.Close()
			gotFilename = header.Filename
			gotFileBytes, _ = io.ReadAll(file)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"upload-abc","status":"uploaded"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewNotionClient(ClientConfig{
		BaseURL:     srv.URL,
		Token:       "test-token",
		MaxRetries:  1,
		BaseBackoff: 1 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNotionClient: %v", err)
	}

	payload := []byte("%PDF-1.7 fake pdf content")
	uploadID, err := client.UploadFile(context.Background(), "lecture1.pdf", "application/pdf", payload)
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if uploadID != "upload-abc" {
		t.Fatalf("uploadID = %q, want upload-abc", uploadID)
	}
	if gotFilename != "lecture1.pdf" {
		t.Fatalf("uploaded filename = %q, want lecture1.pdf", gotFilename)
	}
	if string(gotFileBytes) != string(payload) {
		t.Fatalf("uploaded bytes = %q, want %q", string(gotFileBytes), string(payload))
	}
}
