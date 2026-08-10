package apiclient

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-cd/v3/common"
	settingspkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/settings"
	settingsserver "github.com/argoproj/argo-cd/v3/server/settings"
	"github.com/argoproj/argo-cd/v3/util/localconfig"
	utilsettings "github.com/argoproj/argo-cd/v3/util/settings"
)

func Test_parseHeaders(t *testing.T) {
	t.Run("Header parsed successfully", func(t *testing.T) {
		headerString := []string{"foo:", "foo1:bar1", "foo2:bar2:bar2"}
		headers, err := parseHeaders(headerString)
		require.NoError(t, err)
		assert.Empty(t, headers.Get("foo"))
		assert.Equal(t, "bar1", headers.Get("foo1"))
		assert.Equal(t, "bar2:bar2", headers.Get("foo2"))
	})

	t.Run("Header parsed error", func(t *testing.T) {
		headerString := []string{"foo"}
		_, err := parseHeaders(headerString)
		assert.ErrorContains(t, err, "additional headers must be colon(:)-separated: foo")
	})
}

func Test_parseGRPCHeaders(t *testing.T) {
	t.Run("Header parsed successfully", func(t *testing.T) {
		headerStrings := []string{"origin: https://foo.bar", "content-length: 123"}
		headers, err := parseGRPCHeaders(headerStrings)
		require.NoError(t, err)
		assert.Equal(t, []string{" https://foo.bar"}, headers.Get("origin"))
		assert.Equal(t, []string{" 123"}, headers.Get("content-length"))
	})

	t.Run("Header parsed error", func(t *testing.T) {
		headerString := []string{"foo"}
		_, err := parseGRPCHeaders(headerString)
		assert.ErrorContains(t, err, "additional headers must be colon(:)-separated: foo")
	})
}

func TestNewClient_GRPCWebTransportUsesProxyFromEnvironment(t *testing.T) {
	t.Parallel()

	c, err := NewClientWithContext(t.Context(), &ClientOptions{
		ServerAddr: "argocd.example.com:443",
		Insecure:   true, // TLS client which does not require a real CA
		GRPCWeb:    true, // skip the plain gRPC probe, which would try to reach the server
	})
	require.NoError(t, err)

	cl, ok := c.(*client)
	require.True(t, ok)
	transport, ok := cl.httpClient.Transport.(*http.Transport)
	require.True(t, ok, "expected *http.Transport, got %T", cl.httpClient.Transport)

	assert.NotNil(t, transport.Proxy, "gRPC-web transport must honor HTTP_PROXY/HTTPS_PROXY/NO_PROXY")
	require.NotNil(t, transport.TLSClientConfig)
}

func TestExecuteRequest_ClosesBodyOnHTTPError(t *testing.T) {
	t.Parallel()
	bodyClosed := &atomic.Bool{}

	// Create a test server that returns HTTP 500 error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	// Create client with custom httpClient that tracks body closure
	originalTransport := http.DefaultTransport
	customTransport := &testTransport{
		base:       originalTransport,
		bodyClosed: bodyClosed,
	}

	c := &client{
		ServerAddr: server.URL[7:], // Remove "http://"
		PlainText:  true,
		httpClient: &http.Client{
			Transport: customTransport,
		},
		GRPCWebRootPath: "",
	}

	// Execute request that should fail with HTTP 500
	ctx := t.Context()
	md := metadata.New(map[string]string{})
	_, err := c.executeRequest(ctx, "/test.Service/Method", []byte("test"), md)

	// Verify error was returned
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed with status code 500")

	// Give a small delay to ensure Close() was called
	time.Sleep(10 * time.Millisecond)

	// Verify body was closed to prevent connection leak
	assert.True(t, bodyClosed.Load(), "response body should be closed on HTTP error to prevent connection leak")
}

