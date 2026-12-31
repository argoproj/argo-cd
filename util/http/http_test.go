package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	utilnet "k8s.io/apimachinery/pkg/util/net"

	"github.com/argoproj/argo-cd/v3/common"
)

func TestCookieMaxLength(t *testing.T) {
	t.Parallel()
	cookies, err := MakeCookieMetadata("foo", "bar")
	require.NoError(t, err)
	assert.Equal(t, "foo=bar", cookies[0])

	// keys will be of format foo, foo-1, foo-2 ..
	cookies, err = MakeCookieMetadata("foo", strings.Repeat("_", (maxCookieLength-5)*maxCookieNumber))
	require.EqualError(t, err, "the authentication token is 81760 characters long and requires 21 cookies but the max number of cookies is 20. Contact your Argo CD administrator to increase the max number of cookies")
	assert.Empty(t, cookies)
}

func TestCookieWithAttributes(t *testing.T) {
	t.Parallel()
	flags := []string{"SameSite=lax", "httpOnly"}

	cookies, err := MakeCookieMetadata("foo", "bar", flags...)
	require.NoError(t, err)
	assert.Equal(t, "foo=bar; SameSite=lax; httpOnly", cookies[0])
}

func TestSplitCookie(t *testing.T) {
	t.Parallel()
	cookieValue := strings.Repeat("_", (maxCookieLength-6)*4)
	cookies, err := MakeCookieMetadata("foo", cookieValue)
	require.NoError(t, err)
	assert.Len(t, cookies, 4)
	assert.Len(t, strings.Split(cookies[0], "="), 2)
	token := strings.Split(cookies[0], "=")[1]
	assert.Len(t, strings.Split(token, ":"), 2)
	assert.Equal(t, "4", strings.Split(token, ":")[0])

	cookies = append(cookies, "bar=this-entry-should-be-filtered")
	var cookieList []*http.Cookie
	for _, cookie := range cookies {
		parts := strings.Split(cookie, "=")
		cookieList = append(cookieList, &http.Cookie{Name: parts[0], Value: parts[1]})
	}
	token, err = JoinCookies("foo", cookieList)
	require.NoError(t, err)
	assert.Equal(t, cookieValue, token)
}

// mockResponseWriter is a mock implementation of http.ResponseWriter.
// It captures added headers for verification in tests.
type mockResponseWriter struct {
	header http.Header
}

func (m *mockResponseWriter) Header() http.Header {
	if m.header == nil {
		m.header = make(http.Header)
	}
	return m.header
}
func (m *mockResponseWriter) Write([]byte) (int, error) { return 0, nil }
func (m *mockResponseWriter) WriteHeader(_ int)         {}

func TestSetTokenCookie(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		token           string
		baseHRef        string
		isSecure        bool
		expectedCookies []string // Expected Set-Cookie header values
	}{
		{
			name:     "Insecure cookie",
			token:    "insecure-token",
			baseHRef: "",
			isSecure: false,
			expectedCookies: []string{
				fmt.Sprintf("%s=%s; path=/; SameSite=lax; httpOnly", common.AuthCookieName, "insecure-token"),
			},
		},
		{
			name:     "Secure cookie",
			token:    "secure-token",
			baseHRef: "",
			isSecure: true,
			expectedCookies: []string{
				fmt.Sprintf("%s=%s; path=/; SameSite=lax; httpOnly; Secure", common.AuthCookieName, "secure-token"),
			},
		},
		{
			name:     "Insecure cookie with baseHRef",
			token:    "token-with-path",
			baseHRef: "/app",
			isSecure: false,
			expectedCookies: []string{
				fmt.Sprintf("%s=%s; path=/app; SameSite=lax; httpOnly", common.AuthCookieName, "token-with-path"),
			},
		},
		{
			name:     "Secure cookie with baseHRef",
			token:    "secure-token-with-path",
			baseHRef: "app/",
			isSecure: true,
			expectedCookies: []string{
				fmt.Sprintf("%s=%s; path=/app; SameSite=lax; httpOnly; Secure", common.AuthCookieName, "secure-token-with-path"),
			},
		},
		{
			name:     "Unsecured cookie, baseHRef with multiple segments and mixed slashes",
			token:    "complex-path-token",
			baseHRef: "///api/v1/auth///",
			isSecure: false,
			expectedCookies: []string{
				fmt.Sprintf("%s=%s; path=/api/v1/auth; SameSite=lax; httpOnly", common.AuthCookieName, "complex-path-token"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := &mockResponseWriter{}

			err := SetTokenCookie(tt.token, tt.baseHRef, tt.isSecure, w)
			if err != nil {
				t.Fatalf("%s: Unexpected error: %v", tt.name, err)
			}

			setCookieHeaders := w.Header()["Set-Cookie"]

			if len(setCookieHeaders) != len(tt.expectedCookies) {
				t.Errorf("Mistmatch in Set-Cookie header length: %s\nExpected: %d\nGot: %d",
					tt.name, len(tt.expectedCookies), len(setCookieHeaders))
				return
			}

			if len(tt.expectedCookies) > 0 && setCookieHeaders[0] != tt.expectedCookies[0] {
				t.Errorf("Mismatch in Set-Cookie header: %s\nExpected: %s\nGot:      %s",
					tt.name, tt.expectedCookies[0], setCookieHeaders[0])
			}
		})
	}
}

