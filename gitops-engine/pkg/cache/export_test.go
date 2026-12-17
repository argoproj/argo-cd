package cache

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

// Test-only forwarders to engine methods, so white-box tests can drive one
// lifecycle step through the clusterCache they build.

// watchEngineOf returns c's engine as a *watchEngine.
func watchEngineOf(c *clusterCache) *watchEngine {
	return c.engine.(*watchEngine)
}

// sync isn't on syncEngine, so call it on the concrete engine.
func (c *clusterCache) sync() error {
	return watchEngineOf(c).sync()
}

func (c *clusterCache) startMissingWatches() error {
	return c.engine.startMissingWatches()
}

// stopWatching isn't on syncEngine, so call it on the concrete engine.
func (c *clusterCache) stopWatching(gk schema.GroupKind, ns string) {
	watchEngineOf(c).stopWatching(gk, ns)
}

func (c *clusterCache) recordEvent(event watch.EventType, un *unstructured.Unstructured) {
	watchEngineOf(c).recordEvent(event, un, nil, nil)
}
