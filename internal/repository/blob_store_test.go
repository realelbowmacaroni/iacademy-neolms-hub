package repository

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalBlobStore_PutGetExistsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalBlobStore(dir)
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}

	ctx := context.Background()
	payload := []byte("%PDF-1.7 sample lecture slides")
	wantSum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(wantSum[:])
	wantKey := wantHash[:2] + "/" + wantHash + ".pdf"

	if store.Exists(ctx, wantKey) {
		t.Fatalf("expected Exists(%q) == false before Put", wantKey)
	}

	meta, err := store.Put(ctx, payload, "PDF")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if meta.SHA256 != wantHash {
		t.Fatalf("SHA256 = %q, want %q", meta.SHA256, wantHash)
	}
	if meta.StorageKey != wantKey {
		t.Fatalf("StorageKey = %q, want %q", meta.StorageKey, wantKey)
	}
	if meta.SizeBytes != int64(len(payload)) {
		t.Fatalf("SizeBytes = %d, want %d", meta.SizeBytes, len(payload))
	}

	if !store.Exists(ctx, meta.StorageKey) {
		t.Fatalf("expected Exists(%q) == true after Put", meta.StorageKey)
	}

	got, err := store.Get(ctx, meta.StorageKey)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("Get returned %q, want %q", got, payload)
	}

	// Verify 0600 permissions and no leftover temp files.
	fullPath := filepath.Join(dir, filepath.FromSlash(meta.StorageKey))
	info, err := os.Stat(fullPath)
	if err != nil {
		t.Fatalf("stat stored blob: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("blob permissions = %o, want 0600", perm)
	}

	entries, err := os.ReadDir(filepath.Dir(fullPath))
	if err != nil {
		t.Fatalf("ReadDir shard: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file in shard dir (no leftover temp files), got %d", len(entries))
	}
}

func TestLocalBlobStore_PutDedupe(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalBlobStore(dir)
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}

	ctx := context.Background()
	payload := []byte("duplicate asset bytes")

	meta1, err := store.Put(ctx, payload, ".png")
	if err != nil {
		t.Fatalf("first Put: %v", err)
	}

	fullPath := filepath.Join(dir, filepath.FromSlash(meta1.StorageKey))
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(fullPath, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	meta2, err := store.Put(ctx, payload, ".png")
	if err != nil {
		t.Fatalf("second Put: %v", err)
	}
	if meta1 != meta2 {
		t.Fatalf("meta mismatch: %+v != %+v", meta1, meta2)
	}

	info, err := os.Stat(fullPath)
	if err != nil {
		t.Fatalf("Stat after second Put: %v", err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Fatalf("expected second Put to skip rewrite (modtime changed from %v to %v)", oldTime, info.ModTime())
	}
}

func TestLocalBlobStore_PathTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalBlobStore(dir)
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}
	ctx := context.Background()

	// Create a file outside rootDir to verify traversal cannot read it.
	outsideFile := filepath.Join(filepath.Dir(dir), "outside-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err == nil {
		defer os.Remove(outsideFile)
	}

	badKeys := []string{
		"",
		".",
		"..",
		"../outside-secret.txt",
		"../../etc/passwd",
		"/etc/passwd",
		"ab/../../outside-secret.txt",
		"ab\\cd.pdf",
		"ab//cd.pdf",
		"ab/cd\x00.pdf",
	}

	for _, key := range badKeys {
		if store.Exists(ctx, key) {
			t.Errorf("Exists(%q) = true, want false", key)
		}
		if _, err := store.Get(ctx, key); !errors.Is(err, ErrInvalidStorageKey) {
			t.Errorf("Get(%q) error = %v, want ErrInvalidStorageKey", key, err)
		}
	}

	badExts := []string{
		"../pdf",
		"/pdf",
		"a/b",
		"a\\b",
		"..",
		".",
		".pdf\x00",
		".p df",
	}
	for _, ext := range badExts {
		if _, err := store.Put(ctx, []byte("x"), ext); !errors.Is(err, ErrInvalidStorageKey) {
			t.Errorf("Put with ext=%q error = %v, want ErrInvalidStorageKey", ext, err)
		}
	}
}

func TestLocalBlobStore_ContextCanceled(t *testing.T) {
	store, err := NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := store.Put(ctx, []byte("data"), ".pdf"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled err = %v, want context.Canceled", err)
	}
	if _, err := store.Get(ctx, "ab/abcdef.pdf"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled err = %v, want context.Canceled", err)
	}
	if store.Exists(ctx, "ab/abcdef.pdf") {
		t.Fatalf("Exists with canceled ctx = true, want false")
	}

	// Ensure empty rootDir is rejected.
	if _, err := NewLocalBlobStore("   "); err == nil || !strings.Contains(err.Error(), "root directory") {
		t.Fatalf("NewLocalBlobStore empty err = %v, want root directory error", err)
	}
}
