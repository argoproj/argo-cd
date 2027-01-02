package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

var proxyEnvKeys = []string{"ALL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"}

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range proxyEnvKeys {
		t.Setenv(k, "")
	}
}

func applyProxyEnv(t *testing.T, envs map[string]string) {
	t.Helper()
	for k, v := range envs {
		t.Setenv(k, v)
	}
}

func TestBlockingDial_ProxyEnvironmentHandling(t *testing.T) {
	tests := []struct {
		name        string
		proxyEnv    map[string]string
		address     string
		expectError bool
	}{
		{
			name:        "No proxy environment variables",
			proxyEnv:    map[string]string{},
			address:     "127.0.0.1:8080",
			expectError: true,
		},
		{
			name: "ALL_PROXY environment variable set",
			proxyEnv: map[string]string{
				"ALL_PROXY": "http://proxy.example.com:8080",
			},
			address:     "remote.example.com:443",
			expectError: true,
		},
		{
			name: "HTTP_PROXY environment variable set",
			proxyEnv: map[string]string{
				"HTTP_PROXY": "http://proxy.example.com:3128",
			},
			address:     "api.example.com:80",
			expectError: true,
		},
		{
			name: "HTTPS_PROXY environment variable set",
			proxyEnv: map[string]string{
				"HTTPS_PROXY": "https://secure-proxy.example.com:8080",
			},
			address:     "secure.example.com:443",
			expectError: true,
		},
		{
			name: "NO_PROXY bypass configuration",
			proxyEnv: map[string]string{
				"ALL_PROXY": "http://proxy.example.com:8080",
				"NO_PROXY":  "localhost,127.0.0.1,*.local",
			},
			address:     "127.0.0.1:8080",
			expectError: true,
		},
		{
			name: "Multiple proxy environment variables",
			proxyEnv: map[string]string{
				"ALL_PROXY":   "socks5://all-proxy.example.com:1080",
				"HTTP_PROXY":  "http://http-proxy.example.com:8080",
				"HTTPS_PROXY": "https://https-proxy.example.com:8080",
				"NO_PROXY":    "localhost,*.local",
			},
			address:     "external.example.com:443",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearProxyEnv(t)
			applyProxyEnv(t, tt.proxyEnv)

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			conn, err := BlockingNewClient(ctx, "tcp", tt.address, nil)

			if tt.expectError {
				require.Error(t, err)
				assert.Nil(t, conn)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, conn)
				require.NoError(t, conn.Close())
			}
		})
	}
}

func TestBlockingNewClient_CancelledContextAbortsDial(t *testing.T) {
	clearProxyEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := BlockingNewClient(ctx, "tcp", "10.255.255.1:443", nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestBlockingNewClientNoProxy(t *testing.T) {
	if target := os.Getenv("TEST_BLOCKING_NEW_CLIENT_TARGET"); target != "" {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		conn, err := BlockingNewClient(ctx, "tcp", target, nil)
		require.Error(t, err, "default dial should fail through the broken ALL_PROXY")
		assert.Nil(t, conn)

		conn, err = BlockingNewClientNoProxy(ctx, "tcp", target, nil)
		require.NoError(t, err, "no-proxy dial should reach the listener directly")
		require.NoError(t, conn.Close())
		return
	}

	lc := &net.ListenConfig{}
	grpcLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	go func() { _ = srv.Serve(grpcLn) }()
	t.Cleanup(srv.Stop)

	proxyLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxyLn.Close() })
	var proxyHits atomic.Int32
	go func() {
		for {
			conn, acceptErr := proxyLn.Accept()
			if acceptErr != nil {
				return
			}
			proxyHits.Add(1)
			_ = conn.Close()
		}
	}()

	// x/net/proxy caches ALL_PROXY and NO_PROXY once per process via sync.Once, so run in a fresh subprocess.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBlockingNewClientNoProxy$", "-test.count=1")
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "ALL_PROXY", "NO_PROXY":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"TEST_BLOCKING_NEW_CLIENT_TARGET="+grpcLn.Addr().String(),
		"ALL_PROXY=socks5://"+proxyLn.Addr().String(),
		"NO_PROXY=localhost",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "subprocess output:\n%s", out)
	assert.Equal(t, int32(1), proxyHits.Load(), "only BlockingNewClient should contact ALL_PROXY")
}

func TestTestTLS(t *testing.T) {
	clearProxyEnv(t)
	const dialTime = 5 * time.Second

	t.Run("TLS server that does not negotiate HTTP/2", func(t *testing.T) {
		// Like a proxy or load balancer terminating TLS without ALPN h2: native gRPC cannot connect,
		// gRPC-web can, so the server must still be detected as TLS, without waiting for the dial timeout.
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.EnableHTTP2 = false
		srv.StartTLS()
		t.Cleanup(srv.Close)
		require.NotContains(t, srv.TLS.NextProtos, "h2")

		start := time.Now()
		result, err := TestTLS(srv.Listener.Addr().String(), dialTime)
		require.NoError(t, err)
		assert.True(t, result.TLS)
		require.Error(t, result.InsecureErr, "the test server certificate is self-signed")
		assert.Less(t, time.Since(start), dialTime)
	})

	t.Run("TLS server that requires ALPN", func(t *testing.T) {
		// Like an Envoy listener that selects its filter chain by ALPN, with no default chain: a handshake
		// that offers no application protocol is rejected.
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)
		base := srv.TLS.Clone()
		srv.TLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if len(hello.SupportedProtos) == 0 {
				return nil, errors.New("no ALPN protocol offered")
			}
			return base, nil
		}

		result, err := TestTLS(srv.Listener.Addr().String(), dialTime)
		require.NoError(t, err)
		assert.True(t, result.TLS)
		require.Error(t, result.InsecureErr, "the test server certificate is self-signed")
	})

	t.Run("TLS server that negotiates HTTP/2", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)

		result, err := TestTLS(srv.Listener.Addr().String(), dialTime)
		require.NoError(t, err)
		assert.True(t, result.TLS)
		require.Error(t, result.InsecureErr, "the test server certificate is self-signed")
	})

	t.Run("plain-text gRPC server", func(t *testing.T) {
		lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := grpc.NewServer()
		go func() { _ = srv.Serve(lis) }()
		t.Cleanup(srv.Stop)

		result, err := TestTLS(lis.Addr().String(), dialTime)
		require.NoError(t, err)
		assert.False(t, result.TLS)
		assert.NoError(t, result.InsecureErr)
	})
}
