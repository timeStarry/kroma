package storage

import (
	"context"
	"errors"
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
