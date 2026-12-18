// Package cache provides a caching layer for Kubernetes cluster resources with support for
// hierarchical parent-child relationships, including cross-namespace relationships between
// cluster-scoped parents and namespaced children.
//
// The cache maintains:
//   - A complete index of all monitored resources in the cluster
//   - Hierarchical relationships between resources via owner references
//   - Cross-namespace relationships from cluster-scoped resources to namespaced children
//   - Efficient traversal of resource hierarchies for dependency analysis
//
// Key features:
//   - Watches cluster resources and maintains an in-memory cache synchronized with the cluster state
//   - Supports both same-namespace parent-child relationships and cross-namespace relationships
//   - Uses pre-computed indexes for efficient hierarchy traversal without full cluster scans
//   - Provides configurable namespaces and resource filtering
//   - Handles dynamic resource discovery including CRDs
//
// Cross-namespace hierarchy traversal:
// The cache supports discovering namespaced resources that are owned by cluster-scoped resources.
// This is essential for tracking resources like namespaced Deployments owned by cluster-scoped
// custom resources.
//
// The parentUIDToChildren index enables efficient O(1) cross-namespace traversal by mapping
// any resource's UID to its direct children, eliminating the need for O(n) graph building.
package cache

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/semaphore"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	authType1 "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/pager"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2/textlogger"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/tracing"
)

const (
	watchResourcesRetryTimeout = 1 * time.Second
	ClusterRetryTimeout        = 10 * time.Second

	// default duration before we invalidate entire cluster cache. Can be set to 0 to never invalidate cache
	defaultClusterResyncTimeout = 24 * time.Hour

	// default duration before restarting individual resource watch
	defaultWatchResyncTimeout = 10 * time.Minute

	// Same page size as in k8s.io/client-go/tools/pager/pager.go
	defaultListPageSize = 500
	// Prefetch only a single page
	defaultListPageBufferSize = 1
	// listSemaphore is used to limit the number of concurrent memory consuming operations on the
	// k8s list queries results.
	// Limit is required to avoid memory spikes during cache initialization.
	// The default limit of 50 is chosen based on experiments.
	defaultListSemaphoreWeight = 50
	// defaultEventProcessingInterval is the default interval for processing events
	defaultEventProcessingInterval = 100 * time.Millisecond
)

const (
	// RespectRbacDisabled default value for respectRbac
	RespectRbacDisabled = iota
	// RespectRbacNormal checks only api response for forbidden/unauthorized errors
	RespectRbacNormal
	// RespectRbacStrict checks both api response for forbidden/unauthorized errors and SelfSubjectAccessReview
	RespectRbacStrict
)

// callState tracks whether action() has been called on a resource during hierarchy iteration.
type callState int

const (
	notCalled  callState = iota // action() has not been called yet
	inProgress                  // action() is currently being processed (in call stack)
	completed                   // action() has been called and processing is complete
)

type apiMeta struct {
	namespaced bool
	// watchCancel stops the watch of all resources for this API. This gets called when the cache is invalidated or when
	// the watched API ceases to exist (e.g. a CRD gets deleted).
	watchCancel context.CancelFunc
}

type eventMeta struct {
	event watch.EventType
	un    *unstructured.Unstructured
	// appliedRV is the producing watch's newest applied resource version, advanced under c.lock.
	appliedRV *string
}

// ClusterInfo holds cluster cache stats
type ClusterInfo struct {
	// Server holds cluster API server URL
	Server string
	// K8SVersion holds Kubernetes version
	K8SVersion string
	// ResourcesCount holds number of observed Kubernetes resources
	ResourcesCount int
	// APIsCount holds number of observed Kubernetes API count
	APIsCount int
	// LastCacheSyncTime holds time of most recent cache synchronization
	LastCacheSyncTime *time.Time
	// SyncError holds most recent cache synchronization error
	SyncError error
	// APIResources holds list of API resources supported by the cluster
	APIResources []kube.APIResourceInfo
}

// OnEventHandler is a function that handles Kubernetes event
type OnEventHandler func(event watch.EventType, un *unstructured.Unstructured)

// OnProcessEventsHandler handles process events event
type OnProcessEventsHandler func(duration time.Duration, processedEventsNumber int)

// OnRelistDriftHandler reports how a watch relist of gk differed from the cache: listed objects missing from
// the cache or cached at a different resource version, counted apart when changed after the last event the
// cache applied.
type OnRelistDriftHandler func(gk schema.GroupKind, missing, stale, newerMissing, newerStale int)

// OnPopulateResourceInfoHandler returns additional resource metadata that should be stored in cache
type OnPopulateResourceInfoHandler func(un *unstructured.Unstructured, isRoot bool) (info any, cacheManifest bool)

// OnResourceUpdatedHandler handlers resource update event
type (
	OnResourceUpdatedHandler func(newRes *Resource, oldRes *Resource, namespaceResources map[kube.ResourceKey]*Resource)
	Unsubscribe              func()
)

type ClusterCache interface {
	// EnsureSynced checks cache state and synchronizes it if necessary
	EnsureSynced() error
	// GetServerVersion returns observed cluster version
	GetServerVersion() string
	// GetAPIResources returns information about observed API resources.
	// The returned list is a snapshot: it is replaced, never edited in place, when CRDs are
	// introduced or removed, so it can be iterated safely but may be stale. Callers must not modify it.
	GetAPIResources() []kube.APIResourceInfo
	// NewOpenAPISchemaResolver returns a resolver that fetches OpenAPI schemas of the cluster on
	// demand. Create one per operation: it keeps every schema it fetched.
	NewOpenAPISchemaResolver() kube.OpenAPISchemaResolver
	// Invalidate cache and executes callback that optionally might update cache settings
	Invalidate(opts ...UpdateSettingsFunc)
	// FindResources returns resources that matches given list of predicates from specified namespace or everywhere if specified namespace is empty
	FindResources(namespace string, predicates ...func(r *Resource) bool) map[kube.ResourceKey]*Resource
	// IterateHierarchyV2 iterates resource tree starting from the specified top level resources and executes callback for each resource in the tree.
	// The action callback returns true if iteration should continue and false otherwise.
	IterateHierarchyV2(keys []kube.ResourceKey, action func(resource *Resource, namespaceResources map[kube.ResourceKey]*Resource) bool)
	// IsNamespaced answers if specified group/kind is a namespaced resource API or not
	IsNamespaced(gk schema.GroupKind) (bool, error)
	// GetManagedLiveObjs helps finding matching live K8S resources for a given resources list.
	// The function returns all resources from cache for those `isManaged` function returns true and resources
	// specified in targetObjs list. isManaged runs with the cache's read lock
	// held, so it must not call back into the cache.
	GetManagedLiveObjs(targetObjs []*unstructured.Unstructured, isManaged func(r *Resource) bool) (map[kube.ResourceKey]*unstructured.Unstructured, error)
	// GetClusterInfo returns cluster cache statistics
	GetClusterInfo() ClusterInfo
	// OnResourceUpdated register event handler that is executed every time when resource get's updated in the cache
	OnResourceUpdated(handler OnResourceUpdatedHandler) Unsubscribe
	// OnEvent register event handler that is executed every time when new K8S event received
	OnEvent(handler OnEventHandler) Unsubscribe
	// OnProcessEventsHandler register event handler that is executed every time when events were processed
	OnProcessEventsHandler(handler OnProcessEventsHandler) Unsubscribe
	// OnRelistDrift register event handler that is executed every time a watch relist is compared with the cache.
	// The handler runs under the cache's write lock, so it must not call back into the cache.
	OnRelistDrift(handler OnRelistDriftHandler) Unsubscribe
}

type WeightedSemaphore interface {
	Acquire(ctx context.Context, n int64) error
	TryAcquire(n int64) bool
	Release(n int64)
}

type ListRetryFunc func(err error) bool

