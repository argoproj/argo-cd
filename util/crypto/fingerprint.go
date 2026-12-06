package crypto

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
)

const (
	// cacheScopeKDFSalt provides fixed domain separation (>= 16 bytes for
	// NIST SP 800-132 / FIPS 140-3 compliance) so every repo-server replica
	// derives identical deterministic Redis cache keys for the same credentials.
	cacheScopeKDFSalt = "argocd-reposerver-cache-scope-v1"

	// cacheScopeKDFIterations stretches credential-scoped cache keys with
	// PBKDF2-HMAC-SHA256 to resist offline brute-force recovery from Redis keys
	// while remaining FIPS 140-3 compliant and keeping cold-miss latency modest.
	cacheScopeKDFIterations = 100_000

	cacheScopeKeyLength = 32

	// maxCacheScopeFingerprintEntries bounds the in-memory memoization table so
	// repeated RPCs for active credentials resolve in nanoseconds without
	// unbounded memory growth.
	maxCacheScopeFingerprintEntries = 1024
)

type cacheScopeFingerprintCache struct {
	mu         sync.RWMutex
	entries    map[string]string
	ring       []string
	next       int
	maxEntries int
	derive     func(encoded string) string
}

func newCacheScopeFingerprintCache(maxEntries int, derive func(encoded string) string) *cacheScopeFingerprintCache {
	return &cacheScopeFingerprintCache{
		entries:    make(map[string]string),
		maxEntries: maxEntries,
		derive:     derive,
	}
}

func (c *cacheScopeFingerprintCache) getOrDerive(encoded string) string {
	c.mu.RLock()
	if digest, ok := c.entries[encoded]; ok {
		c.mu.RUnlock()
		return digest
	}
	c.mu.RUnlock()

	digest := c.derive(encoded)

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[encoded]; ok {
		return existing
	}
	if c.maxEntries > 0 {
		if len(c.ring) < c.maxEntries {
			c.ring = append(c.ring, encoded)
		} else {
			delete(c.entries, c.ring[c.next])
			c.ring[c.next] = encoded
			c.next = (c.next + 1) % c.maxEntries
		}
		c.entries[encoded] = digest
	}
	return digest
}

func deriveCacheScopePBKDF2(encoded string) string {
	derived, err := pbkdf2.Key(sha256.New, encoded, []byte(cacheScopeKDFSalt), cacheScopeKDFIterations, cacheScopeKeyLength)
	if err != nil {
		// pbkdf2.Key only fails on invalid parameters (non-positive iterations or
		// key length, or salt < 16 bytes in FIPS mode); all constants above are valid.
		panic("crypto: unexpected pbkdf2 error: " + err.Error())
	}
	return hex.EncodeToString(derived)
}

var defaultCacheScopeFingerprintCache = newCacheScopeFingerprintCache(maxCacheScopeFingerprintEntries, deriveCacheScopePBKDF2)

// DeriveCacheScopeFingerprint returns a deterministic, non-reversible 64-char
// hex digest for credential-scoped cache keys derived with PBKDF2-HMAC-SHA256
// and memoized in a bounded in-memory cache for nanosecond hot-path lookups.
func DeriveCacheScopeFingerprint(encoded string) string {
	return defaultCacheScopeFingerprintCache.getOrDerive(encoded)
}

// CacheScopeFingerprintBuilder encodes length-prefixed credential and transport
// fields so callers can derive deterministic cache scope fingerprints without
// delimiter collisions.
type CacheScopeFingerprintBuilder struct {
	buf strings.Builder
}

// WriteString appends a length-prefixed string field to the fingerprint input.
func (b *CacheScopeFingerprintBuilder) WriteString(s string) {
	b.buf.WriteString(strconv.Itoa(len(s)))
	b.buf.WriteByte(':')
	b.buf.WriteString(s)
	b.buf.WriteByte('|')
}

// WriteBytes appends a length-prefixed byte slice field to the fingerprint input.
func (b *CacheScopeFingerprintBuilder) WriteBytes(v []byte) {
	b.buf.WriteString(strconv.Itoa(len(v)))
	b.buf.WriteByte(':')
	b.buf.Write(v)
	b.buf.WriteByte('|')
}

// WriteBool appends a length-prefixed boolean field to the fingerprint input.
func (b *CacheScopeFingerprintBuilder) WriteBool(v bool) {
	b.WriteString(strconv.FormatBool(v))
}

// WriteInt64 appends a length-prefixed int64 field to the fingerprint input.
func (b *CacheScopeFingerprintBuilder) WriteInt64(v int64) {
	b.WriteString(strconv.FormatInt(v, 10))
}

// Sum returns the derived deterministic cache scope fingerprint.
func (b *CacheScopeFingerprintBuilder) Sum() string {
	return DeriveCacheScopeFingerprint(b.buf.String())
}
