package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserveParallelismWaitDuration(t *testing.T) {
	t.Parallel()
	m := NewMetricsServer()

	m.ObserveParallelismWaitDuration(50 * time.Millisecond)
	m.ObserveParallelismWaitDuration(3 * time.Second)
	m.ObserveParallelismWaitDuration(75 * time.Second)

	expected := `
# HELP argocd_repo_parallelism_wait_duration_seconds Time spent waiting for the repo-server manifest generation parallelism semaphore. Observed on every acquire attempt, including those that fail (e.g. context canceled).
# TYPE argocd_repo_parallelism_wait_duration_seconds histogram
argocd_repo_parallelism_wait_duration_seconds_bucket{le="0.1"} 1
argocd_repo_parallelism_wait_duration_seconds_bucket{le="0.25"} 1
argocd_repo_parallelism_wait_duration_seconds_bucket{le="0.5"} 1
argocd_repo_parallelism_wait_duration_seconds_bucket{le="1"} 1
argocd_repo_parallelism_wait_duration_seconds_bucket{le="2"} 1
argocd_repo_parallelism_wait_duration_seconds_bucket{le="4"} 2
argocd_repo_parallelism_wait_duration_seconds_bucket{le="10"} 2
argocd_repo_parallelism_wait_duration_seconds_bucket{le="20"} 2
argocd_repo_parallelism_wait_duration_seconds_bucket{le="60"} 2
argocd_repo_parallelism_wait_duration_seconds_bucket{le="120"} 3
argocd_repo_parallelism_wait_duration_seconds_bucket{le="+Inf"} 3
argocd_repo_parallelism_wait_duration_seconds_sum 78.05
argocd_repo_parallelism_wait_duration_seconds_count 3
`
	err := testutil.GatherAndCompare(m.PrometheusRegistry, strings.NewReader(expected), "argocd_repo_parallelism_wait_duration_seconds")
	require.NoError(t, err)
}

func TestParallelismWaitMetricRegistered(t *testing.T) {
	t.Parallel()
	m := NewMetricsServer()
	count := testutil.CollectAndCount(m.PrometheusRegistry, "argocd_repo_parallelism_wait_duration_seconds")
	assert.Equal(t, 1, count)
}

func TestRepoPhaseMetrics(t *testing.T) {
	t.Parallel()
	m := NewMetricsServer()

	m.ObserveRevisionResolutionDuration("git", "success", 250*time.Millisecond)
	m.IncRepoCacheCheck("manifest", "hit")
	m.IncRepoCacheCheck("manifest", "miss")
	m.IncRepoCacheCheck("manifest", "bypass")
	m.IncRepoLockWaiters()
	m.DecRepoLockWaiters()
	m.ObserveRepoLockWaitDuration(3 * time.Second)
	m.ObserveCheckoutDuration("success", 2*time.Second)
	m.ObserveManifestRenderDuration("helm", "success", time.Second)

	assertHistogramSampleCount(t, m.revisionResolutionHistogram.WithLabelValues("git", "success"), 1)
	assertHistogramSampleCount(t, m.lockWaitHistogram, 1)
	assertHistogramSampleCount(t, m.checkoutHistogram.WithLabelValues("success"), 1)
	assertHistogramSampleCount(t, m.manifestRenderHistogram.WithLabelValues("helm", "success"), 1)
	assert.InDelta(t, 1, testutil.ToFloat64(m.repoCacheCounter.WithLabelValues("manifest", "hit")), 0.001)
	assert.InDelta(t, 1, testutil.ToFloat64(m.repoCacheCounter.WithLabelValues("manifest", "miss")), 0.001)
	assert.InDelta(t, 1, testutil.ToFloat64(m.repoCacheCounter.WithLabelValues("manifest", "bypass")), 0.001)
	assert.InDelta(t, 0, testutil.ToFloat64(m.lockWaitersGauge), 0.001)
}

func assertHistogramSampleCount(t *testing.T, observer prometheus.Observer, expected uint64) {
	t.Helper()
	metric, ok := observer.(prometheus.Metric)
	require.True(t, ok)
	pb := &dto.Metric{}
	require.NoError(t, metric.Write(pb))
	assert.Equal(t, expected, pb.GetHistogram().GetSampleCount())
}
