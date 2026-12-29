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

func (frt *failureRetryRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	req, err := replayableRequest(r)
	if err != nil {
		return nil, err
	}
	resp, roundTimeErr := frt.roundTripper.RoundTrip(req)
	counter := frt.failureRetryCount
	for shouldRetry(counter, req, resp, roundTimeErr) {
		if resp != nil && resp.Body != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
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
