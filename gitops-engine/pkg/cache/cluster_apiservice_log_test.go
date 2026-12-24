package cache

import (
	"errors"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// flakyWatchEngine fails startMissingWatches until failures runs out, then
// marks group as watched, as discovery catching up with an APIService would.
type flakyWatchEngine struct {
	*watchEngine
	store    *store
	group    string
	failures int
}

func (e *flakyWatchEngine) startMissingWatches() error {
	if e.failures > 0 {
		e.failures--
		return errors.New("aggregated discovery not ready")
	}
	e.store.apisMeta[schema.GroupKind{Group: e.group, Kind: "Widget"}] = &apiMeta{watchCancel: func() {}}
	return nil
}

// capturedLog is a logr.LogSink that records error and info messages separately.
type capturedLog struct {
	mu     sync.Mutex
	errors []string
	infos  []string
}

func (l *capturedLog) Init(logr.RuntimeInfo)          {}
func (l *capturedLog) Enabled(int) bool               { return true }
func (l *capturedLog) WithValues(...any) logr.LogSink { return l }
func (l *capturedLog) WithName(string) logr.LogSink   { return l }
func (l *capturedLog) Info(_ int, msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.infos = append(l.infos, msg)
}

func (l *capturedLog) Error(err error, msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, msg+": "+err.Error())
}

func newCapturingCluster(t *testing.T) (*clusterCache, *capturedLog) {
	t.Helper()
	cluster := newClusterWithOptions(t, nil)
	t.Cleanup(func() { cluster.Invalidate() })
	require.NoError(t, cluster.EnsureSynced())
	captured := &capturedLog{}
	cluster.log = logr.New(captured)
	return cluster, captured
}

func TestReconcileAPIServiceWatches_RetryThenSuccessLogsNoError(t *testing.T) {
	t.Parallel()
	cluster, captured := newCapturingCluster(t)
	engine := &flakyWatchEngine{watchEngine: watchEngineOf(cluster), store: cluster.store, group: "example.com", failures: 1}

	cluster.reconcileAPIServiceWatches(engine, "example.com", true)

	assert.Empty(t, captured.errors, "a failure that a later attempt recovers from must not be logged at error level")
	assert.NotEmpty(t, captured.infos)
}

func TestReconcileAPIServiceWatches_FinalFailureLogsError(t *testing.T) {
	t.Parallel()
	cluster, captured := newCapturingCluster(t)
	engine := &flakyWatchEngine{watchEngine: watchEngineOf(cluster), store: cluster.store, group: "example.com", failures: 1}

	// waitForGroup=false reconciles once, so its failure is final.
	cluster.reconcileAPIServiceWatches(engine, "example.com", false)

	require.Len(t, captured.errors, 1)
	assert.Contains(t, captured.errors[0], "aggregated discovery not ready")
}