// NewClusterCache creates new instance of cluster cache
func NewClusterCache(config *rest.Config, opts ...UpdateSettingsFunc) *clusterCache {
	log := textlogger.NewLogger(textlogger.NewConfig())
	s := &store{
		settings:           Settings{ResourceHealthOverride: &noopSettings{}, ResourcesFilter: &noopSettings{}},
		apisMeta:           make(map[schema.GroupKind]*apiMeta),
		openAPISchemaCache: kube.NewOpenAPISchemaCache(),
		listPageSize:       defaultListPageSize,
		listPageBufferSize: defaultListPageBufferSize,
		listSemaphore:      semaphore.NewWeighted(defaultListSemaphoreWeight),
		resources:          make(map[kube.ResourceKey]*Resource),
		nsIndex:            make(map[string]map[kube.ResourceKey]*Resource),
		config:             config,
		kubectl: &kube.KubectlCmd{
			Log:    log,
			Tracer: tracing.NopTracer{},
		},
		syncStatus: clusterCacheSync{
			resyncTimeout: defaultClusterResyncTimeout,
			syncTime:      nil,
		},
		watchResyncTimeout:      defaultWatchResyncTimeout,
		clusterSyncRetryTimeout: ClusterRetryTimeout,
		eventProcessingInterval: defaultEventProcessingInterval,
		resourceUpdatedHandlers: map[uint64]OnResourceUpdatedHandler{},
		eventHandlers:           map[uint64]OnEventHandler{},
		processEventsHandlers:   map[uint64]OnProcessEventsHandler{},
		relistDriftHandlers:     map[uint64]OnRelistDriftHandler{},
		log:                     log,
		listRetryLimit:          1,
		listRetryUseBackoff:     false,
		listRetryFunc:           ListRetryFuncNever,
		manifestStorageType:     ManifestStorageJSON,
		manifestCompressionType: ManifestCompressionGZipBestSpeed,
		parentUIDToChildren:     make(map[types.UID]map[kube.ResourceKey]struct{}),
	}
	cache := &clusterCache{
		store:  s,
		engine: &watchEngine{c: s},
	}
	for i := range opts {
		opts[i](cache)
	}
	return cache
}

// store is the cluster cache state shared by every sync engine: the resource
// indexes, read paths, discovery, settings and event handlers.
//
// Engines depend on store, never the reverse; the few store methods that need
// the engine (handleCRDEvent, handleAPIServiceEvent, reconcileAPIServiceWatches)
// take it as a parameter.
// Settings stay here even when only one engine reads them, since
// UpdateSettingsFunc applies to the cache.
type store struct {
	syncStatus clusterCacheSync

	apisMeta              map[schema.GroupKind]*apiMeta
	batchEventsProcessing bool
	// serverVersion and apiResources are read by their
	// getters without c.lock, so writers publish a new value and never edit a
	// published one.
	serverVersion atomic.Pointer[string]
	apiResources  atomic.Pointer[[]kube.APIResourceInfo]
	// openAPISchemaCache shares the OpenAPI v3 index and types between the resolvers of this
	// cluster. It is invalidated when schemas may have changed.
	openAPISchemaCache *kube.OpenAPISchemaCache
	// namespacedResources maps each watched GroupKind to whether it is namespaced.
	// IsNamespaced reads it without c.lock, so writers publish a complete map
	// and never edit a published one.
	namespacedResources atomic.Pointer[map[schema.GroupKind]bool]

	// maximum time we allow watches to run before relisting the group/kind and restarting the watch
	watchResyncTimeout time.Duration
	// sync retry timeout for cluster when sync error happens
	clusterSyncRetryTimeout time.Duration
	// ticker interval for events processing
	eventProcessingInterval time.Duration

	// size of a page for list operations pager.
	listPageSize int64
	// number of pages to prefetch for list pager.
	listPageBufferSize int32
	listSemaphore      WeightedSemaphore

	// retry options for list operations
	listRetryLimit      int32
	listRetryUseBackoff bool
	listRetryFunc       ListRetryFunc

	// lock is a rw lock which protects the fields of clusterInfo
	lock      sync.RWMutex
	resources map[kube.ResourceKey]*Resource
	nsIndex   map[string]map[kube.ResourceKey]*Resource

	kubectl          kube.Kubectl
	log              logr.Logger
	config           *rest.Config
	namespaces       []string
	clusterResources bool
	settings         Settings

	handlersLock                sync.Mutex
	handlerKey                  uint64
	populateResourceInfoHandler OnPopulateResourceInfoHandler
	resourceUpdatedHandlers     map[uint64]OnResourceUpdatedHandler
	eventHandlers               map[uint64]OnEventHandler
	processEventsHandlers       map[uint64]OnProcessEventsHandler
	relistDriftHandlers         map[uint64]OnRelistDriftHandler

	respectRBAC int

	// manifestCompressionEnabled controls whether manifests are stored compressed or as raw *unstructured.Unstructured
	manifestCompressionEnabled bool
	// manifestStorageType controls the serialization format for cached manifests
	manifestStorageType ManifestStorageType
	// manifestCompressionType controls the compression algorithm for cached manifests
	manifestCompressionType ManifestCompressionType

	// Parent-to-children index for O(1) child lookup during hierarchy traversal
	// Maps any resource's UID to a set of its direct children's ResourceKeys
	// Using a set eliminates O(k) duplicate checking on insertions
	// Used for cross-namespace hierarchy traversal; namespaced traversal still builds a graph
	parentUIDToChildren map[types.UID]map[kube.ResourceKey]struct{}
}

// clusterCache implements ClusterCache: the shared store, plus the engine that
// loads and watches resources.
type clusterCache struct {
	*store

	// engine lives here rather than on store, so store never depends on it.
	engine syncEngine
}

type clusterCacheSync struct {
	// When using this struct:
	// 1) 'lock' mutex should be acquired when reading/writing from fields of this struct.
	// 2) The parent 'store.lock' does NOT need to be owned to r/w from fields of this struct (if it is owned, that is fine, but see below)
	// 3) To prevent deadlocks, do not acquire parent 'store.lock' after acquiring this lock; if you need both locks, always acquire the parent lock first
	lock          sync.Mutex
	syncTime      *time.Time
	syncError     error
	resyncTimeout time.Duration
}

// ListRetryFuncNever never retries on errors
func ListRetryFuncNever(_ error) bool {
	return false
}

// ListRetryFuncAlways always retries on errors
func ListRetryFuncAlways(_ error) bool {
	return true
}

// OnResourceUpdated register event handler that is executed every time when resource get's updated in the cache
func (c *store) OnResourceUpdated(handler OnResourceUpdatedHandler) Unsubscribe {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	key := c.handlerKey
	c.handlerKey++
	c.resourceUpdatedHandlers[key] = handler
	return func() {
		c.handlersLock.Lock()
		defer c.handlersLock.Unlock()
		delete(c.resourceUpdatedHandlers, key)
	}
}

func (c *store) getResourceUpdatedHandlers() []OnResourceUpdatedHandler {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	handlers := make([]OnResourceUpdatedHandler, 0, len(c.resourceUpdatedHandlers))
	for _, h := range c.resourceUpdatedHandlers {
		handlers = append(handlers, h)
	}
	return handlers
}

// OnEvent register event handler that is executed every time when new K8S event received
func (c *store) OnEvent(handler OnEventHandler) Unsubscribe {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	key := c.handlerKey
	c.handlerKey++
	c.eventHandlers[key] = handler
	return func() {
		c.handlersLock.Lock()
		defer c.handlersLock.Unlock()
		delete(c.eventHandlers, key)
	}
}

func (c *store) getEventHandlers() []OnEventHandler {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	handlers := make([]OnEventHandler, 0, len(c.eventHandlers))
	for _, h := range c.eventHandlers {
		handlers = append(handlers, h)
	}
	return handlers
}

// OnProcessEventsHandler register event handler that is executed every time when events were processed
func (c *store) OnProcessEventsHandler(handler OnProcessEventsHandler) Unsubscribe {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	key := c.handlerKey
	c.handlerKey++
	c.processEventsHandlers[key] = handler
	return func() {
		c.handlersLock.Lock()
		defer c.handlersLock.Unlock()
		delete(c.processEventsHandlers, key)
	}
}