func TestExecuteRequest_ClosesBodyOnGRPCError(t *testing.T) {
	t.Parallel()
	bodyClosed := &atomic.Bool{}

	// Create a test server that returns HTTP 200 but with gRPC error status
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Grpc-Status", "3") // codes.InvalidArgument
		w.Header().Set("Grpc-Message", "invalid argument")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// Create client with custom httpClient that tracks body closure
	originalTransport := http.DefaultTransport
	customTransport := &testTransport{
		base:       originalTransport,
		bodyClosed: bodyClosed,
	}

	c := &client{
		ServerAddr: server.URL[7:], // Remove "http://"
		PlainText:  true,
		httpClient: &http.Client{
			Transport: customTransport,
		},
		GRPCWebRootPath: "",
	}

	// Execute request that should fail with gRPC error
	ctx := t.Context()
	md := metadata.New(map[string]string{})
	_, err := c.executeRequest(ctx, "/test.Service/Method", []byte("test"), md)

	// Verify gRPC error was returned
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid argument")

	// Give a small delay to ensure Close() was called
	time.Sleep(10 * time.Millisecond)

	// Verify body was closed to prevent connection leak
	assert.True(t, bodyClosed.Load(), "response body should be closed on gRPC error to prevent connection leak")
}

func TestExecuteRequest_ConcurrentErrorRequests_NoConnectionLeak(t *testing.T) {
	t.Parallel()
	// This test simulates the scenario from the test script:
	// Multiple concurrent requests that fail should all close their response bodies

	var totalRequests atomic.Int32
	var closedBodies atomic.Int32

	// Create a test server that always returns errors
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		totalRequests.Add(1)
		// Alternate between HTTP errors and gRPC errors
		if totalRequests.Load()%2 == 0 {
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.Header().Set("Grpc-Status", strconv.Itoa(int(codes.PermissionDenied)))
			w.Header().Set("Grpc-Message", "permission denied")
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	// Create client with custom transport that tracks closures
	customTransport := &testTransport{
		base:       http.DefaultTransport,
		bodyClosed: &atomic.Bool{},
		onClose: func() {
			closedBodies.Add(1)
		},
	}

	c := &client{
		ServerAddr: server.URL[7:],
		PlainText:  true,
		httpClient: &http.Client{
			Transport: customTransport,
		},
		GRPCWebRootPath: "",
	}

	// Simulate concurrent requests like in the test script
	concurrency := 10
	iterations := 5

	var wg sync.WaitGroup
	for range iterations {
		for range concurrency {
			wg.Go(func() {
				ctx := t.Context()
				md := metadata.New(map[string]string{})
				_, err := c.executeRequest(ctx, "/application.ApplicationService/ManagedResources", []byte("test"), md)
				// We expect errors
				assert.Error(t, err)
			})
		}
		wg.Wait()
	}

	// Give time for all Close() calls to complete
	time.Sleep(100 * time.Millisecond)

	// Verify all response bodies were closed
	expectedTotal := int32(concurrency * iterations)
	assert.Equal(t, expectedTotal, totalRequests.Load(), "all requests should have been made")
	assert.Equal(t, expectedTotal, closedBodies.Load(), "all response bodies should be closed to prevent connection leaks")
}

func TestExecuteRequest_SuccessDoesNotCloseBodyPrematurely(t *testing.T) {
	t.Parallel()
	// Verify that successful requests do NOT close the body in executeRequest
	// (caller is responsible for closing in success case)

	bodyClosed := &atomic.Bool{}

	// Create a test server that returns success
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Grpc-Status", "0") // codes.OK
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	customTransport := &testTransport{
		base:       http.DefaultTransport,
		bodyClosed: bodyClosed,
	}

	c := &client{
		ServerAddr: server.URL[7:],
		PlainText:  true,
		httpClient: &http.Client{
			Transport: customTransport,
		},
		GRPCWebRootPath: "",
	}

	// Execute successful request
	ctx := t.Context()
	md := metadata.New(map[string]string{})
	resp, err := c.executeRequest(ctx, "/test.Service/Method", []byte("test"), md)

	// Verify success
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Body.Close()

	// Verify body was NOT closed by executeRequest (caller's responsibility)
	time.Sleep(10 * time.Millisecond)
	assert.False(t, bodyClosed.Load(), "response body should NOT be closed by executeRequest on success - caller is responsible")
}

// testTransport wraps http.RoundTripper to track body closures
type testTransport struct {
	base       http.RoundTripper
	bodyClosed *atomic.Bool
	onClose    func() // Optional callback for each close
}

func (t *testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	// Wrap the response body to track Close() calls
	resp.Body = &closeTracker{
		ReadCloser: resp.Body,
		closed:     t.bodyClosed,
		onClose:    t.onClose,
	}

	return resp, nil
}

type closeTracker struct {
	io.ReadCloser
	closed  *atomic.Bool
	onClose func()
}

func (c *closeTracker) Close() error {
	c.closed.Store(true)
	if c.onClose != nil {
		c.onClose()
	}
	return c.ReadCloser.Close()
}

func Test_clientCertFromContext(t *testing.T) {
	certPEM, err := os.ReadFile(filepath.Join("..", "..", "util", "tls", "testdata", "valid_tls.crt"))
	require.NoError(t, err)
	keyPEM, err := os.ReadFile(filepath.Join("..", "..", "util", "tls", "testdata", "valid_tls.key"))
	require.NoError(t, err)

	dir := t.TempDir()
	certPath := filepath.Join(dir, "client.crt")
	keyPath := filepath.Join(dir, "client.key")
	require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, keyPEM, 0o600))

	t.Run("no client certificate configured", func(t *testing.T) {
		cert, err := clientCertFromContext(&localconfig.Server{Server: "argocd.example.com"})
		require.NoError(t, err)
		assert.Nil(t, cert)
	})

	t.Run("client certificate referenced by path", func(t *testing.T) {
		cert, err := clientCertFromContext(&localconfig.Server{
			Server:               "argocd.example.com",
			ClientCertificate:    certPath,
			ClientCertificateKey: keyPath,
		})
		require.NoError(t, err)
		require.NotNil(t, cert)
		assert.NotEmpty(t, cert.Certificate)
	})

	t.Run("client certificate inlined as data", func(t *testing.T) {
		cert, err := clientCertFromContext(&localconfig.Server{
			Server:                   "argocd.example.com",
			ClientCertificateData:    base64.StdEncoding.EncodeToString(certPEM),
			ClientCertificateKeyData: base64.StdEncoding.EncodeToString(keyPEM),
		})
		require.NoError(t, err)
		require.NotNil(t, cert)
		assert.NotEmpty(t, cert.Certificate)
	})

	t.Run("certificate and key must be configured together", func(t *testing.T) {
		_, err := clientCertFromContext(&localconfig.Server{
			Server:            "argocd.example.com",
			ClientCertificate: certPath,
		})
		require.ErrorContains(t, err, "must always be specified together")
	})

	t.Run("certificate does not match key", func(t *testing.T) {
		_, err := clientCertFromContext(&localconfig.Server{
			Server:                   "argocd.example.com",
			ClientCertificateData:    base64.StdEncoding.EncodeToString(certPEM),
			ClientCertificateKeyData: base64.StdEncoding.EncodeToString([]byte("not a key")),
		})
		require.Error(t, err)
	})
}

