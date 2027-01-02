package cache

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"time"

	"github.com/klauspost/compress/s2"
	gocache "github.com/patrickmn/go-cache"
)

func NewInMemoryCache(expiration time.Duration) *InMemoryCache {
	return &InMemoryCache{
		memCache: gocache.New(expiration, 1*time.Minute),
	}
}

func init() {
	gob.Register([]any{})
}

// compile-time validation of adherence of the CacheClient contract
var _ CacheClient = &InMemoryCache{}

type InMemoryCache struct {
	memCache *gocache.Cache
}

// encode returns the compressed gob encoding of obj. Large entries are mostly JSON manifests, which compress well.
func encode(obj any) ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(obj); err != nil {
		return nil, err
	}
	// s2 allocates for the worst case, so clone to keep only the bytes in use.
	return bytes.Clone(s2.Encode(nil, buf.Bytes())), nil
}

func decode(data []byte, obj any) error {
	raw, err := s2.Decode(nil, data)
	if err != nil {
		return fmt.Errorf("failed to decompress in-memory cache entry: %w", err)
	}
	return gob.NewDecoder(bytes.NewReader(raw)).Decode(obj)
}

func (i *InMemoryCache) Set(item *Item) error {
	data, err := encode(item.Object)
	if err != nil {
		return err
	}
	if item.CacheActionOpts.DisableOverwrite {
		// go-redis doesn't throw an error on Set with NX, so absorbing here to keep the interface consistent
		_ = i.memCache.Add(item.Key, data, item.CacheActionOpts.Expiration)
	} else {
		i.memCache.Set(item.Key, data, item.CacheActionOpts.Expiration)
	}
	return nil
}

func (i *InMemoryCache) Rename(oldKey string, newKey string, expiration time.Duration) error {
	bufIf, found := i.memCache.Get(oldKey)
	if !found {
		return ErrCacheMiss
	}
	i.memCache.Set(newKey, bufIf, expiration)
	i.memCache.Delete(oldKey)
	return nil
}

// HasSame returns true if key with the same value already present in cache
func (i *InMemoryCache) HasSame(key string, obj any) (bool, error) {
	data, err := encode(obj)
	if err != nil {
		return false, err
	}

	bufIf, found := i.memCache.Get(key)
	if !found {
		return false, nil
	}
	existing, ok := bufIf.([]byte)
	if !ok {
		panic(fmt.Errorf("InMemoryCache has unexpected entry: %v", bufIf))
	}
	return bytes.Equal(data, existing), nil
}

func (i *InMemoryCache) Get(key string, obj any) error {
	bufIf, found := i.memCache.Get(key)
	if !found {
		return ErrCacheMiss
	}
	return decode(bufIf.([]byte), obj)
}

// GetExpiration returns when the key expires, or the zero time if it never does.
func (i *InMemoryCache) GetExpiration(key string) (time.Time, error) {
	_, expiration, found := i.memCache.GetWithExpiration(key)
	if !found {
		return time.Time{}, ErrCacheMiss
	}
	return expiration, nil
}

func (i *InMemoryCache) Delete(key string) error {
	i.memCache.Delete(key)
	return nil
}

func (i *InMemoryCache) Flush() {
	i.memCache.Flush()
}

func (i *InMemoryCache) OnUpdated(_ context.Context, _ string, _ func() error) error {
	return nil
}

func (i *InMemoryCache) NotifyUpdated(_ string) error {
	return nil
}

// Items return a list of items in the cache; requires passing a constructor function
// so that the items can be decoded from gob format.
func (i *InMemoryCache) Items(createNewObject func() any) (map[string]any, error) {
	result := map[string]any{}

	for key, value := range i.memCache.Items() {
		obj := createNewObject()
		err := decode(value.Object.([]byte), obj)
		if err != nil {
			return nil, err
		}

		result[key] = obj
	}

	return result, nil
}