func (c *store) getProcessEventsHandlers() []OnProcessEventsHandler {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	handlers := make([]OnProcessEventsHandler, 0, len(c.processEventsHandlers))
	for _, h := range c.processEventsHandlers {
		handlers = append(handlers, h)
	}
	return handlers
}

// OnRelistDrift register event handler that is executed every time a watch relist is compared with the cache
func (c *store) OnRelistDrift(handler OnRelistDriftHandler) Unsubscribe {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	key := c.handlerKey
	c.handlerKey++
	c.relistDriftHandlers[key] = handler
	return func() {
		c.handlersLock.Lock()
		defer c.handlersLock.Unlock()
		delete(c.relistDriftHandlers, key)
	}
}

func (c *store) getRelistDriftHandlers() []OnRelistDriftHandler {
	c.handlersLock.Lock()
	defer c.handlersLock.Unlock()
	handlers := make([]OnRelistDriftHandler, 0, len(c.relistDriftHandlers))
	for _, h := range c.relistDriftHandlers {
		handlers = append(handlers, h)
	}
	return handlers
}

// GetServerVersion returns observed cluster version
func (c *store) GetServerVersion() string {
	if v := c.serverVersion.Load(); v != nil {
		return *v
	}
	return ""
}

// GetAPIResources returns information about observed API resources
// This method is called frequently during reconciliation to pass API resource info to `helm template`
// The returned list is a snapshot: it is replaced, never edited in place, when CRDs are
// introduced or removed, so it can be iterated safely but may be stale. Callers must not modify it.
func (c *store) GetAPIResources() []kube.APIResourceInfo {
	if r := c.apiResources.Load(); r != nil {
		return *r
	}
	return nil
}

// NewOpenAPISchemaResolver returns a resolver that fetches OpenAPI schemas of the cluster on
// demand. Create one per operation: it keeps every schema it fetched.
func (c *store) NewOpenAPISchemaResolver() kube.OpenAPISchemaResolver {
	c.lock.RLock()
	config := c.config
	c.lock.RUnlock()
	return c.kubectl.NewOpenAPISchemaResolver(config, c.openAPISchemaCache)
}

// appendAPIResource publishes a copy of apiResources with info added, unless
// its GroupKind and version are already present. Callers must hold c.lock.
func (c *store) appendAPIResource(info kube.APIResourceInfo) {
	current := c.GetAPIResources()
	for i := range current {
		if current[i].GroupKind == info.GroupKind && current[i].GroupVersionResource.Version == info.GroupVersionResource.Version {
			return
		}
	}
	updated := append(slices.Clip(current), info) // Clip forces a copy
	c.apiResources.Store(&updated)
}

// deleteAPIResource publishes a copy of apiResources without info's GroupKind
// and version. Callers must hold c.lock.
func (c *store) deleteAPIResource(info kube.APIResourceInfo) {
	current := c.GetAPIResources()
	for i := range current {
		if current[i].GroupKind == info.GroupKind && current[i].GroupVersionResource.Version == info.GroupVersionResource.Version {
			updated := slices.Delete(slices.Clone(current), i, i+1)
			c.apiResources.Store(&updated)
			return
		}
	}
}

// deleteAPIResourcesOfGroupKind removes every version of gk from apiResources.
// Caller must hold c.lock.
func (c *store) deleteAPIResourcesOfGroupKind(gk schema.GroupKind) {
	current := c.GetAPIResources()
	updated := slices.DeleteFunc(slices.Clone(current), func(r kube.APIResourceInfo) bool {
		return r.GroupKind == gk
	})
	if len(updated) != len(current) {
		c.apiResources.Store(&updated)
	}
}

// crdVersionsToAPIResources returns one APIResourceInfo per version of the
// CRD in obj, only the served ones if servedOnly is set, or an error if obj
// doesn't decode. It never returns a partial result.
func (c *store) crdVersionsToAPIResources(obj *unstructured.Unstructured, servedOnly bool) ([]kube.APIResourceInfo, error) {
	crd := apiextensionsv1.CustomResourceDefinition{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &crd); err != nil {
		return nil, fmt.Errorf("failed to extract CRD from unstructured: %w", err)
	}
	resources := make([]kube.APIResourceInfo, 0, len(crd.Spec.Versions))
	for _, v := range crd.Spec.Versions {
		if servedOnly && !v.Served {
			continue
		}
		resources = append(resources, kube.APIResourceInfo{
			GroupKind: schema.GroupKind{
				Group: crd.Spec.Group, Kind: crd.Spec.Names.Kind,
			},
			GroupVersionResource: schema.GroupVersionResource{
				Group: crd.Spec.Group, Version: v.Name, Resource: crd.Spec.Names.Plural,
			},
			Meta: metav1.APIResource{
				Group:        crd.Spec.Group,
				SingularName: crd.Spec.Names.Singular,
				Namespaced:   crd.Spec.Scope == apiextensionsv1.NamespaceScoped,
				Name:         crd.Spec.Names.Plural,
				Kind:         crd.Spec.Names.Singular,
				Version:      v.Name,
				ShortNames:   crd.Spec.Names.ShortNames,
			},
			LabelSelector: c.settings.ResourcesFilter.GetLabelSelector(crd.Spec.Group, crd.Spec.Names.Kind, c.config.Host),
		})
	}
	return resources, nil
}

func (c *store) replaceResourceCache(gk schema.GroupKind, resources []*Resource, ns string) int {
	objByKey := make(map[kube.ResourceKey]*Resource, len(resources))
	for _, res := range resources {
		key := res.ResourceKey()
		objByKey[key] = res

		// update existing nodes
		oldRes := c.resources[key]
		if oldRes == nil || oldRes.ResourceVersion != res.ResourceVersion {
			c.onNodeUpdated(oldRes, res)
		}
	}

	removed := 0
	for key := range c.resources {
		if key.Kind != gk.Kind || key.Group != gk.Group || ns != "" && key.Namespace != ns {
			continue
		}

		if _, ok := objByKey[key]; !ok {
			c.onNodeRemoved(key)
			removed++
		}
	}
	return removed
}

func (c *store) newResource(un *unstructured.Unstructured) *Resource {
	return c.newResourceWithManifestSettings(un, c.populateResourceInfoHandler, c.manifestCompressionEnabled, c.manifestStorageType, c.manifestCompressionType)
}

func (c *store) newResourceWithManifestSettings(un *unstructured.Unstructured, populateResourceInfoHandler OnPopulateResourceInfoHandler, manifestCompressionEnabled bool, manifestStorageType ManifestStorageType, manifestCompressionType ManifestCompressionType) *Resource {
	ownerRefs, isInferredParentOf := c.resolveResourceReferences(un)

	cacheManifest := false
	var info any
	if populateResourceInfoHandler != nil {
		info, cacheManifest = populateResourceInfoHandler(un, len(ownerRefs) == 0)
	}
	var creationTimestamp *metav1.Time
	ct := un.GetCreationTimestamp()
	if !ct.IsZero() {
		creationTimestamp = &ct
	}
	resource := &Resource{
		ResourceVersion:    un.GetResourceVersion(),
		Ref:                kube.GetObjectRef(un),
		OwnerRefs:          ownerRefs,
		Info:               info,
		CreationTimestamp:  creationTimestamp,
		isInferredParentOf: isInferredParentOf,
	}
	if cacheManifest {
		if manifestCompressionEnabled {
			if err := resource.SetManifestWithCodec(un, manifestStorageType, manifestCompressionType); err != nil {
				c.log.Error(err, "Failed to compress manifest", "resource", kube.GetObjectRef(un))
				resource.Resource = un // fall back to uncompressed
			}
		} else {
			resource.Resource = un
		}
	}

	return resource
}