func TestNewClient_ClientCertData(t *testing.T) {
	certPEM, err := os.ReadFile(filepath.Join("..", "..", "util", "tls", "testdata", "valid_tls.crt"))
	require.NoError(t, err)
	keyPEM, err := os.ReadFile(filepath.Join("..", "..", "util", "tls", "testdata", "valid_tls.key"))
	require.NoError(t, err)

	t.Run("certificate loaded from data", func(t *testing.T) {
		c, err := NewClient(&ClientOptions{
			ServerAddr:        "localhost:1234",
			PlainText:         true,
			GRPCWeb:           true,
			ClientCertData:    certPEM,
			ClientCertKeyData: keyPEM,
		})
		require.NoError(t, err)
		assert.NotNil(t, c.(*client).ClientCert)
	})

	t.Run("certificate and key data must be given together", func(t *testing.T) {
		_, err := NewClient(&ClientOptions{
			ServerAddr:     "localhost:1234",
			PlainText:      true,
			GRPCWeb:        true,
			ClientCertData: certPEM,
		})
		require.ErrorContains(t, err, "must always be specified together")
	})
}

func TestNewClient_SendsHeadersWhenRefreshingExpiredToken(t *testing.T) {
	var receivedHeader atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeader.Store(r.Header.Get("X-Proxy-Auth"))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	expiredToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
	}).SignedString([]byte("test"))
	require.NoError(t, err)

	serverAddr := server.URL[7:] // Remove "http://"
	configPath := filepath.Join(t.TempDir(), "config")
	require.NoError(t, localconfig.WriteLocalConfig(localconfig.LocalConfig{
		CurrentContext: serverAddr,
		Contexts:       []localconfig.ContextRef{{Name: serverAddr, Server: serverAddr, User: serverAddr}},
		Servers:        []localconfig.Server{{Server: serverAddr, PlainText: true, GRPCWeb: true}},
		Users:          []localconfig.User{{Name: serverAddr, AuthToken: expiredToken, RefreshToken: "refresh-token"}},
	}, configPath))

	_, err = NewClient(&ClientOptions{
		ConfigPath: configPath,
		Headers:    []string{"X-Proxy-Auth: secret"},
	})

	require.Error(t, err)
	assert.Equal(t, "secret", receivedHeader.Load())
}

