package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrInvalidStorageKey is returned when a storage key or extension is malformed or attempts path traversal.
var ErrInvalidStorageKey = errors.New("invalid storage key")

// BlobMeta describes a content-addressed blob stored in a BlobStore.
type BlobMeta struct {
	StorageKey string
	SHA256     string
	SizeBytes  int64
}

// BlobStore persists binary assets (PDFs, section cover images) keyed by content hash.
type BlobStore interface {
	Put(ctx context.Context, data []byte, ext string) (BlobMeta, error)
	Get(ctx context.Context, storageKey string) ([]byte, error)
	Exists(ctx context.Context, storageKey string) bool
}

// LocalBlobStore stores content-addressed blobs on the local filesystem under rootDir
// using a two-character sha256 shard directory: <sha256[:2]>/<sha256><ext>.
type LocalBlobStore struct {
	rootDir string
}

// NewLocalBlobStore initializes a LocalBlobStore rooted at rootDir.
func NewLocalBlobStore(rootDir string) (*LocalBlobStore, error) {
	trimmed := strings.TrimSpace(rootDir)
	if trimmed == "" {
		return nil, errors.New("blob store root directory must not be empty")
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve blob store root: %w", err)
	}
	return &LocalBlobStore{rootDir: filepath.Clean(absRoot)}, nil
}

// Put hashes data with SHA-256 and stores it atomically at <sha256[:2]>/<sha256><ext>
// with 0600 permissions. If an identical blob already exists, the write is skipped.
func (s *LocalBlobStore) Put(ctx context.Context, data []byte, ext string) (BlobMeta, error) {
	if err := ctx.Err(); err != nil {
		return BlobMeta{}, err
	}

	normExt, err := normalizeExt(ext)
	if err != nil {
		return BlobMeta{}, err
	}

	sum := sha256.Sum256(data)
	hashHex := hex.EncodeToString(sum[:])
	storageKey := fmt.Sprintf("%s/%s%s", hashHex[:2], hashHex, normExt)

	targetPath, err := s.resolvePath(storageKey)
	if err != nil {
		return BlobMeta{}, err
	}

	meta := BlobMeta{
		StorageKey: storageKey,
		SHA256:     hashHex,
		SizeBytes:  int64(len(data)),
	}

	// Dedupe: skip writing if the content-addressed file is already present.
	if info, err := os.Stat(targetPath); err == nil && !info.IsDir() {
		return meta, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return BlobMeta{}, fmt.Errorf("stat blob %s: %w", storageKey, err)
	}

	shardDir := filepath.Dir(targetPath)
	if err := os.MkdirAll(shardDir, 0o700); err != nil {
		return BlobMeta{}, fmt.Errorf("create blob shard dir: %w", err)
	}

	tmp, err := os.CreateTemp(shardDir, ".blob-*")
	if err != nil {
		return BlobMeta{}, fmt.Errorf("create temp blob file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return BlobMeta{}, fmt.Errorf("chmod temp blob file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return BlobMeta{}, fmt.Errorf("write temp blob file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return BlobMeta{}, fmt.Errorf("sync temp blob file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return BlobMeta{}, fmt.Errorf("close temp blob file: %w", err)
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		return BlobMeta{}, fmt.Errorf("rename temp blob file: %w", err)
	}
	cleanup = false

	return meta, nil
}

// Get reads the blob identified by storageKey.
func (s *LocalBlobStore) Get(ctx context.Context, storageKey string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetPath, err := s.resolvePath(storageKey)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(targetPath)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", storageKey, err)
	}
	return data, nil
}

// Exists reports whether storageKey exists as a regular file inside the store.
func (s *LocalBlobStore) Exists(ctx context.Context, storageKey string) bool {
	if ctx.Err() != nil {
		return false
	}
	targetPath, err := s.resolvePath(storageKey)
	if err != nil {
		return false
	}
	info, err := os.Stat(targetPath)
	return err == nil && !info.IsDir()
}

func (s *LocalBlobStore) resolvePath(storageKey string) (string, error) {
	if storageKey == "" || strings.ContainsRune(storageKey, '\x00') || strings.ContainsRune(storageKey, '\\') {
		return "", ErrInvalidStorageKey
	}
	if strings.HasPrefix(storageKey, "/") || filepath.IsAbs(storageKey) {
		return "", ErrInvalidStorageKey
	}
	for _, seg := range strings.Split(storageKey, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", ErrInvalidStorageKey
		}
	}

	fullPath := filepath.Clean(filepath.Join(s.rootDir, filepath.FromSlash(storageKey)))
	rel, err := filepath.Rel(s.rootDir, fullPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrInvalidStorageKey
	}
	return fullPath, nil
}

func normalizeExt(ext string) (string, error) {
	trimmed := strings.TrimSpace(ext)
	if trimmed == "" {
		return "", nil
	}
	trimmed = strings.ToLower(trimmed)
	if !strings.HasPrefix(trimmed, ".") {
		trimmed = "." + trimmed
	}
	if strings.ContainsAny(trimmed, "/\\ \t\r\n\x00") || strings.Contains(trimmed, "..") || trimmed == "." {
		return "", fmt.Errorf("%w: invalid extension %q", ErrInvalidStorageKey, ext)
	}
	return trimmed, nil
}
