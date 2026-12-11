package security

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MediaBucketSeconds defines the 15-minute time bucket used for browser-cacheable HMAC URLs.
	MediaBucketSeconds int64 = 900
	// MediaBucketHorizon shifts expiry 3 buckets ahead (valid for 30-45 minutes depending on offset).
	MediaBucketHorizon int64 = 3
)

var (
	ErrInvalidMediaToken = errors.New("invalid media token")
	ErrExpiredMediaToken = errors.New("expired media token")
	ErrInvalidObjectKey  = errors.New("invalid tenant object key")
)

// MediaClaims represent the stateless authenticated payload embedded in a signed /media/{token} URL.
type MediaClaims struct {
	KeyID     string `json:"k"`
	TenantID  string `json:"t"`
	ObjectKey string `json:"o"`
	Purpose   string `json:"p"`
	ExpBucket int64  `json:"e"`
}

// MediaSigner issues and verifies stateless time-bucketed HMAC-SHA256 media URL tokens.
// Verification requires zero database access and strictly uses constant-time hmac.Equal.
type MediaSigner struct {
	keyID  string
	secret []byte
	// Optional rotated secondary keys mapped by kid for seamless key rotation.
	verifyKeys map[string][]byte
}

func NewMediaSigner(keyID, secret string) *MediaSigner {
	if keyID == "" {
		keyID = "k1"
	}
	sec := []byte(secret)
	return &MediaSigner{
		keyID:      keyID,
		secret:     sec,
		verifyKeys: map[string][]byte{keyID: sec},
	}
}

// ComputeExpBucket returns a deterministic expiration timestamp quantized to 15-minute buckets
// yielding a validity window of 30 to 45 minutes so browsers get cache hits across refreshes.
func ComputeExpBucket(now time.Time) int64 {
	bucket := now.Unix() / MediaBucketSeconds
	return (bucket + MediaBucketHorizon) * MediaBucketSeconds
}

// Sign creates a stateless HMAC-SHA256 signed token for an object strictly scoped to tenantID.
func (s *MediaSigner) Sign(tenantID, objectKey, purpose string, now time.Time) (string, int64, error) {
	if err := ValidateTenantObjectKey(tenantID, objectKey); err != nil {
		return "", 0, err
	}
	if strings.ContainsAny(tenantID+purpose+s.keyID, "|\r\n") {
		return "", 0, ErrInvalidMediaToken
	}
	expBucket := ComputeExpBucket(now)
	claims := MediaClaims{
		KeyID:     s.keyID,
		TenantID:  tenantID,
		ObjectKey: objectKey,
		Purpose:   purpose,
		ExpBucket: expBucket,
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", 0, err
	}
	mac := computeMediaMAC(s.secret, claims)
	token := base64.RawURLEncoding.EncodeToString(payloadBytes) + "." + base64.RawURLEncoding.EncodeToString(mac)
	return token, expBucket, nil
}

// Verify validates signature (constant-time hmac.Equal), expiry, and tenant object key prefix
// without touching any database or external state.
func (s *MediaSigner) Verify(token string, now time.Time) (MediaClaims, error) {
	var zero MediaClaims
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return zero, ErrInvalidMediaToken
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return zero, ErrInvalidMediaToken
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(sigBytes) != sha256.Size {
		return zero, ErrInvalidMediaToken
	}

	var claims MediaClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return zero, ErrInvalidMediaToken
	}
	key, ok := s.verifyKeys[claims.KeyID]
	if !ok {
		return zero, ErrInvalidMediaToken
	}

	expectedMAC := computeMediaMAC(key, claims)
	if !hmac.Equal(sigBytes, expectedMAC) {
		return zero, ErrInvalidMediaToken
	}
	if !now.Before(time.Unix(claims.ExpBucket, 0)) {
		return zero, ErrExpiredMediaToken
	}
	if err := ValidateTenantObjectKey(claims.TenantID, claims.ObjectKey); err != nil {
		return zero, err
	}
	return claims, nil
}

func computeMediaMAC(secret []byte, c MediaClaims) []byte {
	canonical := c.KeyID + "|" + c.TenantID + "|" + c.ObjectKey + "|" + c.Purpose + "|" + strconv.FormatInt(c.ExpBucket, 10)
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(canonical))
	return h.Sum(nil)
}