func TestNewClient_ReturnsErrorForMalformedHeader(t *testing.T) {
	_, err := NewClient(&ClientOptions{
		ServerAddr: "localhost:1234",
		PlainText:  true,
		Headers:    []string{"no-colon"},
	})

	require.ErrorContains(t, err, "additional headers must be colon(:)-separated: no-colon")
}

func TestCheckServerAddr(t *testing.T) {
	tests := []struct {
		addr    string
		wantErr string // empty when the address is accepted
	}{
		{addr: "https://argocd.example.com", wantErr: `remove the "https://" scheme`},
		{addr: "https://localhost:8080", wantErr: `remove the "https://" scheme`},
		{addr: "http://argocd.example.com:8080", wantErr: `remove the "http://" scheme`},
		{addr: "HTTPS://Host", wantErr: `remove the "HTTPS://" scheme`},
		{addr: "argocd.example.com"},
		{addr: "argocd.example.com:443"},
		{addr: "localhost:8080"},
		{addr: "[::1]:8080"},
		{addr: "localhost:8080/argocd"}, // a path is not a scheme, so this check leaves it alone
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			err := CheckServerAddr(tt.addr)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "invalid server address "+strconv.Quote(tt.addr))
			require.ErrorContains(t, err, tt.wantErr)
			require.ErrorContains(t, err, "--plaintext")
			require.ErrorContains(t, err, "--grpc-web-root-path")
		})
	}
}

func TestNewClient_RejectsServerAddrWithScheme(t *testing.T) {
	for _, addr := range []string{"https://localhost:8080", "http://localhost:8080", "HTTPS://Host"} {
		t.Run(addr, func(t *testing.T) {
			_, err := NewClient(&ClientOptions{
				ServerAddr: addr,
				PlainText:  true,
				GRPCWeb:    true, // skip the plain gRPC probe, which would try to reach the server
			})

			require.ErrorContains(t, err, "invalid server address")
		})
	}
}