// setNode stores n and updates the indexes. Every upsert goes through it, so
// index maintenance lives in one place; callers decide whether to dispatch
// OnResourceUpdated. Caller must hold c.lock.
func (c *store) setNode(n *Resource) {
	key := n.ResourceKey()

	// Keep track of existing resource for index updates
	existing := c.resources[key]

	c.resources[key] = n
	c.updateIndexes(existing, n)
}

// updateIndexes updates nsIndex, parentUIDToChildren and inferred owner refs
// for n, which replaces existing (nil if n is new). Caller must hold c.lock.
func (c *store) updateIndexes(existing, n *Resource) {
	key := n.ResourceKey()
	ns, ok := c.nsIndex[key.Namespace]
	if !ok {
		ns = make(map[kube.ResourceKey]*Resource)
		c.nsIndex[key.Namespace] = ns
	}
	ns[key] = n

	// Update parent-to-children index for all resources with owner refs
	// This is always done, regardless of sync state, as it's cheap to maintain
	c.updateParentUIDToChildren(key, existing, n)

	// update inferred parent references
	nMightHaveInferredOwner := mightHaveInferredOwner(n)
	if n.isInferredParentOf != nil || nMightHaveInferredOwner {
		for k, v := range ns {
			// update child resource owner references
			if n.isInferredParentOf != nil && mightHaveInferredOwner(v) {
				shouldBeParent := n.isInferredParentOf(k)
				v.setOwnerRef(n.toOwnerRef(), shouldBeParent)
				// Update index inline for inferred ref changes.
				// Note: The removal case (shouldBeParent=false) is currently unreachable for
				// StatefulSet→PVC relationships because Kubernetes makes volumeClaimTemplates
				// immutable. We include it for defensive correctness and future-proofing.
				if n.Ref.UID != "" {
					if shouldBeParent {
						c.addToParentUIDToChildren(n.Ref.UID, k)
					} else {
						c.removeFromParentUIDToChildren(n.Ref.UID, k)
					}
				}
			}
			if nMightHaveInferredOwner && v.isInferredParentOf != nil {
				shouldBeParent := v.isInferredParentOf(key)
				n.setOwnerRef(v.toOwnerRef(), shouldBeParent)
				// Update index inline for inferred ref changes.
				// Note: The removal case (shouldBeParent=false) is currently unreachable for
				// StatefulSet→PVC relationships because Kubernetes makes volumeClaimTemplates
				// immutable. We include it for defensive correctness and future-proofing.
				if v.Ref.UID != "" {
					if shouldBeParent {
						c.addToParentUIDToChildren(v.Ref.UID, key)
					} else {
						c.removeFromParentUIDToChildren(v.Ref.UID, key)
					}
				}
			}
		}
	}
}

// addToParentUIDToChildren adds a child to the parent-to-children index
func (c *store) addToParentUIDToChildren(parentUID types.UID, childKey kube.ResourceKey) {
	// Get or create the set for this parent
	childrenSet := c.parentUIDToChildren[parentUID]
	if childrenSet == nil {
		childrenSet = make(map[kube.ResourceKey]struct{})
		c.parentUIDToChildren[parentUID] = childrenSet
	}
	// Add child to set (O(1) operation, automatically handles duplicates)
	childrenSet[childKey] = struct{}{}
}

// removeFromParentUIDToChildren removes a child from the parent-to-children index
func (c *store) removeFromParentUIDToChildren(parentUID types.UID, childKey kube.ResourceKey) {
	childrenSet := c.parentUIDToChildren[parentUID]
	if childrenSet == nil {
		return
	}

	// Remove child from set (O(1) operation)
	delete(childrenSet, childKey)

	// Clean up empty sets to avoid memory leaks
	if len(childrenSet) == 0 {
		delete(c.parentUIDToChildren, parentUID)
	}
}

// updateParentUIDToChildren updates the parent-to-children index when a resource's owner refs change
func (c *store) updateParentUIDToChildren(childKey kube.ResourceKey, oldResource *Resource, newResource *Resource) {
	// Build sets of old and new parent UIDs
	oldParents := make(map[types.UID]struct{})
	if oldResource != nil {
		for _, ref := range oldResource.OwnerRefs {
			if ref.UID != "" {
				oldParents[ref.UID] = struct{}{}
			}
		}
	}

	newParents := make(map[types.UID]struct{})
	for _, ref := range newResource.OwnerRefs {
		if ref.UID != "" {
			newParents[ref.UID] = struct{}{}
		}
	}

	// Remove from parents that are no longer in owner refs
	for oldUID := range oldParents {
		if _, exists := newParents[oldUID]; !exists {
			c.removeFromParentUIDToChildren(oldUID, childKey)
		}
	}

	// Add to parents that are new in owner refs
	for newUID := range newParents {
		if _, exists := oldParents[newUID]; !exists {
			c.addToParentUIDToChildren(newUID, childKey)
		}
	}
}

// Invalidate cache and executes callback that optionally might update cache settings
func (c *clusterCache) Invalidate(opts ...UpdateSettingsFunc) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.syncStatus.lock.Lock()
	c.syncStatus.syncTime = nil
	c.syncStatus.lock.Unlock()

	// Before the opts, as master cancelled watches: the engine tears down its
	// runtime state under the settings it was started with.
	c.engine.onInvalidate()
	for i := range opts {
		opts[i](c)
	}
	c.apisMeta = nil
	c.namespacedResources.Store(nil)
	c.openAPISchemaCache.Invalidate()
	c.log.Info("Invalidated cluster")
}

// clusterCacheSync's lock should be held before calling this method
func (syncStatus *clusterCacheSync) synced(clusterRetryTimeout time.Duration) bool {
	syncTime := syncStatus.syncTime

	if syncTime == nil {
		return false
	}
	if syncStatus.syncError != nil {
		return time.Now().Before(syncTime.Add(clusterRetryTimeout))
	}
	if syncStatus.resyncTimeout == 0 {
		// cluster resync timeout has been disabled
		return true
	}
	return time.Now().Before(syncTime.Add(syncStatus.resyncTimeout))
}

func runSynced(lock sync.Locker, action func() error) error {
	lock.Lock()
	defer lock.Unlock()
	return action()
}

// listResources creates list pager and enforces number of concurrent list requests
// The callback should not wait on any locks that may be held by other callers.
func (c *store) listResources(ctx context.Context, resClient dynamic.ResourceInterface, callback func(*pager.ListPager) error) (string, error) {
	if err := c.listSemaphore.Acquire(ctx, 1); err != nil {
		return "", fmt.Errorf("failed to acquire list semaphore: %w", err)
	}
	defer c.listSemaphore.Release(1)

	var retryCount int64
	resourceVersion := ""
	listPager := pager.New(func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		var res *unstructured.UnstructuredList
		var listRetry wait.Backoff

		if c.listRetryUseBackoff {
			listRetry = retry.DefaultBackoff
		} else {
			listRetry = retry.DefaultRetry
		}

		listRetry.Steps = int(c.listRetryLimit)
		err := retry.OnError(listRetry, c.listRetryFunc, func() error {
			var ierr error
			res, ierr = resClient.List(ctx, opts)
			if ierr != nil {
				// Log out a retry
				if c.listRetryLimit > 1 && c.listRetryFunc(ierr) {
					retryCount++
					c.log.Info(fmt.Sprintf("Error while listing resources: %v (try %d/%d)", ierr, retryCount, c.listRetryLimit))
				}
				// Ensure res is never nil even when there's an error
				if res == nil {
					res = &unstructured.UnstructuredList{}
				}
				//nolint:wrapcheck // wrap outside the retry
				return ierr
			}
			resourceVersion = res.GetResourceVersion()
			return nil
		})
		if err != nil {
			return res, fmt.Errorf("failed to list resources: %w", err)
		}
		return res, nil
	})
	listPager.PageBufferSize = c.listPageBufferSize
	listPager.PageSize = c.listPageSize

	return resourceVersion, callback(listPager)
}

