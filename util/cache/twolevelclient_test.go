package cache

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two controllers share one external cache (Redis) and each has its own in-memory layer.
// When another controller overwrites a key, a later Set of the value this controller wrote
// earlier must still reach the external cache.
func TestTwoLevelClient_SetAfterKeyOverwrittenByAnotherClient(t *testing.T) {
	t.Parallel()
	external := NewInMemoryCache(time.Hour) // stands in for Redis
	controllerA := NewTwoLevelClient(external, time.Hour)
	controllerB := NewTwoLevelClient(external, time.Hour)
	key := "app|resources-tree|my-app"

	// App is on cluster B: B writes its tree.
	require.NoError(t, controllerB.Set(&Item{Key: key, Object: &foo{Bar: "healthy"}}))
	// App moves to cluster A: A overwrites the key with its tree.
	require.NoError(t, controllerA.Set(&Item{Key: key, Object: &foo{Bar: "suspended"}}))
	// App moves back to B: B drops its local copy because another controller may have written the key.
	controllerB.InvalidateLocal(key)
	// B computes the same tree it wrote before.
	require.NoError(t, controllerB.Set(&Item{Key: key, Object: &foo{Bar: "healthy"}}))

	got := &foo{}
	require.NoError(t, external.Get(key, got))
	assert.Equal(t, "healthy", got.Bar)
}

// countingCache counts writes to the external cache so tests can tell a skipped Set from a write-through.
// When failNext is set, the next write fails without storing the item.
type countingCache struct {
	*InMemoryCache
	setCalls int
	failNext bool
}

func (c *countingCache) Set(item *Item) error {
	c.setCalls++
	if c.failNext {
		c.failNext = false
		return errors.New("connection reset by peer")
	}
	return c.InMemoryCache.Set(item)
}

// An identical Set of an entry with less than half of its expiration left writes through and restamps both tiers.
func TestTwoLevelClient_IdenticalSetRefreshesTTLs(t *testing.T) {
	t.Parallel()
	external := &countingCache{InMemoryCache: NewInMemoryCache(time.Hour)}
	client := NewTwoLevelClient(external, time.Hour)
	key := "app|managed-resources|my-app"

	// Both tiers hold the value as if Set wrote it 40 minutes ago with a 1h expiration.
	aged := &Item{Key: key, Object: &foo{Bar: "stable"}, CacheActionOpts: CacheActionOpts{Expiration: 20 * time.Minute}}
	require.NoError(t, external.InMemoryCache.Set(aged))
	require.NoError(t, client.inMemoryCache.Set(aged))

	require.NoError(t, client.Set(&Item{Key: key, Object: &foo{Bar: "stable"}, CacheActionOpts: CacheActionOpts{Expiration: time.Hour}}))
	assert.Equal(t, 1, external.setCalls, "identical Set past half of the expiration must write through")

	for name, tier := range map[string]*InMemoryCache{"in-memory": client.inMemoryCache, "external": external.InMemoryCache} {
		expiresAt, err := tier.GetExpiration(key)
		require.NoError(t, err)
		assert.Greater(t, time.Until(expiresAt), 30*time.Minute, "%s TTL was not refreshed", name)
	}
}

// After a failed external write, the next identical Set writes through instead of trusting the in-memory entry.
func TestTwoLevelClient_IdenticalSetRetriesFailedExternalWrite(t *testing.T) {
	t.Parallel()
	external := &countingCache{InMemoryCache: NewInMemoryCache(time.Hour), failNext: true}
	client := NewTwoLevelClient(external, time.Hour)
	key := "app|managed-resources|my-app"
	item := &Item{Key: key, Object: &foo{Bar: "stable"}, CacheActionOpts: CacheActionOpts{Expiration: time.Hour}}

	require.Error(t, client.Set(item))
	require.NoError(t, client.Set(item))
	assert.Equal(t, 2, external.setCalls, "identical Set after a failed external write must write through")
	assert.NoError(t, external.Get(key, &foo{}))
}

// While an entry is younger than half of its expiration, or has no per-item expiration, an identical Set skips the external cache.
func TestTwoLevelClient_IdenticalSetWithinFreshWindowSkipsExternalWrite(t *testing.T) {
	t.Parallel()
	external := &countingCache{InMemoryCache: NewInMemoryCache(time.Hour)}
	client := NewTwoLevelClient(external, time.Hour)
	key := "app|managed-resources|my-app"

	item := &Item{Key: key, Object: &foo{Bar: "stable"}, CacheActionOpts: CacheActionOpts{Expiration: time.Hour}}
	require.NoError(t, client.Set(item))
	require.NoError(t, client.Set(item))
	require.NoError(t, client.Set(item))
	assert.Equal(t, 1, external.setCalls, "identical Sets within the fresh window must not hit the external cache")

	// Items without a per-item expiration always skip identical Sets.
	noExpiry := &Item{Key: "no-expiry", Object: &foo{Bar: "stable"}}
	require.NoError(t, client.Set(noExpiry))
	require.NoError(t, client.Set(noExpiry))
	assert.Equal(t, 2, external.setCalls, "identical Sets without per-item expiration must not hit the external cache")
}

// A changed value must always be written through immediately, fresh or not.
func TestTwoLevelClient_ChangedValueWritesThrough(t *testing.T) {
	t.Parallel()
	external := &countingCache{InMemoryCache: NewInMemoryCache(time.Hour)}
	client := NewTwoLevelClient(external, time.Hour)
	key := "app|managed-resources|my-app"

	require.NoError(t, client.Set(&Item{Key: key, Object: &foo{Bar: "v1"}, CacheActionOpts: CacheActionOpts{Expiration: time.Hour}}))
	require.NoError(t, client.Set(&Item{Key: key, Object: &foo{Bar: "v2"}, CacheActionOpts: CacheActionOpts{Expiration: time.Hour}}))
	assert.Equal(t, 2, external.setCalls)

	got := &foo{}
	require.NoError(t, external.Get(key, got))
	assert.Equal(t, "v2", got.Bar)
}

// The first identical Set after Get loads an entry from the external cache writes through, even when the
// in-memory default expiration leaves the read-through entry more than half of the item expiration.
func TestTwoLevelClient_ReadThroughDoesNotTrustExternalTTL(t *testing.T) {
	t.Parallel()
	external := &countingCache{InMemoryCache: NewInMemoryCache(time.Hour)}
	client := NewTwoLevelClient(external, time.Hour)
	key := "app|managed-resources|my-app"
	item := &Item{Key: key, Object: &foo{Bar: "stable"}, CacheActionOpts: CacheActionOpts{Expiration: 15 * time.Minute}}

	// The value exists only in the external cache, eg after the controller restarts.
	require.NoError(t, external.InMemoryCache.Set(item))
	require.NoError(t, client.Get(key, &foo{}))
	require.NoError(t, client.Set(item))
	require.NoError(t, client.Set(item))

	assert.Equal(t, 1, external.setCalls)
}