// TestNewClient_HttpRetryMax_TLSTransport is a regression test for the bug
// where --http-retry-max was silently ignored on TLS (non-plaintext)
// connections. The retryable client's Transport must survive TLS setup.
func TestNewClient_HttpRetryMax_TLSTransport(t *testing.T) {
	t.Run("retry transport survives on TLS connection", func(t *testing.T) {
		ci, err := NewClient(&ClientOptions{
			ServerAddr:   "argocd.example.com:443",
			HttpRetryMax: 4,
			Insecure:     true, // avoid needing a real CA; still a TLS (non-plaintext) client
			GRPCWeb:      true, // skip the plain-gRPC server probe; matches real --grpc-web usage
		})
		require.NoError(t, err)
		c := ci.(*client)

		rt, ok := c.httpClient.Transport.(*retryablehttp.RoundTripper)
		require.True(t, ok, "expected retryablehttp.RoundTripper, got %T", c.httpClient.Transport)
		assert.Equal(t, 4, rt.Client.RetryMax)
		assert.Nil(t, rt.Client.Logger, "NewClient should disable the retryablehttp default logger")

		// TLS config must still be honored via the retry client's inner transport.
		inner, ok := rt.Client.HTTPClient.Transport.(*http.Transport)
		require.True(t, ok, "expected inner *http.Transport, got %T", rt.Client.HTTPClient.Transport)
		require.NotNil(t, inner.TLSClientConfig)
		assert.True(t, inner.TLSClientConfig.InsecureSkipVerify)
	})

	t.Run("no retry transport when HttpRetryMax is zero", func(t *testing.T) {
		ci, err := NewClient(&ClientOptions{
			ServerAddr: "argocd.example.com:443",
			Insecure:   true,
			GRPCWeb:    true,
		})
		require.NoError(t, err)
		c := ci.(*client)

		tr, ok := c.httpClient.Transport.(*http.Transport)
		require.True(t, ok, "expected plain *http.Transport, got %T", c.httpClient.Transport)
		require.NotNil(t, tr.TLSClientConfig)
	})
}

// TestExecuteRequest_RetriesOn502 covers executeRequest's handling of a response
// delivered through a retrying transport. The regression test for the TLS bug is
// TestNewClient_RetriesOn502_OverTLS.
func TestExecuteRequest_RetriesOn502(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway) // 502 on first two attempts
			return
		}
		w.Header().Set("Grpc-Status", "0") // OK on the third
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	retryClient := retryablehttp.NewClient()
	retryClient.RetryMax = 4
	retryClient.RetryWaitMin = time.Millisecond
	retryClient.RetryWaitMax = 5 * time.Millisecond
	retryClient.Logger = nil

	c := &client{
		ServerAddr: server.URL[7:], // Remove "http://"
		PlainText:  true,
		httpClient: retryClient.StandardClient(),
	}

	ctx := t.Context()
	md := metadata.New(map[string]string{})
	resp, err := c.executeRequest(ctx, "/test.Service/Method", []byte("test"), md)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Body.Close()
	assert.Equal(t, int32(3), attempts.Load(), "expected two 502 retries before success")
}

// TestNewClient_RetryPath_ExposesTLSTransport verifies that when retries are
// enabled, NewClient keeps a direct reference to the underlying *http.Transport.
// The grpc-web proxy relies on this to close idle connections, since the
// retryablehttp RoundTripper wrapping httpClient does not implement
// CloseIdleConnections (so calling it on httpClient would be a silent no-op).
func TestNewClient_RetryPath_ExposesTLSTransport(t *testing.T) {
	ci, err := NewClient(&ClientOptions{
		ServerAddr:   "argocd.example.com:443",
		HttpRetryMax: 4,
		Insecure:     true,
		GRPCWeb:      true,
	})
	require.NoError(t, err)
	c := ci.(*client)

	require.NotNil(t, c.tlsTransport, "retry path should retain the *http.Transport for idle-conn cleanup")
	// The retry RoundTripper's inner transport must be the same one we can close.
	rt, ok := c.httpClient.Transport.(*retryablehttp.RoundTripper)
	require.True(t, ok, "expected retryablehttp.RoundTripper, got %T", c.httpClient.Transport)
	assert.Same(t, c.tlsTransport, rt.Client.HTTPClient.Transport,
		"tlsTransport should be the retry client's underlying transport")
}

