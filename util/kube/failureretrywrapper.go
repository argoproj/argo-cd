package kube

import (
	"bytes"
	"io"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"
)

type failureRetryRoundTripper struct {
	roundTripper                   http.RoundTripper
	failureRetryCount              int
	failureRetryPeriodMilliSeconds int
}

func shouldRetry(counter int, _ *http.Request, response *http.Response, err error) bool {
	if counter <= 0 {
		return false
	}
	if err != nil {
		if apierrors.IsInternalError(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
			apierrors.IsTooManyRequests(err) || utilnet.IsProbableEOF(err) || utilnet.IsConnectionReset(err) {
			return true
		}
	}
	if response != nil && (response.StatusCode == http.StatusGatewayTimeout || response.StatusCode == http.StatusServiceUnavailable) {
		return true
	}

	return false
}

// failureRetryDrainTimeout bounds how long a failed attempt's response body
// may be drained before retrying. It is a var so tests can shrink it.
var failureRetryDrainTimeout = time.Second

// maxFailureRetryDrainBytes caps how much of a failed attempt's response
// body is drained before retrying. Draining exists only to allow connection
// reuse, so neither a stalled nor an endless body may consume the retry
// budget (or block it indefinitely when there is no request deadline).
const maxFailureRetryDrainBytes = 1 << 20

// drainResponseBody discards a failed attempt's response body so the
// connection can be reused, then closes it. Draining is bounded by both a
// byte budget and failureRetryDrainTimeout: on timeout the body is closed
// (unblocking the copy) and the retry proceeds either way.
func drainResponseBody(body io.ReadCloser) {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(body, maxFailureRetryDrainBytes))
		close(done)
	}()
	timer := time.NewTimer(failureRetryDrainTimeout)
	select {
	case <-done:
	case <-timer.C:
		_ = body.Close()
		select {
		case <-done:
		case <-time.After(failureRetryDrainTimeout):
		}
	}
	timer.Stop()
	_ = body.Close()
}

func (frt *failureRetryRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	req, err := replayableRequest(r)
	if err != nil {
		return nil, err
	}
	resp, roundTimeErr := frt.roundTripper.RoundTrip(req)
	counter := frt.failureRetryCount
	for shouldRetry(counter, req, resp, roundTimeErr) {
		if resp != nil && resp.Body != nil {
			drainResponseBody(resp.Body)
		}
		log.Debug("failureRetryRoundTripper: ", req.URL.Path, " ", req.Method)
		time.Sleep(time.Duration(frt.failureRetryPeriodMilliSeconds) * time.Millisecond)
		req, err = replayRequest(req)
		if err != nil {
			return nil, err
		}
		resp, roundTimeErr = frt.roundTripper.RoundTrip(req)
		counter--
	}
	return resp, roundTimeErr
}

// replayableRequest makes sure a request body can be replayed for a retry.
// Requests created with a bytes, strings or file reader already have GetBody
// set by http.NewRequest. For other bodies, buffer the bytes once so retries
// do not resend an already-consumed (empty) body.
func replayableRequest(r *http.Request) (*http.Request, error) {
	if r.Body == nil || r.Body == http.NoBody || r.GetBody != nil {
		return r, nil
	}
	// Buffering reads the body to EOF; on an already-canceled request that
	// can block indefinitely (e.g. an io.Pipe body) before the transport
	// ever gets a chance to reject the request. Fail fast instead.
	if err := r.Context().Err(); err != nil {
		_ = r.Body.Close()
		return nil, err
	}
	bodyBytes, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	req := r.Clone(r.Context())
	req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyBytes)), nil
	}
	req.ContentLength = int64(len(bodyBytes))
	return req, nil
}

func replayRequest(r *http.Request) (*http.Request, error) {
	if r.Body == nil || r.Body == http.NoBody || r.GetBody == nil {
		return r, nil
	}
	body, err := r.GetBody()
	if err != nil {
		return nil, err
	}
	req := r.Clone(r.Context())
	req.Body = body
	return req, nil
}

// AddFailureRetryWrapper adds a transport wrapper which wraps a function call around each kubernetes request
func AddFailureRetryWrapper(config *rest.Config, failureRetryCount int, failureRetryPeriodSeconds int) *rest.Config {
	wrap := config.WrapTransport
	config.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		if wrap != nil {
			rt = wrap(rt)
		}
		return &failureRetryRoundTripper{
			roundTripper:                   rt,
			failureRetryCount:              failureRetryCount,
			failureRetryPeriodMilliSeconds: failureRetryPeriodSeconds,
		}
	}
	return config
}
