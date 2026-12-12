package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"kroma/server/internal/security"
)

var (
	ErrNotFound = errors.New("object not found")
)

// ObjectStore abstracts multi-tenant binary storage with strict t/<tenant_id>/ isolation.
type ObjectStore interface {
	Put(ctx context.Context, tenantID, key string, r io.Reader) (int64, error)
	PutBytes(ctx context.Context, tenantID, key string, data []byte) (int64, error)
	PutFile(ctx context.Context, tenantID, key, srcPath string) (int64, error)
	Open(ctx context.Context, tenantID, key string) (io.ReadCloser, int64, error)
	ReadBytes(ctx context.Context, tenantID, key string) ([]byte, error)
	CopyToPath(ctx context.Context, tenantID, key, dstPath string) error
	Delete(ctx context.Context, tenantID, key string) error
	Exists(ctx context.Context, tenantID, key string) (bool, error)
	LocalPath(tenantID, key string) (string, error)
}

// LocalFS implements ObjectStore on the local filesystem with atomic rename writes
// and strict traversal prevention.
type LocalFS struct {
	root string
}

func NewLocalFS(rootDir string) (*LocalFS, error) {
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, err
	}
	return &LocalFS{root: abs}, nil
}

func (fs *LocalFS) resolve(tenantID, key string) (string, error) {
	if err := security.ValidateTenantObjectKey(tenantID, key); err != nil {
		return "", err
	}
	rel := filepath.FromSlash(key)
	full := filepath.Join(fs.root, rel)
	cleanRoot := filepath.Clean(fs.root) + string(os.PathSeparator)
	cleanFull := filepath.Clean(full)
	if !strings.HasPrefix(cleanFull, cleanRoot) {
		return "", security.ErrInvalidObjectKey
	}
	return cleanFull, nil
}

func (fs *LocalFS) LocalPath(tenantID, key string) (string, error) {
	return fs.resolve(tenantID, key)
}

func (fs *LocalFS) Put(ctx context.Context, tenantID, key string, r io.Reader) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dst, err := fs.resolve(tenantID, key)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	n, copyErr := copyContext(ctx, tmp, r)
	closeErr := tmp.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if err := os.Chmod(tmpName, 0o640); err != nil {
		// Best-effort on Windows
		_ = err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return 0, fmt.Errorf("atomic rename: %w", err)
	}
	cleanup = false
	return n, nil
}

func (fs *LocalFS) PutBytes(ctx context.Context, tenantID, key string, data []byte) (int64, error) {
	return fs.Put(ctx, tenantID, key, bytes.NewReader(data))
}

func (fs *LocalFS) PutFile(ctx context.Context, tenantID, key, srcPath string) (int64, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return fs.Put(ctx, tenantID, key, f)
}

func (fs *LocalFS) Open(ctx context.Context, tenantID, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	full, err := fs.resolve(tenantID, key)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

func (fs *LocalFS) ReadBytes(ctx context.Context, tenantID, key string) ([]byte, error) {
	rc, _, err := fs.Open(ctx, tenantID, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func (fs *LocalFS) CopyToPath(ctx context.Context, tenantID, key, dstPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rc, _, err := fs.Open(ctx, tenantID, key)
	if err != nil {
		return err
	}
	defer rc.Close()

	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	// Write to a sibling temp file and atomically rename so an existing dstPath is never
	// truncated or corrupted if copy fails or ctx is cancelled mid-stream.
	tmp, err := os.CreateTemp(dstDir, ".tmp-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	_, copyErr := copyContext(ctx, tmp, rc)
	closeErr := tmp.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		_ = err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return fmt.Errorf("atomic copy rename: %w", err)
	}
	cleanup = false
	return nil
}

// copyContext streams from src to dst in 32 KiB chunks while observing ctx cancellation.
func copyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 32*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := dst.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
			}
			if werr != nil {
				return written, werr
			}
			if nr != nw {
				return written, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return written, nil
			}
			return written, rerr
		}
	}
}

func (fs *LocalFS) Delete(ctx context.Context, tenantID, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	full, err := fs.resolve(tenantID, key)
	if err != nil {
		return err
	}
	err = os.Remove(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (fs *LocalFS) Exists(ctx context.Context, tenantID, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	full, err := fs.resolve(tenantID, key)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(full)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// TenantKey constructs a canonical tenant-scoped object key: t/<tenant_id>/<parts...>.
func TenantKey(tenantID string, parts ...string) string {
	clean := make([]string, 0, len(parts)+2)
	clean = append(clean, "t", tenantID)
	for _, p := range parts {
		p = strings.Trim(strings.ReplaceAll(p, "\\", "/"), "/")
		if p != "" {
			clean = append(clean, p)
		}
	}
	return strings.Join(clean, "/")
}