// TestNewClient_PersistentError_PreservesStatus ensures that when retries are
// exhausted against a persistent retryable status, the returned error still
// carries that status code. This relies on retryWithStatusError; the default
// policy (and ErrorPropagatedRetryPolicy for 429) would strip it, leaving only
// "giving up after N attempt(s)".
func TestNewClient_PersistentError_PreservesStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"502 Bad Gateway", http.StatusBadGateway, "502"},
		{"429 Too Many Requests", http.StatusTooManyRequests, "429"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			ci, err := NewClient(&ClientOptions{
				ServerAddr:   server.Listener.Addr().String(),
				HttpRetryMax: 2,
				Insecure:     true,
				GRPCWeb:      true,
			})
			require.NoError(t, err)
			c := ci.(*client)

			rt, ok := c.httpClient.Transport.(*retryablehttp.RoundTripper)
			require.True(t, ok, "expected retryablehttp.RoundTripper, got %T", c.httpClient.Transport)
			rt.Client.RetryWaitMin = time.Millisecond
			rt.Client.RetryWaitMax = 5 * time.Millisecond

			ctx := t.Context()
			md := metadata.New(map[string]string{})
			_, err = c.executeRequest(ctx, "/test.Service/Method", []byte("test"), md)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want, "exhausted-retry error should preserve the HTTP status")
		})
	}
}

// TestCappedBackoff_EnforcesCapOverRetryAfter ensures that a server-supplied
// Retry-After header cannot exceed retryWaitMax. DefaultBackoff honors
// Retry-After verbatim, so the wrapper must cap it.
func TestCappedBackoff_EnforcesCapOverRetryAfter(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"120"}},
	}
	wait := cappedBackoff(time.Millisecond, retryWaitMax, 1, resp)
	assert.LessOrEqual(t, wait, retryWaitMax, "Retry-After must not exceed the backoff cap")
}

// TestNewClient_RetriesOn502_OverTLS is the end-to-end regression test for the
// bug: it wires the client through NewClient (not a hand-built httpClient),
// talks to a real TLS server, and verifies that --http-retry-max actually
// retries a transient 502 over that TLS connection. Against the pre-fix code
// the retry transport is clobbered by TLS setup and this fails on the first 502.
func TestNewClient_RetriesOn502_OverTLS(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway) // 502 on first two attempts
			return
		}
		w.Header().Set("Grpc-Status", "0") // OK on the third
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ci, err := NewClient(&ClientOptions{
		ServerAddr:   server.Listener.Addr().String(), // real TLS endpoint
		HttpRetryMax: 4,
		Insecure:     true, // trust the httptest self-signed cert
		GRPCWeb:      true, // skip the plain-gRPC probe; matches real --grpc-web usage
	})
	require.NoError(t, err)
	c := ci.(*client)

	// Speed up backoff so the test doesn't wait seconds between retries.
	rt, ok := c.httpClient.Transport.(*retryablehttp.RoundTripper)
	require.True(t, ok, "expected retryablehttp.RoundTripper, got %T", c.httpClient.Transport)
	// NewClient disables the retryablehttp logger to avoid per-request stderr
	// noise; assert that here rather than working around it.
	assert.Nil(t, rt.Client.Logger, "NewClient should disable the retryablehttp default logger")
	rt.Client.RetryWaitMin = time.Millisecond
	rt.Client.RetryWaitMax = 5 * time.Millisecond

	ctx := t.Context()
	md := metadata.New(map[string]string{})
	resp, err := c.executeRequest(ctx, "/test.Service/Method", []byte("test"), md)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Body.Close()
	assert.Equal(t, int32(3), attempts.Load(), "expected two 502 retries before success over TLS")
}

