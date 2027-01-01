package kube

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type retryTrackingBody struct {
	reader *strings.Reader
	closed bool
}

func (b *retryTrackingBody) Read(p []byte) (int, error) {
	return b.reader.Read(p)
}

func (b *retryTrackingBody) Close() error {
	b.closed = true
	return nil
}

type captureRoundTripper struct {
	responses []*http.Response
	calls     int
	bodies    []string
}

func (c *captureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	body := ""
	if r.Body != nil {
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		_ = r.Body.Close()
	}
	c.bodies = append(c.bodies, body)
	if c.calls > len(c.responses) {
		return c.responses[len(c.responses)-1], nil
	}
	return c.responses[c.calls-1], nil
}

func newRetryResponse(statusCode int, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Header:     make(http.Header),
		Body:       body,
	}
}

func TestFailureRetryRoundTripperReplaysBodyAndClosesResponseBody(t *testing.T) {
	t.Run("replays request body via GetBody and drains closed response body", func(t *testing.T) {
		firstBody := &retryTrackingBody{reader: strings.NewReader("first")}
		capture := &captureRoundTripper{responses: []*http.Response{
			newRetryResponse(http.StatusServiceUnavailable, firstBody),
			newRetryResponse(http.StatusOK, io.NopCloser(strings.NewReader("ok"))),
		}}
		tr := &failureRetryRoundTripper{
			roundTripper:                   capture,
			failureRetryCount:              1,
			failureRetryPeriodMilliSeconds: 0,
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://example.com/api", strings.NewReader("payload"))
		require.NoError(t, err)
		require.NotNil(t, req.GetBody)

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		defer func() {
			_ = resp.Body.Close()
		}()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 2, capture.calls)
		assert.Equal(t, []string{"payload", "payload"}, capture.bodies)
		assert.True(t, firstBody.closed)
		assert.Equal(t, 0, firstBody.reader.Len())
	})

	t.Run("buffers request body when GetBody is nil", func(t *testing.T) {
		firstBody := &retryTrackingBody{reader: strings.NewReader("first")}
		capture := &captureRoundTripper{responses: []*http.Response{
			newRetryResponse(http.StatusServiceUnavailable, firstBody),
			newRetryResponse(http.StatusOK, io.NopCloser(strings.NewReader("ok"))),
		}}
		tr := &failureRetryRoundTripper{
			roundTripper:                   capture,
			failureRetryCount:              1,
			failureRetryPeriodMilliSeconds: 0,
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://example.com/api", http.NoBody)
		require.NoError(t, err)
		req.Body = io.NopCloser(strings.NewReader("payload"))
		req.GetBody = nil
		req.ContentLength = int64(len("payload"))

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		defer func() {
			_ = resp.Body.Close()
		}()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 2, capture.calls)
		assert.Equal(t, []string{"payload", "payload"}, capture.bodies)
		assert.True(t, firstBody.closed)
		assert.Equal(t, 0, firstBody.reader.Len())
	})
}

// blockingBody blocks in Read until Close is called, simulating a server
// that sends response headers and then stalls before completing the body.
type blockingBody struct {
	closedCh chan struct{}
	once     sync.Once
}

func (b *blockingBody) Read([]byte) (int, error) {
	<-b.closedCh
	return 0, io.EOF
}

func (b *blockingBody) Close() error {
	b.once.Do(func() { close(b.closedCh) })
	return nil
}

func (b *blockingBody) isClosed() bool {
	select {
	case <-b.closedCh:
		return true
	default:
		return false
	}
}

// endlessBody never reaches EOF, simulating an unbounded failure body.
type endlessBody struct {
	closed bool
}

func (b *endlessBody) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func (b *endlessBody) Close() error {
	b.closed = true
	return nil
}

func TestFailureRetryRoundTripperBoundedDrain(t *testing.T) {
	oldTimeout := failureRetryDrainTimeout
	failureRetryDrainTimeout = 50 * time.Millisecond // restored below
	t.Cleanup(func() { failureRetryDrainTimeout = oldTimeout })

	t.Run("stalled response body does not block retry", func(t *testing.T) {
		stalled := &blockingBody{closedCh: make(chan struct{})}
		capture := &captureRoundTripper{responses: []*http.Response{
			newRetryResponse(http.StatusServiceUnavailable, stalled),
			newRetryResponse(http.StatusOK, io.NopCloser(strings.NewReader("ok"))),
		}}
		tr := &failureRetryRoundTripper{
			roundTripper:                   capture,
			failureRetryCount:              1,
			failureRetryPeriodMilliSeconds: 0,
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/api", http.NoBody)
		require.NoError(t, err)

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		defer func() {
			_ = resp.Body.Close()
		}()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 2, capture.calls)
		assert.True(t, stalled.isClosed())
	})

	t.Run("endless response body drain is byte-capped", func(t *testing.T) {
		endless := &endlessBody{}
		capture := &captureRoundTripper{responses: []*http.Response{
			newRetryResponse(http.StatusServiceUnavailable, endless),
			newRetryResponse(http.StatusOK, io.NopCloser(strings.NewReader("ok"))),
		}}
		tr := &failureRetryRoundTripper{
			roundTripper:                   capture,
			failureRetryCount:              1,
			failureRetryPeriodMilliSeconds: 0,
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/api", http.NoBody)
		require.NoError(t, err)

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		defer func() {
			_ = resp.Body.Close()
		}()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, 2, capture.calls)
		assert.True(t, endless.closed)
	})
}

func TestFailureRetryRoundTripperCanceledContextSkipsBuffering(t *testing.T) {
	capture := &captureRoundTripper{responses: []*http.Response{
		newRetryResponse(http.StatusOK, io.NopCloser(strings.NewReader("ok"))),
	}}
	tr := &failureRetryRoundTripper{
		roundTripper:                   capture,
		failureRetryCount:              1,
		failureRetryPeriodMilliSeconds: 0,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	pipeReader, pipeWriter := io.Pipe()
	t.Cleanup(func() { _ = pipeWriter.Close() })
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://example.com/api", pipeReader)
	require.NoError(t, err)
	require.Nil(t, req.GetBody)

	_, err = tr.RoundTrip(req)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, capture.calls)
}