// handleCRDEvent updates the API resources and watches for a CRD event. Call it
// without c.lock; it takes the lock around each API resource update and
// startMissingWatches.
func (c *store) handleCRDEvent(engine syncEngine, event watch.EventType, obj *unstructured.Unstructured) {
	c.openAPISchemaCache.Invalidate()
	// Only served versions are added, like a full sync does from discovery.
	// Deletion reads all versions, so it still finds the kind when none is served.
	resources, err := c.crdVersionsToAPIResources(obj, event != watch.Deleted)
	if err != nil {
		c.log.Error(err, "Failed to extract CRD resources")
	}

	// Log the kind the CRD defines, or its name if it did not decode.
	innerGroupKind := obj.GetName()
	if len(resources) > 0 {
		innerGroupKind = resources[0].GroupKind.String()
	}

	if event == watch.Deleted {
		if len(resources) > 0 {
			// Every version of the kind, including one an earlier event published
			// and the final spec no longer lists.
			_ = runSynced(&c.lock, func() error {
				c.deleteAPIResourcesOfGroupKind(resources[0].GroupKind)
				return nil
			})
		}
	} else {
		c.log.Info("Updating Kubernetes APIs and watches due to CRD event", "eventType", event, "groupKind", innerGroupKind)
		// add new CRD's groupkind to c.apigroups. Also on Modified: a CRD
		// re-listed before discovery served it reaches the next watch only as
		// Modified events, and appendAPIResource ignores known versions.
		if event == watch.Added || event == watch.Modified {
			_ = runSynced(&c.lock, func() error {
				for i := range resources {
					c.appendAPIResource(resources[i])
				}
				return nil
			})
		}
		if err := runSynced(&c.lock, engine.startMissingWatches); err != nil {
			c.log.Error(err, "Failed to start missing watch")
		}
	}
}

// handleCRDRelist reconciles the API resources and watches, and invalidates
// the OpenAPI schema cache, after the CRD watch has re-listed CRDs instead of resuming (watch resync
// timeout, or the watcher stopped). CRD events still pending when the previous
// watch stopped are dropped, and the new watch starts from the list's resource
// version, so handleCRDEvent never sees the Added events of CRDs created around
// that time. Without this, their kinds would be watched but missing from
// apiResources (and from Helm's --api-versions) until the next full sync.
// Failures are retried a few times, then left to the next watch resync, so the
// CRD watch still opens and handles CRD events meanwhile.
// Call it without c.lock; it takes the lock around startMissingWatches and the
// API resource update.
func (c *store) handleCRDRelist(engine syncEngine) {
	c.openAPISchemaCache.Invalidate()
	c.log.Info("Updating Kubernetes APIs and watches after re-listing CRDs")
	// Each round starts the watches first: the merge then runs a later and
	// unfiltered discovery, so every kind that just got a watch is also
	// published. Another round follows when a step failed, or when the merge
	// publishes a kind without a watch because it became served between the
	// two discovery calls.
	var startErr, mergeErr error
	err := wait.ExponentialBackoff(crdRelistBackoff, func() (bool, error) {
		startErr = runSynced(&c.lock, engine.startMissingWatches)
		unwatched := false
		mergeErr = runSynced(&c.lock, func() error {
			added, err := c.mergeDiscoveredAPIResources()
			unwatched = c.hasUnwatchedAPIResource(added)
			return err
		})
		return startErr == nil && mergeErr == nil && !unwatched, nil
	})
	if err == nil {
		return
	}
	switch {
	case mergeErr != nil:
		c.log.Error(mergeErr, "Failed to update api resources after re-listing CRDs; retrying on the next watch resync")
	case startErr != nil:
		c.log.Error(startErr, "Failed to start missing watches after re-listing CRDs; they start on the next CRD event or resync")
	default:
		c.log.Info("Discovery kept serving new kinds after re-listing CRDs; their watches start on the next CRD event or resync")
	}
}

// crdRelistBackoff bounds the watch and discovery rounds of handleCRDRelist.
var crdRelistBackoff = wait.Backoff{
	Duration: 500 * time.Millisecond,
	Factor:   1.5,
	Steps:    3,
}

// hasUnwatchedAPIResource reports whether apis holds a kind that should be
// watched but has no watch. Caller must hold c.lock.
func (c *store) hasUnwatchedAPIResource(apis []kube.APIResourceInfo) bool {
	// No watches until the next sync, which starts them all.
	if c.apisMeta == nil {
		return false
	}
	for i := range apis {
		gk := apis[i].GroupKind
		if _, ok := c.apisMeta[gk]; !ok && !c.settings.ResourcesFilter.IsExcludedResource(gk.Group, gk.Kind, c.config.Host) {
			return true
		}
	}
	return false
}

// mergeDiscoveredAPIResources adds to apiResources every API resource the
// cluster currently serves that it doesn't contain yet. Like Added CRD events,
// it never removes entries, so a kind added from a CRD event that discovery
// doesn't serve yet is kept. It returns the entries it added. Caller must hold
// c.lock.
func (c *store) mergeDiscoveredAPIResources() ([]kube.APIResourceInfo, error) {
	discovered, err := c.kubectl.GetAPIResources(c.config, false, NewNoopSettings())
	if err != nil {
		return nil, fmt.Errorf("failed to get api resources: %w", err)
	}
	type gkv struct {
		gk      schema.GroupKind
		version string
	}
	current := c.GetAPIResources()
	known := make(map[gkv]bool, len(current))
	for i := range current {
		known[gkv{current[i].GroupKind, current[i].GroupVersionResource.Version}] = true
	}
	updated := slices.Clip(current) // Clip forces a copy on the first append
	for i := range discovered {
		key := gkv{discovered[i].GroupKind, discovered[i].GroupVersionResource.Version}
		if !known[key] {
			known[key] = true
			updated = append(updated, discovered[i])
		}
	}
	if len(updated) == len(current) {
		return nil, nil
	}
	c.apiResources.Store(&updated)
	return updated[len(current):], nil
}

// handleAPIServiceEvent re-runs discovery when an aggregated API becomes
// available or is removed, so kinds that weren't served at startup get
// watched without waiting for a resync. Call it without c.lock.
func (c *store) handleAPIServiceEvent(engine syncEngine, event watch.EventType, obj *unstructured.Unstructured) {
	c.openAPISchemaCache.Invalidate()
	deleted := event == watch.Deleted
	if !deleted && !isAPIServiceAvailable(obj) {
		return
	}
	// The kube-apiserver's aggregated discovery can lag behind an
	// APIService reporting Available, so the group may not be served yet
	// when we first re-run discovery. Reconcile watches with a bounded
	// retry (in a goroutine to avoid blocking the event source) until the
	// APIService's own group is served or we exhaust our attempts.
	group, _, _ := unstructured.NestedString(obj.Object, "spec", "group")
	c.log.Info("Reconciling Kubernetes APIs and watches due to APIService event", "eventType", event, "name", obj.GetName(), "group", group)
	go c.reconcileAPIServiceWatches(engine, group, !deleted)
}

// reconcileAPIServiceWatches re-runs discovery and starts any missing watches in
// response to an APIService event. Aggregated discovery can lag behind an
// APIService reporting Available, so when waitForGroup is true (Added/Modified
// while Available) it retries with exponential backoff (9 attempts, intervals
// growing 500ms -> ~8.5s for a ~25s total budget) until the APIService's group
// is served by the cluster (i.e. a watch for it has been started) or the attempts
// are exhausted. For deletions it reconciles once.
func (c *store) reconcileAPIServiceWatches(engine syncEngine, group string, waitForGroup bool) {
	err := wait.ExponentialBackoff(wait.Backoff{
		Duration: 500 * time.Millisecond,
		Factor:   1.5,
		Steps:    9,
	}, func() (bool, error) {
		if err := runSynced(&c.lock, engine.startMissingWatches); err != nil {
			c.log.Error(err, "Failed to start missing watches after APIService event")
		}
		return !waitForGroup || group == "" || c.isGroupWatched(group), nil
	})
	if err != nil {
		c.log.Info("Aggregated API group is not served by discovery yet after retries; it will be picked up on the next resync", "group", group)
	}
}