// ValidateTenantObjectKey enforces the strict t/<tenant_id>/... prefix and blocks path traversal.
func ValidateTenantObjectKey(tenantID, objectKey string) error {
	if tenantID == "" || strings.ContainsAny(tenantID, "/\\.\x00 ") {
		return ErrInvalidObjectKey
	}
	prefix := "t/" + tenantID + "/"
	if !strings.HasPrefix(objectKey, prefix) || len(objectKey) <= len(prefix) {
		return ErrInvalidObjectKey
	}
	if strings.Contains(objectKey, "\\") || strings.Contains(objectKey, "\x00") {
		return ErrInvalidObjectKey
	}
	for _, seg := range strings.Split(objectKey, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ErrInvalidObjectKey
		}
	}
	return nil
}

// GenerateToken generates a cryptographically random bearer token and its SHA-256 hex hash.
func GenerateToken(prefix string) (raw string, hashHex string, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return "", "", err
	}
	raw = prefix + base64.RawURLEncoding.EncodeToString(b)
	return raw, HashToken(raw), nil
}

// HashToken returns the SHA-256 hex digest of a token/API key for database storage.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeEqual compares two strings in constant time.
func ConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// HashPassword produces an iterated salted PBKDF2-HMAC-SHA256 password hash using Go stdlib crypto/pbkdf2.
func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const iterations = 210000
	dk, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2_sha256$%d$%s$%s", iterations, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword verifies a password against a HashPassword digest in constant time.
func VerifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" {
		return false
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < 1000 || iters > 500000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) != sha256.Size {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iters, sha256.Size)
	if err != nil {
		return false
	}
	return hmac.Equal(got, want)
}

// TenantRateLimiter implements a bounded-memory per-tenant token bucket limiter.
type TenantRateLimiter struct {
	mu            sync.Mutex
	rate          float64 // tokens per second
	burst         float64
	maxBuckets    int
	sweepInterval time.Duration
	lastSweep     time.Time
	buckets       map[string]*tokenBucket
	nowFunc       func() time.Time
}

type tokenBucket struct {
	tokens   float64
	lastSeen time.Time
}

func NewTenantRateLimiter(ratePerSec, burst float64) *TenantRateLimiter {
	return &TenantRateLimiter{
		rate:          ratePerSec,
		burst:         burst,
		maxBuckets:    4096,
		sweepInterval: 30 * time.Second,
		buckets:       make(map[string]*tokenBucket),
		nowFunc:       time.Now,
	}
}

// Allow checks if key (typically tenant_id or client IP) has at least 1 token available.
func (l *TenantRateLimiter) Allow(key string) bool {
	if l == nil || l.rate <= 0 {
		return true
	}
	now := l.nowFunc()
	l.mu.Lock()
	defer l.mu.Unlock()

	maxB := l.maxBuckets
	if maxB <= 0 {
		maxB = 4096
	}
	sweepInt := l.sweepInterval
	if sweepInt <= 0 {
		sweepInt = 30 * time.Second
	}

	// Periodic sweep at most once per sweepInterval to avoid O(N) scan on every hot request.
	if len(l.buckets) >= maxB && (l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= sweepInt) {
		cutoff := now.Add(-10 * time.Minute)
		for k, b := range l.buckets {
			if b.lastSeen.Before(cutoff) {
				delete(l.buckets, k)
			}
		}
		l.lastSweep = now
	}

	b, ok := l.buckets[key]
	if !ok {
		// Bounded O(1) eviction if still at capacity under high-cardinality traffic.
		if len(l.buckets) >= maxB {
			const evictBatch = 32
			evicted := 0
			cutoff := now.Add(-10 * time.Minute)
			for k, cand := range l.buckets {
				if cand.lastSeen.Before(cutoff) {
					delete(l.buckets, k)
					evicted++
					if evicted >= evictBatch {
						break
					}
				}
			}
			// If all sampled entries are hot, evict a small bounded count to preserve memory cap.
			if len(l.buckets) >= maxB {
				const maxDrop = 8
				dropped := 0
				for k := range l.buckets {
					delete(l.buckets, k)
					dropped++
					if dropped >= maxDrop {
						break
					}
				}
			}
		}
		l.buckets[key] = &tokenBucket{tokens: l.burst - 1, lastSeen: now}
		return true
	}
	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	b.lastSeen = now
	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}
