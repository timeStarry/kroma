package storage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"kroma/server/internal/security"
)

func TestLocalFSTenantIsolationAndTraversal(t *testing.T) {
	ctx := context.Background()
	fs, err := NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}

	keyA := TenantKey("ten_a", "assets", "a1", "work.jpg")
	if _, err := fs.PutBytes(ctx, "ten_a", keyA, []byte("hello-a")); err != nil {
		t.Fatalf("PutBytes: %v", err)
	}

	// Owner reads successfully
	got, err := fs.ReadBytes(ctx, "ten_a", keyA)
	if err != nil || string(got) != "hello-a" {
		t.Fatalf("ReadBytes ten_a: %q err=%v", string(got), err)
	}

	// Cross-tenant read blocked
	if _, err := fs.ReadBytes(ctx, "ten_b", keyA); !errors.Is(err, security.ErrInvalidObjectKey) {
		t.Fatalf("expected ErrInvalidObjectKey on cross-tenant read, got %v", err)
	}

	// Traversal blocked
	badKeys := []string{
		"t/ten_a/../../etc/passwd",
		"t/ten_a/assets/..\\escape",
		"assets/no_prefix.jpg",
		"t/ten_a/",
	}
	for _, bk := range badKeys {
		if _, err := fs.PutBytes(ctx, "ten_a", bk, []byte("x")); !errors.Is(err, security.ErrInvalidObjectKey) {
			t.Fatalf("expected ErrInvalidObjectKey for %q, got %v", bk, err)
		}
	}

	// Delete & Exists
	if err := fs.Delete(ctx, "ten_a", keyA); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	ok, err := fs.Exists(ctx, "ten_a", keyA)
	if err != nil || ok {
		t.Fatalf("expected deleted object not to exist: ok=%v err=%v", ok, err)
	}
}

type cancelAfterFirstReadReader struct {
	cancel context.CancelFunc
	calls  int
}

func (r *cancelAfterFirstReadReader) Read(p []byte) (int, error) {
	r.calls++
	if r.calls == 1 {
		copy(p, bytes.Repeat([]byte("A"), min(len(p), 1024)))
		r.cancel()
		return min(len(p), 1024), nil
	}
	return 0, nil
}

func TestLocalFSAtomicCopyAndContextCancelPreservesExistingFile(t *testing.T) {
	fs, err := NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}

	// 1. Mid-stream cancellation in Put MUST NOT leave destination or temp file behind
	ctx1, cancel1 := context.WithCancel(context.Background())
	key := TenantKey("ten_a", "assets", "a1", "cancel.bin")
	if _, err := fs.Put(ctx1, "ten_a", key, &cancelAfterFirstReadReader{cancel: cancel1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Put, got %v", err)
	}
	if exists, _ := fs.Exists(context.Background(), "ten_a", key); exists {
		t.Fatalf("cancelled Put should not have materialized destination object")
	}

	// 2. CopyToPath with cancelled context MUST NOT truncate existing destination file
	key2 := TenantKey("ten_a", "assets", "a1", "good.bin")
	if _, err := fs.PutBytes(context.Background(), "ten_a", key2, []byte("new-content")); err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "existing.bin")
	if err := os.WriteFile(dst, []byte("keep-original"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if err := fs.CopyToPath(ctx2, "ten_a", key2, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from CopyToPath, got %v", err)
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "keep-original" {
		t.Fatalf("cancelled CopyToPath corrupted existing destination: %q", string(got))
	}

	// 3. Normal CopyToPath atomically replaces destination
	if err := fs.CopyToPath(context.Background(), "ten_a", key2, dst); err != nil {
		t.Fatalf("CopyToPath: %v", err)
	}
	got, _ = os.ReadFile(dst)
	if string(got) != "new-content" {
		t.Fatalf("expected new-content after CopyToPath, got %q", string(got))
	}
}
