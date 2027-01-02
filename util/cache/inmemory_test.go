package cache

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type foo struct {
	Bar string
}

func TestInMemoryCache(t *testing.T) {
	t.Parallel()
	cache := NewInMemoryCache(1 * time.Hour)
	// https://stackoverflow.com/questions/46671636/gob-decode-giving-decodevalue-of-unassignable-value-error
	obj := &foo{}
	// cache miss
	err := cache.Get("my-key", obj)
	assert.Equal(t, ErrCacheMiss, err)
	// cache hit
	err = cache.Set(&Item{Key: "my-key", Object: &foo{Bar: "bar"}})
	require.NoError(t, err)
	err = cache.Get("my-key", obj)
	require.NoError(t, err)
	assert.Equal(t, &foo{Bar: "bar"}, obj)
}

func TestInMemoryCache_LargeEntry(t *testing.T) {
	t.Parallel()
	cache := NewInMemoryCache(1 * time.Hour)
	want := &foo{Bar: strings.Repeat(`{"apiVersion":"v1","kind":"ConfigMap"}`, 1000)}
	require.NoError(t, cache.Set(&Item{Key: "key", Object: want}))

	stored, found := cache.memCache.Get("key")
	require.True(t, found)
	assert.Less(t, cap(stored.([]byte)), len(want.Bar)/10, "entry should be stored compressed, without spare capacity")

	got := &foo{}
	require.NoError(t, cache.Get("key", got))
	assert.Equal(t, want, got)

	items, err := cache.Items(func() any { return &foo{} })
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"key": want}, items)

	same, err := cache.HasSame("key", want)
	require.NoError(t, err)
	assert.True(t, same)
	same, err = cache.HasSame("key", &foo{Bar: want.Bar + "x"})
	require.NoError(t, err)
	assert.False(t, same)
}
