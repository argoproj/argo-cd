package cache

import (
	"errors"
	"strings"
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

// matching returns, under the lock, the error and info messages that contain substr. The cache's
// background goroutines log too, so tests only look at the messages they care about.
func (l *capturedLog) matching(substr string) (errs, infos []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.errors {
		if strings.Contains(m, substr) {
			errs = append(errs, m)
		}
	}
	for _, m := range l.infos {
		if strings.Contains(m, substr) {
			infos = append(infos, m)
		}
	}
	return errs, infos
}

func newCapturingCluster(t *testing.T) (*clusterCache, *capturedLog) {
	t.Helper()
	captured := &capturedLog{}
	cluster := newClusterWithOptions(t, []UpdateSettingsFunc{SetLogr(logr.New(captured))})
	t.Cleanup(func() { cluster.Invalidate() })
	require.NoError(t, cluster.EnsureSynced())
	return cluster, captured
}

func TestReconcileAPIServiceWatches_RetryThenSuccessLogsNoError(t *testing.T) {
	t.Parallel()
	cluster, captured := newCapturingCluster(t)
	engine := &flakyWatchEngine{watchEngine: watchEngineOf(cluster), store: cluster.store, group: "example.com", failures: 1}

	cluster.reconcileAPIServiceWatches(engine, "example.com", true)

	errs, infos := captured.matching("Failed to start missing watches")
	assert.Empty(t, errs, "a failure that a later attempt recovers from must not be logged at error level")
	assert.Len(t, infos, 1)
}

func TestReconcileAPIServiceWatches_FinalFailureLogsError(t *testing.T) {
	t.Parallel()
	cluster, captured := newCapturingCluster(t)
	engine := &flakyWatchEngine{watchEngine: watchEngineOf(cluster), store: cluster.store, group: "example.com", failures: 1}

	// waitForGroup=false reconciles once, so its failure is final.
	cluster.reconcileAPIServiceWatches(engine, "example.com", false)

	errs, _ := captured.matching("Failed to start missing watches")
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0], "aggregated discovery not ready")
}