// TestRoundTripper just copy request headers to the resposne.
type TestRoundTripper struct{}

func (rt TestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp := http.Response{}
	resp.Header = http.Header{}
	for k, vs := range req.Header {
		for _, v := range vs {
			resp.Header.Add(k, v)
		}
	}
	return &resp, nil
}

func TestTransportWithHeader(t *testing.T) {
	t.Parallel()
	client := &http.Client{}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "/foo", http.NoBody)
	req.Header.Set("Bar", "req_1")
	req.Header.Set("Foo", "req_1")

	// No default headers.
	client.Transport = &TransportWithHeader{
		RoundTripper: &TestRoundTripper{},
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.Header{
		"Bar": []string{"req_1"},
		"Foo": []string{"req_1"},
	}, resp.Header)

	// with default headers.
	client.Transport = &TransportWithHeader{
		RoundTripper: &TestRoundTripper{},
		Header: http.Header{
			"Foo": []string{"default_1", "default_2"},
		},
	}
	resp, err = client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.Header{
		"Bar": []string{"req_1"},
		"Foo": []string{"default_1", "default_2", "req_1"},
	}, resp.Header)
}

type roundTripperFunc func(req *http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestWithServerSideTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		url             string
		timeout         time.Duration
		expectedTimeout string
	}{
		{
			name:            "regular request",
			url:             "https://kubernetes.example/api/v1/pods",
			timeout:         time.Minute,
			expectedTimeout: "1m0s",
		},
		{
			name:            "preserves existing query parameters",
			url:             "https://kubernetes.example/api/v1/pods?limit=500&resourceVersion=123",
			timeout:         30 * time.Second,
			expectedTimeout: "30s",
		},
		{
			name:            "watch is left for the API server to classify",
			url:             "https://kubernetes.example/api/v1/pods?watch=true",
			timeout:         time.Minute,
			expectedTimeout: "1m0s",
		},
		{
			name:            "preserves explicit request timeout",
			url:             "https://kubernetes.example/api/v1/pods?timeout=5s",
			timeout:         time.Minute,
			expectedTimeout: "5s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var receivedRequest *http.Request
			inner := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				receivedRequest = req
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			wrapped := WithServerSideTimeout(tt.timeout)(inner)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, http.NoBody)
			require.NoError(t, err)
			originalRawQuery := req.URL.RawQuery

			resp, err := wrapped.RoundTrip(req)
			require.NoError(t, err)
			require.NotNil(t, receivedRequest)
			assert.Equal(t, tt.expectedTimeout, receivedRequest.URL.Query().Get("timeout"))
			assert.Equal(t, req.URL.Query().Get("limit"), receivedRequest.URL.Query().Get("limit"))
			assert.Equal(t, req.URL.Query().Get("resourceVersion"), receivedRequest.URL.Query().Get("resourceVersion"))
			_, hasDeadline := receivedRequest.Context().Deadline()
			assert.False(t, hasDeadline)
			assert.Equal(t, originalRawQuery, req.URL.RawQuery, "the original request must not be mutated")
			require.NoError(t, resp.Body.Close())
		})
	}
}

