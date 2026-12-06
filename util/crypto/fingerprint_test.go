package crypto

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCacheScopeFingerprintBuilder_DeterministicAndIsolated(t *testing.T) {
	t.Parallel()

	var b1 CacheScopeFingerprintBuilder
	b1.WriteString("https")
	b1.WriteString("user-a")
	b1.WriteString("pass-a")
	b1.WriteBytes([]byte("cert-a"))
	b1.WriteBool(true)
	b1.WriteInt64(42)

	var b2 CacheScopeFingerprintBuilder
	b2.WriteString("https")
	b2.WriteString("user-a")
	b2.WriteString("pass-a")
	b2.WriteBytes([]byte("cert-a"))
	b2.WriteBool(true)
	b2.WriteInt64(42)

	d1 := b1.Sum()
	d2 := b2.Sum()
	assert.Len(t, d1, 64)
	assert.Equal(t, d1, d2, "identical fields must derive identical fingerprints")

	// Length prefixing must prevent delimiter-collision attacks between adjacent fields.
	var c1 CacheScopeFingerprintBuilder
	c1.WriteString("ab")
	c1.WriteString("c")

	var c2 CacheScopeFingerprintBuilder
	c2.WriteString("a")
	c2.WriteString("bc")

	assert.NotEqual(t, c1.Sum(), c2.Sum(), "different field boundaries must produce distinct fingerprints")
}

func TestCacheScopeFingerprintCache_MemoizationAndBoundedEviction(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	cache := newCacheScopeFingerprintCache(2, func(encoded string) string {
		calls.Add(1)
		return "derived:" + encoded
	})

	assert.Equal(t, "derived:k1", cache.getOrDerive("k1"))
	assert.Equal(t, "derived:k1", cache.getOrDerive("k1"))
	assert.Equal(t, int32(1), calls.Load(), "repeated lookups must hit in-memory cache")

	assert.Equal(t, "derived:k2", cache.getOrDerive("k2"))
	assert.Equal(t, int32(2), calls.Load())

	// Adding a third distinct key must evict the oldest entry (k1) while keeping k2.
	assert.Equal(t, "derived:k3", cache.getOrDerive("k3"))
	assert.Equal(t, int32(3), calls.Load())
	assert.Len(t, cache.entries, 2)

	assert.Equal(t, "derived:k2", cache.getOrDerive("k2"))
	assert.Equal(t, int32(3), calls.Load(), "k2 should still be cached")

	assert.Equal(t, "derived:k1", cache.getOrDerive("k1"))
	assert.Equal(t, int32(4), calls.Load(), "evicted key k1 should be recomputed")
	assert.Len(t, cache.entries, 2)
}

func TestCacheScopeFingerprintCache_ConcurrentAccess(t *testing.T) {
	t.Parallel()

	cache := newCacheScopeFingerprintCache(16, func(encoded string) string {
		return "derived:" + encoded
	})

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 64 {
				key := fmt.Sprintf("key-%d", (worker+i)%24)
				got := cache.getOrDerive(key)
				require.Equal(t, "derived:"+key, got)
			}
		}(g)
	}
	wg.Wait()

	assert.LessOrEqual(t, len(cache.entries), 16)
}