func TestOIDCConfig_DisableOfflineAccessScopeInjection(t *testing.T) {
	tests := []struct {
		name                        string
		disableInjection            bool
		providerSupportsOA          bool
		explicitlyRequestsOfflineOA bool
		expectOfflineScope          bool
	}{
		{
			name:               "flag off, provider supports offline_access",
			providerSupportsOA: true,
			expectOfflineScope: true,
		},
		{
			name:               "flag on, provider supports offline_access",
			disableInjection:   true,
			providerSupportsOA: true,
		},
		{
			name: "flag off, provider does not support offline_access",
		},
		{
			name:                        "explicit offline_access request is preserved when injection is disabled",
			disableInjection:            true,
			providerSupportsOA:          true,
			explicitlyRequestsOfflineOA: true,
			expectOfflineScope:          true,
		},
		{
			name:             "flag on, provider does not support offline_access",
			disableInjection: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scopesSupported := []string{"openid", "profile", "email"}
			if tt.providerSupportsOA {
				scopesSupported = append(scopesSupported, "offline_access")
			}

			var issuerURL string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				discoveryDoc := map[string]any{
					"issuer":                 issuerURL,
					"authorization_endpoint": issuerURL + "/auth",
					"token_endpoint":         issuerURL + "/token",
					"jwks_uri":               issuerURL + "/jwks",
					"scopes_supported":       scopesSupported,
				}
				_ = json.NewEncoder(w).Encode(discoveryDoc)
			}))
			defer srv.Close()

			issuerURL = srv.URL
			oidcConfigYAML := "issuer: " + issuerURL + "\n"

			if tt.explicitlyRequestsOfflineOA {
				oidcConfigYAML += "requestedScopes:\n" +
					"  - openid\n" +
					"  - profile\n" +
					"  - email\n" +
					"  - offline_access\n"
			}

			kubeClient := fake.NewClientset(
				&corev1.ConfigMap{
					Name:      common.ArgoCDConfigMapName,
					Namespace: "default",
					Labels: map[string]string{
						"app.kubernetes.io/part-of": "argocd",
					},
					Data: map[string]string{
						"oidc.config":                        oidcConfigYAML,
						"disableOfflineAccessScopeInjection": strconv.FormatBool(tt.disableInjection),
					},
				},
				&corev1.Secret{
					Name:      "argocd-secret",
					Namespace: "default",
					Data: map[string][]byte{
						"admin.password":   []byte("test"),
						"server.secretkey": []byte("test"),
					},
				},
			)

			settingsManager := utilsettings.NewSettingsManager(t.Context(), kubeClient, "default")
			settingsAPI := settingsserver.NewServer(settingsManager, nil, nil, false, false, false, false)

			set, err := settingsAPI.Get(t.Context(), nil)
			require.NoError(t, err)
			require.NotNil(t, set)
			require.NotNil(t, set.OIDCConfig)
			assert.Equal(t, tt.disableInjection, set.DisableOfflineAccessScopeInjection)

			c := &client{ServerAddr: srv.URL[7:], PlainText: true}
			oauth2Conf, _, err := c.OIDCConfig(t.Context(), set)
			require.NoError(t, err)

			gotOfflineScope := slices.Contains(oauth2Conf.Scopes, "offline_access")
			assert.Equal(t, tt.expectOfflineScope, gotOfflineScope)
		})
	}
}

func TestOIDCConfig_DisableOfflineAccessScopeInjection_Dex(t *testing.T) {
	tests := []struct {
		name               string
		disableInjection   bool
		expectOfflineScope bool
	}{
		{
			name:               "flag off preserves automatic injection",
			disableInjection:   false,
			expectOfflineScope: true,
		},
		{
			name:             "flag on prevents automatic injection",
			disableInjection: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var issuerURL string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				discoveryDoc := map[string]any{
					"issuer":                 issuerURL,
					"authorization_endpoint": issuerURL + "/auth",
					"token_endpoint":         issuerURL + "/token",
					"jwks_uri":               issuerURL + "/jwks",
					"scopes_supported":       []string{"openid", "profile", "email", "offline_access"},
				}
				_ = json.NewEncoder(w).Encode(discoveryDoc)
			}))
			defer srv.Close()

			issuerURL = srv.URL + common.DexAPIEndpoint

			set := &settingspkg.Settings{
				URL: srv.URL,
				DexConfig: &settingspkg.DexConfig{
					Connectors: []*settingspkg.Connector{
						{
							ID:   "test",
							Name: "Test",
							Type: "oidc",
						},
					},
				},
				DisableOfflineAccessScopeInjection: tt.disableInjection,
			}

			c := &client{
				ServerAddr: srv.URL[7:],
				PlainText:  true,
			}

			oauth2Conf, _, err := c.OIDCConfig(t.Context(), set)
			require.NoError(t, err)

			gotOfflineScope := slices.Contains(oauth2Conf.Scopes, "offline_access")
			assert.Equal(t, tt.expectOfflineScope, gotOfflineScope)
		})
	}
}