// isGroupWatched reports whether the cache has started watching any resource in
// the given API group.
func (c *store) isGroupWatched(group string) bool {
	c.lock.RLock()
	defer c.lock.RUnlock()
	for gk := range c.apisMeta {
		if gk.Group == group {
			return true
		}
	}
	return false
}

// isAPIServiceAvailable reports whether the given APIService object has an
// Available condition set to True, indicating its backing (aggregated) apiserver
// is ready to serve its API group.
func isAPIServiceAvailable(obj *unstructured.Unstructured) bool {
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, condition := range conditions {
		cond, ok := condition.(map[string]any)
		if !ok {
			continue
		}
		if cond["type"] == "Available" {
			return cond["status"] == "True"
		}
	}
	return false
}

// processApi processes all the resources for a given API. First we construct an API client for the given API. Then we
// call the callback. If we're managing the whole cluster, we call the callback with the client and an empty namespace.
// If we're managing specific namespaces, we call the callback for each namespace.
func (c *store) processApi(client dynamic.Interface, api kube.APIResourceInfo, callback func(resClient dynamic.ResourceInterface, ns string) error) error {
	resClient := client.Resource(api.GroupVersionResource)
	switch {
	// if manage whole cluster or resource is cluster level and cluster resources enabled
	case len(c.namespaces) == 0 || (!api.Meta.Namespaced && c.clusterResources):
		return callback(resClient, "")
	// if manage some namespaces and resource is namespaced
	case len(c.namespaces) != 0 && api.Meta.Namespaced:
		for _, ns := range c.namespaces {
			err := callback(resClient.Namespace(ns), ns)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// isRestrictedResource checks if the kube api call is unauthorized or forbidden
func (c *store) isRestrictedResource(err error) bool {
	return c.respectRBAC != RespectRbacDisabled && (apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err))
}

// checkPermission runs a self subject access review to check if the controller has permissions to list the resource
func (c *store) checkPermission(ctx context.Context, reviewInterface authType1.SelfSubjectAccessReviewInterface, api kube.APIResourceInfo) (keep bool, err error) {
	sar := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: "*",
				Verb:      "list", // uses list verb to check for permissions
				Resource:  api.GroupVersionResource.Resource,
			},
		},
	}

	switch {
	// if manage whole cluster or resource is cluster level and cluster resources enabled
	case len(c.namespaces) == 0 || (!api.Meta.Namespaced && c.clusterResources):
		resp, err := reviewInterface.Create(ctx, sar, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to create self subject access review: %w", err)
		}
		if resp != nil && resp.Status.Allowed {
			return true, nil
		}
		// unsupported, remove from watch list
		return false, nil
	// if manage some namespaces and resource is namespaced
	case len(c.namespaces) != 0 && api.Meta.Namespaced:
		for _, ns := range c.namespaces {
			sar.Spec.ResourceAttributes.Namespace = ns
			resp, err := reviewInterface.Create(ctx, sar, metav1.CreateOptions{})
			if err != nil {
				return false, fmt.Errorf("failed to create self subject access review: %w", err)
			}
			if resp != nil && resp.Status.Allowed {
				return true, nil
			}
		}
		// unsupported, remove from watch list
		return false, nil
	}
	// checkPermission follows the same logic of determining namespace/cluster resource as the processApi function
	// so if neither of the cases match it means the controller will not watch for it so it is safe to return true.
	return true, nil
}

// EnsureSynced checks cache state and synchronizes it if necessary
func (c *clusterCache) EnsureSynced() error {
	syncStatus := &c.syncStatus

	// first check if cluster is synced *without acquiring the full clusterCache lock*
	syncStatus.lock.Lock()
	if syncStatus.synced(c.clusterSyncRetryTimeout) {
		syncError := syncStatus.syncError
		syncStatus.lock.Unlock()
		return syncError
	}
	syncStatus.lock.Unlock() // release the lock, so that we can acquire the parent lock (see struct comment re: lock acquisition ordering)

	return c.engine.ensureSynced()
}

func (c *store) FindResources(namespace string, predicates ...func(r *Resource) bool) map[kube.ResourceKey]*Resource {
	c.lock.RLock()
	defer c.lock.RUnlock()
	result := map[kube.ResourceKey]*Resource{}
	resources := c.resources
	if namespace != "" {
		resources = c.nsIndex[namespace] // nil, so nothing to iterate, if the namespace has no resources
	}

	for k, r := range resources {
		matches := true
		for i := range predicates {
			if !predicates[i](r) {
				matches = false
				break
			}
		}

		if matches {
			result[k] = r
		}
	}
	return result
}

// IterateHierarchyV2 iterates through the hierarchy of resources starting from the given keys.
// It efficiently traverses parent-child relationships, including cross-namespace relationships
// between cluster-scoped parents and namespaced children, using pre-computed indexes.
func (c *store) IterateHierarchyV2(keys []kube.ResourceKey, action func(resource *Resource, namespaceResources map[kube.ResourceKey]*Resource) bool) {
	c.lock.RLock()
	defer c.lock.RUnlock()

	// Track whether action() has been called on each resource (notCalled/inProgress/completed).
	// This is shared across processNamespaceHierarchy and processCrossNamespaceChildren.
	// Note: This is distinct from 'crossNSTraversed' in processCrossNamespaceChildren, which tracks
	// whether we've traversed a cluster-scoped key's cross-namespace children.
	actionCallState := make(map[kube.ResourceKey]callState)

	// Group keys by namespace for efficient processing
	keysPerNamespace := make(map[string][]kube.ResourceKey)
	for _, key := range keys {
		_, ok := c.resources[key]
		if !ok {
			continue
		}
		keysPerNamespace[key.Namespace] = append(keysPerNamespace[key.Namespace], key)
	}

	// Process namespaced resources with standard hierarchy
	for namespace, namespaceKeys := range keysPerNamespace {
		nsNodes := c.nsIndex[namespace]
		c.processNamespaceHierarchy(namespaceKeys, nsNodes, actionCallState, action)
	}

	// Process pre-computed cross-namespace children
	if clusterKeys, ok := keysPerNamespace[""]; ok {
		// Track which cluster-scoped keys have had their cross-namespace children traversed.
		// This is distinct from 'actionCallState' - a resource may have had action() called
		// (i.e., its actionCallState is in the completed state) but not yet had its cross-namespace
		// children traversed. This prevents infinite recursion when resources have circular
		// ownerReferences.
		crossNSTraversed := make(map[kube.ResourceKey]bool)
		c.processCrossNamespaceChildren(clusterKeys, actionCallState, crossNSTraversed, action)
	}
}