func TestWithServerSideTimeoutIsTransparentWrapper(t *testing.T) {
	t.Parallel()

	inner := &TestRoundTripper{}
	wrapped := WithServerSideTimeout(time.Minute)(inner)
	wrapper, ok := wrapped.(utilnet.RoundTripperWrapper)
	require.True(t, ok)
	assert.Same(t, inner, wrapper.WrappedRoundTripper())
}

func TestWithServerSideTimeoutUsesDefaultTransportWhenInnerIsNil(t *testing.T) {
	t.Parallel()

	wrapped := WithServerSideTimeout(time.Minute)(nil)
	wrapper, ok := wrapped.(utilnet.RoundTripperWrapper)
	require.True(t, ok)
	assert.Same(t, http.DefaultTransport, wrapper.WrappedRoundTripper())
}

func TestWithServerSideTimeoutDisabledReturnsInnerTransport(t *testing.T) {
	t.Parallel()

	inner := &TestRoundTripper{}
	assert.Same(t, inner, WithServerSideTimeout(0)(inner))
}

type trackingReadCloser struct {
	reader  io.Reader
	readErr error
	closed  bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	return r.reader.Read(p)
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

func TestRetryTransport(t *testing.T) {
	t.Parallel()

	t.Run("returns read error and closes body without calling inner transport", func(t *testing.T) {
		t.Parallel()

		readErr := errors.New("read failed")
		body := &trackingReadCloser{readErr: readErr}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/test", body)
		require.NoError(t, err)

		called := false
		inner := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		rt := WithRetry(2, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.ErrorIs(t, err, readErr)
		assert.Nil(t, resp)
		assert.False(t, called)
		assert.True(t, body.closed)
	})

	t.Run("preserves nil body without mutating caller request", func(t *testing.T) {
		t.Parallel()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/test", http.NoBody)
		require.NoError(t, err)
		// Explicitly test nil req.Body.
		req.Body = nil
		require.Nil(t, req.Body)

		var receivedReqs []*http.Request
		var receivedBodies []io.ReadCloser
		inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			receivedReqs = append(receivedReqs, r)
			receivedBodies = append(receivedBodies, r.Body)
			if len(receivedReqs) == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		rt := WithRetry(1, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())

		require.Len(t, receivedReqs, 2)
		assert.Nil(t, receivedBodies[0])
		assert.Nil(t, receivedBodies[1])
		assert.Nil(t, req.Body, "caller request body must remain nil")
		assert.NotSame(t, req, receivedReqs[0])
		assert.NotSame(t, req, receivedReqs[1])
	})

	t.Run("clones request, closes original body, and replays body across retries", func(t *testing.T) {
		t.Parallel()

		originalBody := &trackingReadCloser{reader: strings.NewReader("hello world")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/test", originalBody)
		require.NoError(t, err)

		var receivedReqs []*http.Request
		var attemptBodies []string
		inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			receivedReqs = append(receivedReqs, r)
			require.NotNil(t, r.Body)
			b, readErr := io.ReadAll(r.Body)
			require.NoError(t, readErr)
			attemptBodies = append(attemptBodies, string(b))
			if len(receivedReqs) < 3 {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		rt := WithRetry(2, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())

		assert.True(t, originalBody.closed, "original request body must be closed")
		assert.Same(t, originalBody, req.Body, "caller request body must not be mutated")
		assert.Equal(t, []string{"hello world", "hello world", "hello world"}, attemptBodies)
		require.Len(t, receivedReqs, 3)
		assert.NotSame(t, req, receivedReqs[0])
		assert.NotSame(t, req, receivedReqs[1])
		assert.NotSame(t, req, receivedReqs[2])
		assert.NotSame(t, receivedReqs[0], receivedReqs[1])
	})

	t.Run("reuses caller GetBody without buffering", func(t *testing.T) {
		t.Parallel()

		originalBody := &trackingReadCloser{reader: strings.NewReader("hello world")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/test", originalBody)
		require.NoError(t, err)

		getBodyCalls := 0
		req.GetBody = func() (io.ReadCloser, error) {
			getBodyCalls++
			return io.NopCloser(strings.NewReader("hello world")), nil
		}

		attempts := 0
		var attemptBodies []string
		inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				assert.Same(t, originalBody, r.Body, "first attempt should stream caller body without buffering")
				assert.Equal(t, 0, getBodyCalls, "GetBody should not be called on first attempt")
			}
			b, readErr := io.ReadAll(r.Body)
			require.NoError(t, readErr)
			attemptBodies = append(attemptBodies, string(b))
			if attempts == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		rt := WithRetry(1, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())

		assert.Equal(t, 1, getBodyCalls, "GetBody should be called once for the retry")
		assert.True(t, originalBody.closed, "original request body must be closed")
		assert.Same(t, originalBody, req.Body, "caller request body must not be mutated")
		assert.Equal(t, []string{"hello world", "hello world"}, attemptBodies)
	})

	t.Run("propagates GetBody error on retry", func(t *testing.T) {
		t.Parallel()

		getBodyErr := errors.New("getBody failed")
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/test", strings.NewReader("hello world"))
		require.NoError(t, err)
		req.GetBody = func() (io.ReadCloser, error) {
			return nil, getBodyErr
		}

		attempts := 0
		inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			_, _ = io.ReadAll(r.Body)
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		})

		rt := WithRetry(1, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.ErrorIs(t, err, getBodyErr)
		assert.Nil(t, resp)
		assert.Equal(t, 1, attempts)
	})

	t.Run("sets clonedReq.GetBody when buffering nil GetBody", func(t *testing.T) {
		t.Parallel()

		originalBody := &trackingReadCloser{reader: strings.NewReader("hello world")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/test", originalBody)
		require.NoError(t, err)
		req.GetBody = nil

		attempts := 0
		var getBodyOutputs []string
		inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			assert.Equal(t, int64(len("hello world")), r.ContentLength)
			require.NotNil(t, r.GetBody)
			rc, getErr := r.GetBody()
			require.NoError(t, getErr)
			b, readErr := io.ReadAll(rc)
			require.NoError(t, readErr)
			require.NoError(t, rc.Close())
			getBodyOutputs = append(getBodyOutputs, string(b))
			if attempts == 1 {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		rt := WithRetry(1, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())

		assert.True(t, originalBody.closed, "original request body must be closed")
		assert.Equal(t, []string{"hello world", "hello world"}, getBodyOutputs)
	})

	t.Run("fails fast on canceled context without buffering", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		pipeReader, pipeWriter := io.Pipe()
		t.Cleanup(func() { _ = pipeWriter.Close() })
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/test", pipeReader)
		require.NoError(t, err)
		require.Nil(t, req.GetBody)

		called := false
		inner := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		rt := WithRetry(1, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, resp)
		assert.False(t, called)
	})

	t.Run("does not buffer request body when maxRetries is zero", func(t *testing.T) {
		t.Parallel()

		originalBody := &trackingReadCloser{reader: strings.NewReader("streamed")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/test", originalBody)
		require.NoError(t, err)

		var innerBody string
		inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			assert.Same(t, req, r)
			assert.Same(t, originalBody, r.Body)
			assert.False(t, originalBody.closed, "body must not be pre-read or closed before inner RoundTrip")
			b, readErr := io.ReadAll(r.Body)
			require.NoError(t, readErr)
			require.NoError(t, r.Body.Close())
			innerBody = string(b)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		rt := WithRetry(0, time.Millisecond)(inner)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())

		assert.Equal(t, "streamed", innerBody)
		assert.True(t, originalBody.closed)
	})
}

func BenchmarkRetryTransportRoundTrip(b *testing.B) {
	payload := []byte("benchmark request payload")

	b.Run("maxRetries=0", func(b *testing.B) {
		inner := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		rt := WithRetry(0, time.Millisecond)(inner)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, "https://example.com/test", bytes.NewReader(payload))
			if err != nil {
				b.Fatal(err)
			}
			resp, err := rt.RoundTrip(req)
			if err != nil {
				b.Fatal(err)
			}
			_ = resp.Body.Close()
		}
	})

	b.Run("maxRetries=2", func(b *testing.B) {
		inner := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		rt := WithRetry(2, time.Millisecond)(inner)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, "https://example.com/test", bytes.NewReader(payload))
			if err != nil {
				b.Fatal(err)
			}
			resp, err := rt.RoundTrip(req)
			if err != nil {
				b.Fatal(err)
			}
			_ = resp.Body.Close()
		}
	})
}
