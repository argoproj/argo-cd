package cache

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redis/go-redis/v9"
)

func TestRedisDialErrorIncludesConfiguredAddress(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, listener.Close())
	require.NoError(t, err)

	addr := net.JoinHostPort("localhost", port)
	client := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1, DialerRetries: 1})
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	client.AddHook(NewArgoRedisHook(func() {}))

	err = client.Ping(t.Context()).Err()
	require.ErrorContains(t, err, addr)
	var dialErr *net.OpError
	require.ErrorAs(t, err, &dialErr)
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
}

func TestRedisFailoverDialErrorOmitsPlaceholder(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	client := redis.NewFailoverClient(&redis.FailoverOptions{
		MasterName:    "mymaster",
		SentinelAddrs: []string{addr},
		MaxRetries:    -1,
		DialerRetries: 1,
	})
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	client.AddHook(NewArgoRedisHook(func() {}))

	err = client.Ping(t.Context()).Err()
	require.ErrorContains(t, err, "all sentinels specified in configuration are unreachable")
	require.NotContains(t, err.Error(), "FailoverClient")
	require.ErrorContains(t, err, addr)
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
}

func TestRedisDialHookPassthrough(t *testing.T) {
	const addr = "127.0.0.1:6379"
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()

	for _, tt := range []struct {
		name string
		addr string
		conn net.Conn
		err  error
	}{
		{name: "address already present", addr: addr, err: errors.New("dial tcp " + addr + ": connection refused")},
		{name: "empty address", err: errors.New("missing address")},
		{name: "successful dial", addr: addr, conn: conn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hook := NewArgoRedisHook(func() {})
			dial := hook.DialHook(func(_ context.Context, _, _ string) (net.Conn, error) {
				return tt.conn, tt.err
			})

			gotConn, err := dial(t.Context(), "tcp", tt.addr)
			require.Equal(t, tt.conn, gotConn)
			require.Equal(t, tt.err, err)
		})
	}
}

func Test_ReconnectCallbackHookCalled(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	defer mr.Close()

	called := false
	hook := NewArgoRedisHook(func() {
		called = true
	})

	faultyDNSRedisClient := redis.NewClient(&redis.Options{Addr: "invalidredishost.invalid:12345"})
	faultyDNSRedisClient.AddHook(hook)

	faultyDNSClient := NewRedisCache(faultyDNSRedisClient, 60*time.Second, RedisCompressionNone)
	err = faultyDNSClient.Set(&Item{Key: "baz", Object: "foo"})
	assert.True(t, called)
	assert.Error(t, err)
}

func Test_ReconnectCallbackHookNotCalled(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	defer mr.Close()

	called := false
	hook := NewArgoRedisHook(func() {
		called = true
	})

	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	redisClient.AddHook(hook)
	client := NewRedisCache(redisClient, 60*time.Second, RedisCompressionNone)

	err = client.Set(&Item{Key: "foo", Object: "bar"})
	assert.False(t, called)
	assert.NoError(t, err)
}