// processCrossNamespaceChildren processes namespaced children of cluster-scoped resources
// This enables traversing from cluster-scoped parents to their namespaced children across namespace boundaries.
// It also handles multi-level hierarchies where cluster-scoped resources own other cluster-scoped resources
// that in turn own namespaced resources (e.g., Provider -> ProviderRevision -> Deployment in Crossplane).
// The crossNSTraversed map tracks which keys have already been processed to prevent infinite recursion
// from circular ownerReferences (e.g., a resource that owns itself).
func (c *store) processCrossNamespaceChildren(
	clusterScopedKeys []kube.ResourceKey,
	actionCallState map[kube.ResourceKey]callState,
	crossNSTraversed map[kube.ResourceKey]bool,
	action func(resource *Resource, namespaceResources map[kube.ResourceKey]*Resource) bool,
) {
	for _, clusterKey := range clusterScopedKeys {
		// Skip if already processed (cycle detection)
		if crossNSTraversed[clusterKey] {
			continue
		}
		crossNSTraversed[clusterKey] = true

		// Get cluster-scoped resource to access its UID
		clusterResource := c.resources[clusterKey]
		if clusterResource == nil {
			continue
		}

		// Use parent-to-children index for O(1) lookup of direct children
		childrenSet := c.parentUIDToChildren[clusterResource.Ref.UID]
		for childKey := range childrenSet {
			child := c.resources[childKey]
			if child == nil {
				continue
			}

			alreadyProcessed := actionCallState[childKey] != notCalled

			// If child is cluster-scoped and action() was already called by processNamespaceHierarchy,
			// we still need to recursively check for its cross-namespace children.
			// This handles multi-level hierarchies like: ClusterScoped -> ClusterScoped -> Namespaced
			// (e.g., Crossplane's Provider -> ProviderRevision -> Deployment)
			if alreadyProcessed {
				if childKey.Namespace == "" {
					// Recursively process cross-namespace children of this cluster-scoped child
					// The crossNSTraversed map prevents infinite recursion on circular ownerReferences
					c.processCrossNamespaceChildren([]kube.ResourceKey{childKey}, actionCallState, crossNSTraversed, action)
				}
				continue
			}

			// Get namespace nodes for this child
			nsNodes := c.nsIndex[childKey.Namespace]
			if nsNodes == nil {
				continue
			}

			// Process this child
			if action(child, nsNodes) {
				actionCallState[childKey] = inProgress
				// Recursively process descendants using index-based traversal
				c.iterateChildrenUsingIndex(child, nsNodes, actionCallState, action)

				// If this child is also cluster-scoped, recursively process its cross-namespace children
				if childKey.Namespace == "" {
					c.processCrossNamespaceChildren([]kube.ResourceKey{childKey}, actionCallState, crossNSTraversed, action)
				}

				actionCallState[childKey] = completed
			}
		}
	}
}

// iterateChildrenUsingIndex recursively processes a resource's children using the parentUIDToChildren index
// This replaces graph-based traversal with O(1) index lookups
func (c *store) iterateChildrenUsingIndex(
	parent *Resource,
	nsNodes map[kube.ResourceKey]*Resource,
	actionCallState map[kube.ResourceKey]callState,
	action func(resource *Resource, namespaceResources map[kube.ResourceKey]*Resource) bool,
) {
	// Look up direct children of this parent using the index
	childrenSet := c.parentUIDToChildren[parent.Ref.UID]
	for childKey := range childrenSet {
		if actionCallState[childKey] != notCalled {
			continue // action() already called or in progress
		}

		child := c.resources[childKey]
		if child == nil {
			continue
		}

		// Only process children in the same namespace (for within-namespace traversal)
		// Cross-namespace children are handled by the outer loop in processCrossNamespaceChildren
		if child.Ref.Namespace != parent.Ref.Namespace {
			continue
		}

		if action(child, nsNodes) {
			actionCallState[childKey] = inProgress
			// Recursively process this child's descendants
			c.iterateChildrenUsingIndex(child, nsNodes, actionCallState, action)
			actionCallState[childKey] = completed
		}
	}
}

// processNamespaceHierarchy processes hierarchy for keys within a single namespace
func (c *store) processNamespaceHierarchy(
	namespaceKeys []kube.ResourceKey,
	nsNodes map[kube.ResourceKey]*Resource,
	actionCallState map[kube.ResourceKey]callState,
	action func(resource *Resource, namespaceResources map[kube.ResourceKey]*Resource) bool,
) {
	// The graph of the whole namespace is expensive, so it is only built once a key's children are
	// wanted. A caller whose action turns down every key never pays for it.
	var graph map[kube.ResourceKey]map[types.UID]*Resource
	for _, key := range namespaceKeys {
		res := c.resources[key]
		if actionCallState[key] == completed || !action(res, nsNodes) {
			continue
		}
		if graph == nil {
			graph = buildGraph(nsNodes)
		}
		actionCallState[key] = inProgress
		for _, child := range graph[key] {
			if actionCallState[child.ResourceKey()] == notCalled && action(child, nsNodes) {
				child.iterateChildrenV2(graph, nsNodes, actionCallState, func(err error, child *Resource, namespaceResources map[kube.ResourceKey]*Resource) bool {
					if err != nil {
						c.log.V(2).Info(err.Error())
						return false
					}
					return action(child, namespaceResources)
				})
			}
		}
		actionCallState[key] = completed
	}
}

func buildGraph(nsNodes map[kube.ResourceKey]*Resource) map[kube.ResourceKey]map[types.UID]*Resource {
	// Prepare to construct a graph
	// UIDs are almost always unique, so keep one node per UID and put the rest
	// (same object served by two groups, or empty UIDs) aside, rather than
	// allocating a slice per node.
	nodesByUID := make(map[types.UID]*Resource, len(nsNodes))
	var moreByUID map[types.UID][]*Resource
	for _, node := range nsNodes {
		if _, ok := nodesByUID[node.Ref.UID]; ok {
			if moreByUID == nil {
				moreByUID = map[types.UID][]*Resource{}
			}
			moreByUID[node.Ref.UID] = append(moreByUID[node.Ref.UID], node)
			continue
		}
		nodesByUID[node.Ref.UID] = node
	}

	// In graph, the key is the parent and the value is a list of children.
	graph := make(map[kube.ResourceKey]map[types.UID]*Resource)
	link := func(uidNode, childNode *Resource) {
		uidNodeKey := uidNode.ResourceKey()
		// Update the graph for this owner to include the child.
		children, ok := graph[uidNodeKey]
		if !ok {
			children = make(map[types.UID]*Resource)
			graph[uidNodeKey] = children
		}
		r, ok := children[childNode.Ref.UID]
		if !ok {
			children[childNode.Ref.UID] = childNode
		} else if r != nil {
			// The object might have multiple children with the same UID (e.g. replicaset from apps and extensions group).
			// It is ok to pick any object, but we need to make sure we pick the same child after every refresh.
			key1 := r.ResourceKey()
			key2 := childNode.ResourceKey()
			if key1.String() > key2.String() {
				children[childNode.Ref.UID] = childNode
			}
		}
	}

	// Loop through all nodes, calling each one "childNode," because we're only bothering with it if it has a parent.
	for _, childNode := range nsNodes {
		for _, ownerRef := range childNode.OwnerRefs {
			// Resolve empty owner-ref UIDs into a local variable only. childNode is shared
			// cache state and IterateHierarchyV2 may run concurrently under RLock.
			ownerUID := ownerRef.UID
			if ownerUID == "" {
				// First, backfill UID of inferred owner child references.
				group, err := schema.ParseGroupVersion(ownerRef.APIVersion)
				if err != nil {
					// APIVersion is invalid, so we couldn't find the parent.
					continue
				}
				graphKeyNode, ok := nsNodes[kube.ResourceKey{Group: group.Group, Kind: ownerRef.Kind, Namespace: childNode.Ref.Namespace, Name: ownerRef.Name}]
				if !ok {
					// No resource found with the given graph key, so move on.
					continue
				}
				ownerUID = graphKeyNode.Ref.UID
			}

			// Now that we have the UID of the parent, update the graph.
			if uidNode, ok := nodesByUID[ownerUID]; ok {
				link(uidNode, childNode)
				for _, uidNode := range moreByUID[ownerUID] {
					link(uidNode, childNode)
				}
			}
		}
	}
	return graph
}

// loadNamespacedResources returns the published namespacedResources map, which
// callers must not modify.
func (c *store) loadNamespacedResources() map[schema.GroupKind]bool {
	if m := c.namespacedResources.Load(); m != nil {
		return *m
	}
	return nil
}

// IsNamespaced answers if specified group/kind is a namespaced resource API or not
func (c *store) IsNamespaced(gk schema.GroupKind) (bool, error) {
	if isNamespaced, ok := c.loadNamespacedResources()[gk]; ok {
		return isNamespaced, nil
	}
	return false, apierrors.NewNotFound(schema.GroupResource{Group: gk.Group}, "")
}

func (c *store) managesNamespace(namespace string) bool {
	return slices.Contains(c.namespaces, namespace)
}

