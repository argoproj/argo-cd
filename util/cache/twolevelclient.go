package cache

import (
	"context"
	"time"

	gocache "github.com/patrickmn/go-cache"
	log "github.com/sirupsen/logrus"
)

// NewTwoLevelClient creates cache client that proxies requests to given external cache and tries to minimize
// number of requests to external client by storing cache entries in local in-memory cache.
func NewTwoLevelClient(client CacheClient, inMemoryExpiration time.Duration) *twoLevelClient {
	return &twoLevelClient{
		inMemoryCache: NewInMemoryCache(inMemoryExpiration),
		externalCache: client,
		readThrough:   gocache.New(inMemoryExpiration, time.Minute),
	}
}

type twoLevelClient struct {
	inMemoryCache *InMemoryCache
	externalCache CacheClient
	// readThrough holds keys that Get loaded from the external cache and Set has not written since.
	readThrough *gocache.Cache
}

func (c *twoLevelClient) Rename(oldKey string, newKey string, expiration time.Duration) error {
	err := c.inMemoryCache.Rename(oldKey, newKey, expiration)
	if err != nil {
		log.Warnf("Failed to move key '%s' in in-memory cache: %v", oldKey, err)
	}
	return c.externalCache.Rename(oldKey, newKey, expiration)
}

// Set stores the given value in both in-memory and external cache.
// Skip storing the value in external cache if the same value already exists in memory to avoid requesting external
// cache. The skip only applies while the in-memory entry has used less than half of the item expiration, so repeated
// Sets of a stable value keep refreshing the TTL in both tiers.
func (c *twoLevelClient) Set(item *Item) error {
	has, err := c.inMemoryCache.HasSame(item.Key, item.Object)
	if has && c.isFresh(item) {
		return nil
	}
	if err != nil {
		log.Warnf("Failed to check key '%s' in in-memory cache: %v", item.Key, err)
	}
	err = c.inMemoryCache.Set(item)
	if err != nil {
		log.Warnf("Failed to save key '%s' in in-memory cache: %v", item.Key, err)
	}
	c.readThrough.Delete(item.Key)
	err = c.externalCache.Set(item)
	if err != nil {
		// The external cache may not hold this value, so the next Set must not be skipped.
		_ = c.inMemoryCache.Delete(item.Key)
	}
	return err
}

// isFresh reports whether the in-memory entry for the item's key has used less than half of the item's expiration.
// Set stamps both tiers on every write-through and drops the in-memory entry when the external write fails, so a fresh
// in-memory entry implies the external cache entry has at least as much of its TTL left. Entries loaded by Get were
// not stamped by Set and are never fresh. Items without a per-item expiration give no basis to infer the external TTL,
// so they are always treated as fresh.
func (c *twoLevelClient) isFresh(item *Item) bool {
	expiration := item.CacheActionOpts.Expiration
	if expiration == 0 {
		return true
	}
	if _, found := c.readThrough.Get(item.Key); found {
		return false
	}
	expiresAt, err := c.inMemoryCache.GetExpiration(item.Key)
	if err != nil || expiresAt.IsZero() {
		return false
	}
	return time.Until(expiresAt) > expiration/2
}

// Get returns cache value from in-memory cache if it present. Otherwise loads it from external cache and persists
// in memory to avoid future requests to external cache.
func (c *twoLevelClient) Get(key string, obj any) error {
	err := c.inMemoryCache.Get(key, obj)
	if err == nil {
		return nil
	}

	err = c.externalCache.Get(key, obj)
	if err == nil {
		_ = c.inMemoryCache.Set(&Item{Key: key, Object: obj})
		c.readThrough.SetDefault(key, struct{}{})
	}
	return err
}

// Delete deletes cache for given key in both in-memory and external cache.
func (c *twoLevelClient) Delete(key string) error {
	err := c.inMemoryCache.Delete(key)
	if err != nil {
		return err
	}
	return c.externalCache.Delete(key)
}

// InvalidateLocal removes the key from the in-memory cache only, so the next Set of that key
// always reaches the external cache. Use it when another client may have overwritten the key
// in the external cache since this client last wrote it.
func (c *twoLevelClient) InvalidateLocal(key string) {
	_ = c.inMemoryCache.Delete(key)
}

// GetLocal reads the key from the in-memory cache only, without querying the external cache.
func (c *twoLevelClient) GetLocal(key string, obj any) error {
	return c.inMemoryCache.Get(key, obj)
}

func (c *twoLevelClient) OnUpdated(ctx context.Context, key string, callback func() error) error {
	return c.externalCache.OnUpdated(ctx, key, callback)
}

func (c *twoLevelClient) NotifyUpdated(key string) error {
	return c.externalCache.NotifyUpdated(key)
}
