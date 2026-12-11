package security

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMediaSignerTimeBucketingAndVerification(t *testing.T) {
	signer := NewMediaSigner("k1", "super-strong-hmac-secret-at-least-32-bytes!")
	t0 := time.Unix(1700000100, 0) // inside bucket 1888889
	t1 := t0.Add(4 * time.Minute)  // same 15-minute bucket

	tok0, exp0, err := signer.Sign("ten_a", "t/ten_a/assets/a1/work.jpg", "work", t0)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}
	tok1, exp1, err := signer.Sign("ten_a", "t/ten_a/assets/a1/work.jpg", "work", t1)
	if err != nil {
		t.Fatalf("Sign t1 failed: %v", err)
	}
	if tok0 != tok1 || exp0 != exp1 {
		t.Fatalf("expected identical tokens within same 15-minute bucket for browser caching")
	}
	ttl := exp0 - t0.Unix()
	if ttl < 30*60 || ttl > 45*60 {
		t.Fatalf("expected TTL between 30 and 45 minutes, got %d seconds", ttl)
	}

	// Valid verification
	claims, err := signer.Verify(tok0, t0.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if claims.TenantID != "ten_a" || claims.ObjectKey != "t/ten_a/assets/a1/work.jpg" || claims.Purpose != "work" {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	// Tampered signature rejected without DB access
	parts := strings.Split(tok0, ".")
	tampered := parts[0] + ".AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if _, err := signer.Verify(tampered, t0); !errors.Is(err, ErrInvalidMediaToken) {
		t.Fatalf("expected ErrInvalidMediaToken for tampered sig, got %v", err)
	}

	// Wrong secret rejected
	otherSigner := NewMediaSigner("k1", "different-secret-key-at-least-32-bytes-long!")
	if _, err := otherSigner.Verify(tok0, t0); !errors.Is(err, ErrInvalidMediaToken) {
		t.Fatalf("expected ErrInvalidMediaToken for wrong key, got %v", err)
	}

	// Exact expiry boundary (now == exp) and post-expiry rejected
	if _, err := signer.Verify(tok0, time.Unix(exp0, 0)); !errors.Is(err, ErrExpiredMediaToken) {
		t.Fatalf("expected ErrExpiredMediaToken at exact expiry boundary, got %v", err)
	}
	if _, err := signer.Verify(tok0, time.Unix(exp0+1, 0)); !errors.Is(err, ErrExpiredMediaToken) {
		t.Fatalf("expected ErrExpiredMediaToken after expiry, got %v", err)
	}

	// Cross-tenant or path-traversal key rejected at Sign time
	if _, _, err := signer.Sign("ten_a", "t/ten_b/assets/a1/work.jpg", "work", t0); !errors.Is(err, ErrInvalidObjectKey) {
		t.Fatalf("expected ErrInvalidObjectKey for cross-tenant prefix, got %v", err)
	}
	if _, _, err := signer.Sign("ten_a", "t/ten_a/assets/../secret.jpg", "work", t0); !errors.Is(err, ErrInvalidObjectKey) {
		t.Fatalf("expected ErrInvalidObjectKey for traversal, got %v", err)
	}
}

func TestPasswordAndTokenHelpers(t *testing.T) {
	hash, err := HashPassword("kroma-darkroom-42")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "pbkdf2_sha256$210000$") {
		t.Fatalf("expected pbkdf2_sha256$210000$ prefix, got %s", hash)
	}
	if !VerifyPassword("kroma-darkroom-42", hash) {
		t.Fatalf("expected valid password verification")
	}
	if VerifyPassword("wrong-password", hash) {
		t.Fatalf("expected wrong password rejection")
	}

	raw, h, err := GenerateToken("kr_")
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if !strings.HasPrefix(raw, "kr_") || HashToken(raw) != h {
		t.Fatalf("token/hash mismatch")
	}
}

func TestTenantRateLimiter(t *testing.T) {
	lim := NewTenantRateLimiter(2, 2)
	now := time.Unix(1700000000, 0)
	lim.nowFunc = func() time.Time { return now }

	if !lim.Allow("ten_1") || !lim.Allow("ten_1") {
		t.Fatalf("expected initial burst of 2 to pass")
	}
	if lim.Allow("ten_1") {
		t.Fatalf("expected 3rd immediate request to be rate limited")
	}
	// Another tenant is isolated
	if !lim.Allow("ten_2") {
		t.Fatalf("expected ten_2 to have independent bucket")
	}
	// After 0.6s, 1.2 tokens replenished
	now = now.Add(600 * time.Millisecond)
	if !lim.Allow("ten_1") {
		t.Fatalf("expected token replenishment after 600ms")
	}
}