// GetManagedLiveObjs helps finding matching live K8S resources for a given resources list.
// The function returns all resources from cache for those `isManaged` function returns true and resources
// specified in targetObjs list. isManaged runs with the cache's read lock held,
// so it must not call back into the cache.
func (c *store) GetManagedLiveObjs(targetObjs []*unstructured.Unstructured, isManaged func(r *Resource) bool) (map[kube.ResourceKey]*unstructured.Unstructured, error) {
	// Shallow-copy the matches so manifests can be decoded after unlocking
	// without depending on how the cache updates a stored Resource.
	managed := map[kube.ResourceKey]*Resource{}
	targets := make(map[kube.ResourceKey]*Resource, len(targetObjs))
	var watchedGKs map[schema.GroupKind]struct{}
	if err := func() error {
		c.lock.RLock()
		defer c.lock.RUnlock() // deferred: isManaged is caller code and may panic
		for _, o := range targetObjs {
			if len(c.namespaces) > 0 {
				if o.GetNamespace() == "" && !c.clusterResources {
					return fmt.Errorf("cluster level %s %q can not be managed when in namespaced mode", o.GetKind(), o.GetName())
				} else if o.GetNamespace() != "" && !c.managesNamespace(o.GetNamespace()) {
					return fmt.Errorf("namespace %q for %s %q is not managed", o.GetNamespace(), o.GetKind(), o.GetName())
				}
			}
		}
		for k, v := range c.resources {
			// The cheap checks first: they rule out most resources without calling isManaged.
			if len(v.OwnerRefs) == 0 && v.HasManifest() && isManaged(v) {
				r := *v
				managed[k] = &r
			}
		}
		for _, o := range targetObjs {
			key := kube.GetResourceKey(o)
			if v, ok := c.resources[key]; ok {
				r := *v
				targets[key] = &r
			}
		}
		watchedGKs = make(map[schema.GroupKind]struct{}, len(c.apisMeta))
		for gk := range c.apisMeta {
			watchedGKs[gk] = struct{}{}
		}
		return nil
	}(); err != nil {
		return nil, err
	}

	managedObjs := make(map[kube.ResourceKey]*unstructured.Unstructured)
	// decode the manifests of the resources associated with the app
	for key, o := range managed {
		if manifest, err := o.GetManifest(); err != nil {
			c.log.Error(err, "Failed to decompress manifest", "resource", o.Ref)
		} else {
			managedObjs[key] = manifest
		}
	}
	// but are simply missing our label
	lock := &sync.Mutex{}
	err := kube.RunAllAsync(len(targetObjs), func(i int) error {
		targetObj := targetObjs[i]
		key := kube.GetResourceKey(targetObj)
		lock.Lock()
		managedObj := managedObjs[key]
		lock.Unlock()

		if managedObj == nil {
			if existingObj, exists := targets[key]; exists {
				if existingObj.HasManifest() {
					if manifest, err := existingObj.GetManifest(); err != nil {
						return fmt.Errorf("failed to decompress manifest: %w", err)
					} else {
						managedObj = manifest
					}
				} else {
					var err error
					managedObj, err = c.kubectl.GetResource(context.TODO(), c.config, targetObj.GroupVersionKind(), existingObj.Ref.Name, existingObj.Ref.Namespace)
					if err != nil {
						if apierrors.IsNotFound(err) {
							return nil
						}
						return fmt.Errorf("unexpected error getting managed object: %w", err)
					}
				}
			} else if _, watched := watchedGKs[key.GroupKind()]; !watched {
				var err error
				managedObj, err = c.kubectl.GetResource(context.TODO(), c.config, targetObj.GroupVersionKind(), targetObj.GetName(), targetObj.GetNamespace())
				if err != nil {
					if apierrors.IsNotFound(err) {
						return nil
					}
					return fmt.Errorf("unexpected error getting managed object: %w", err)
				}
			}
		}

		if managedObj != nil {
			// managedObj was decoded or fetched for this call, so when it already has the target's
			// version it is used as it is. ConvertToVersion would only copy it.
			if managedObj.GroupVersionKind().GroupVersion() != targetObj.GroupVersionKind().GroupVersion() {
				converted, err := c.kubectl.ConvertToVersion(managedObj, targetObj.GroupVersionKind().Group, targetObj.GroupVersionKind().Version)
				if err != nil {
					// fallback to loading resource from kubernetes if conversion fails
					c.log.V(1).Info(fmt.Sprintf("Failed to convert resource: %v", err))
					managedObj, err = c.kubectl.GetResource(context.TODO(), c.config, targetObj.GroupVersionKind(), managedObj.GetName(), managedObj.GetNamespace())
					if err != nil {
						if apierrors.IsNotFound(err) {
							return nil
						}
						return fmt.Errorf("unexpected error getting managed object: %w", err)
					}
				} else {
					managedObj = converted
				}
			}
			lock.Lock()
			managedObjs[key] = managedObj
			lock.Unlock()
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get managed objects: %w", err)
	}

	return managedObjs, nil
}

func (c *store) onNodeUpdated(oldRes *Resource, newRes *Resource) {
	if oldRes != nil && oldRes.Ref.UID != newRes.Ref.UID {
		c.onNodeRemoved(oldRes.ResourceKey())
		oldRes = nil
	}
	c.setNode(newRes)
	c.dispatchResourceUpdated(newRes, oldRes, c.nsIndex[newRes.Ref.Namespace])
}

// dispatchResourceUpdated calls every OnResourceUpdated handler. Caller must
// hold c.lock.
func (c *store) dispatchResourceUpdated(newRes, oldRes *Resource, ns map[kube.ResourceKey]*Resource) {
	for _, h := range c.getResourceUpdatedHandlers() {
		h(newRes, oldRes, ns)
	}
}

// removeIndexes removes existing from nsIndex and parentUIDToChildren; the
// caller removes it from c.resources. It returns the namespace's remaining
// resources, or nil if the namespace wasn't indexed. Caller must hold c.lock.
func (c *store) removeIndexes(key kube.ResourceKey, existing *Resource) map[kube.ResourceKey]*Resource {
	ns, ok := c.nsIndex[key.Namespace]
	if ok {
		delete(ns, key)
		if len(ns) == 0 {
			delete(c.nsIndex, key.Namespace)
		}
		// remove ownership references from children with inferred references
		if existing.isInferredParentOf != nil {
			for k, v := range ns {
				if mightHaveInferredOwner(v) && existing.isInferredParentOf(k) {
					v.setOwnerRef(existing.toOwnerRef(), false)
					// Update index inline when removing inferred ref
					if existing.Ref.UID != "" {
						c.removeFromParentUIDToChildren(existing.Ref.UID, k)
					}
				}
			}
		}
	}

	// Clean up parent-to-children index
	for _, ownerRef := range existing.OwnerRefs {
		if ownerRef.UID != "" {
			c.removeFromParentUIDToChildren(ownerRef.UID, key)
		}
	}

	return ns
}

func (c *store) onNodeRemoved(key kube.ResourceKey) {
	existing, ok := c.resources[key]
	if ok {
		delete(c.resources, key)
		ns := c.removeIndexes(key, existing)
		c.dispatchResourceUpdated(nil, existing, ns)
	}
}

// GetClusterInfo returns cluster cache statistics
func (c *store) GetClusterInfo() ClusterInfo {
	c.lock.RLock()
	defer c.lock.RUnlock()
	c.syncStatus.lock.Lock()
	defer c.syncStatus.lock.Unlock()

	return ClusterInfo{
		APIsCount:         len(c.apisMeta),
		K8SVersion:        c.GetServerVersion(),
		ResourcesCount:    len(c.resources),
		Server:            c.config.Host,
		LastCacheSyncTime: c.syncStatus.syncTime,
		SyncError:         c.syncStatus.syncError,
		APIResources:      c.GetAPIResources(),
	}
}

// skipAppRequeuing checks if the object is an API type which we want to skip requeuing against.
// We ignore API types which have a high churn rate, and/or whose updates are irrelevant to the app
func skipAppRequeuing(key kube.ResourceKey) bool {
	return key.Group == "" && key.Kind == kube.EndpointsKind
}
