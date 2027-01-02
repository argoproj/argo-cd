package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	clustercache "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-cd/v3/controller/metrics"
	"github.com/argoproj/argo-cd/v3/controller/sharding"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application"
	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/env"
	logutils "github.com/argoproj/argo-cd/v3/util/log"
	"github.com/argoproj/argo-cd/v3/util/lua"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

const (
	// EnvClusterCacheResyncDuration is the env variable that holds cluster cache re-sync duration
	EnvClusterCacheResyncDuration = "ARGOCD_CLUSTER_CACHE_RESYNC_DURATION"

	// EnvClusterCacheWatchResyncDuration is the env variable that holds cluster cache watch re-sync duration
	EnvClusterCacheWatchResyncDuration = "ARGOCD_CLUSTER_CACHE_WATCH_RESYNC_DURATION"

	// EnvClusterSyncRetryTimeoutDuration is the env variable that holds cluster retry duration when sync error happens
	EnvClusterSyncRetryTimeoutDuration = "ARGOCD_CLUSTER_SYNC_RETRY_TIMEOUT_DURATION"

	// EnvClusterCacheListPageSize is the env variable to control size of the list page size when making K8s queries
	EnvClusterCacheListPageSize = "ARGOCD_CLUSTER_CACHE_LIST_PAGE_SIZE"

	// EnvClusterCacheListPageBufferSize is the env variable to control the number of pages to buffer when making a K8s query to list resources
	EnvClusterCacheListPageBufferSize = "ARGOCD_CLUSTER_CACHE_LIST_PAGE_BUFFER_SIZE"

	// EnvClusterCacheListSemaphore is the env variable to control size of the list semaphore
	// This is used to limit the number of concurrent memory consuming operations on the
	// k8s list queries results of each cluster to avoid memory spikes during cache initialization.
	EnvClusterCacheListSemaphore = "ARGOCD_CLUSTER_CACHE_LIST_SEMAPHORE"

	// EnvClusterCacheAttemptLimit is the env variable to control the retry limit for listing resources during cluster cache sync
	EnvClusterCacheAttemptLimit = "ARGOCD_CLUSTER_CACHE_ATTEMPT_LIMIT"

	// EnvClusterCacheRetryUseBackoff is the env variable to control whether to use a backoff strategy with the retry during cluster cache sync
	EnvClusterCacheRetryUseBackoff = "ARGOCD_CLUSTER_CACHE_RETRY_USE_BACKOFF"

	// EnvClusterCacheBatchEventsProcessing is the env variable to control whether to enable batch events processing
	EnvClusterCacheBatchEventsProcessing = "ARGOCD_CLUSTER_CACHE_BATCH_EVENTS_PROCESSING"

	// EnvClusterCacheEventsProcessingInterval is the env variable to control the interval between processing events when BatchEventsProcessing is enabled
	EnvClusterCacheEventsProcessingInterval = "ARGOCD_CLUSTER_CACHE_EVENTS_PROCESSING_INTERVAL"

	// AnnotationIgnoreResourceUpdates when set to true on an untracked resource,
	// argo will apply `ignoreResourceUpdates` configuration on it.
	AnnotationIgnoreResourceUpdates = "argocd.argoproj.io/ignore-resource-updates"
)

const (
	defaultClusterCacheResyncDuration           = 12 * time.Hour
	defaultClusterCacheWatchResyncDuration      = 10 * time.Minute
	defaultClusterSyncRetryTimeoutDuration      = 10 * time.Second
	defaultClusterCacheListSemaphoreSize        = 50
	defaultClusterCacheListPageSize             = 500
	defaultClusterCacheListPageBufferSize       = 1
	defaultClusterCacheAttemptLimit             = 1
	defaultClusterCacheRetryUseBackoff          = false
	defaultClusterCacheBatchEventsProcessing    = true
	defaultClusterCacheEventsProcessingInterval = 100 * time.Millisecond
)

// ClusterCacheConfig holds the GitOps engine cluster cache tuning options that the controller applies to every
// cluster cache it creates.
type ClusterCacheConfig struct {
	// ResyncDuration controls the duration of cluster cache refresh.
	// NOTE: the default differs from gitops-engine default of 24h
	ResyncDuration time.Duration
	// WatchResyncDuration controls the maximum duration that group/kind watches are allowed to run
	// for before relisting & restarting the watch
	WatchResyncDuration time.Duration
	// SyncRetryTimeout controls the sync retry duration when cluster sync error happens
	SyncRetryTimeout time.Duration
	// ListPageSize is the page size when performing K8s list requests. The default of 500 is equal to kubectl's size.
	ListPageSize int64
	// ListPageBufferSize is the number of pages to buffer when performing K8s list requests
	ListPageBufferSize int32
	// ListSemaphoreSize limits the number of concurrent memory consuming operations on the k8s list queries results
	// to avoid memory spikes during cache initialization. The default of 50 is chosen based on experiments.
	ListSemaphoreSize int64
	// AttemptLimit sets a retry limit for failed requests during cluster cache sync.
	// If set to 1, retries are disabled.
	AttemptLimit int32
	// RetryUseBackoff specifies whether to use a backoff strategy on cluster cache sync, if retry is enabled
	RetryUseBackoff bool
	// BatchEventsProcessing specifies whether to enable batch events processing
	BatchEventsProcessing bool
	// EventsProcessingInterval specifies the interval between processing events when BatchEventsProcessing is enabled
	EventsProcessingInterval time.Duration
}

// ClusterCacheConfigFromEnv returns the cluster cache configuration read from the Env* environment variables above,
// falling back to the defaults for unset or out-of-range values. The result always passes Validate.
func ClusterCacheConfigFromEnv() ClusterCacheConfig {
	return ClusterCacheConfig{
		ResyncDuration:           env.ParseDurationFromEnv(EnvClusterCacheResyncDuration, defaultClusterCacheResyncDuration, 0, math.MaxInt64),
		WatchResyncDuration:      env.ParseDurationFromEnv(EnvClusterCacheWatchResyncDuration, defaultClusterCacheWatchResyncDuration, 0, math.MaxInt64),
		SyncRetryTimeout:         env.ParseDurationFromEnv(EnvClusterSyncRetryTimeoutDuration, defaultClusterSyncRetryTimeoutDuration, 0, math.MaxInt64),
		ListPageSize:             env.ParseInt64FromEnv(EnvClusterCacheListPageSize, defaultClusterCacheListPageSize, 0, math.MaxInt64),
		ListPageBufferSize:       parseInt32FromEnv(EnvClusterCacheListPageBufferSize, defaultClusterCacheListPageBufferSize, 1),
		ListSemaphoreSize:        env.ParseInt64FromEnv(EnvClusterCacheListSemaphore, defaultClusterCacheListSemaphoreSize, 1, math.MaxInt64),
		AttemptLimit:             parseInt32FromEnv(EnvClusterCacheAttemptLimit, defaultClusterCacheAttemptLimit, 1),
		RetryUseBackoff:          env.ParseBoolFromEnv(EnvClusterCacheRetryUseBackoff, defaultClusterCacheRetryUseBackoff),
		BatchEventsProcessing:    env.ParseBoolFromEnv(EnvClusterCacheBatchEventsProcessing, defaultClusterCacheBatchEventsProcessing),
		EventsProcessingInterval: env.ParseDurationFromEnv(EnvClusterCacheEventsProcessingInterval, defaultClusterCacheEventsProcessingInterval, time.Nanosecond, math.MaxInt64),
	}
}

func parseInt32FromEnv(name string, defaultValue, minimum int32) int32 {
	v := env.ParseNumFromEnv(name, int(defaultValue), int(minimum), math.MaxInt32)
	if v < math.MinInt32 || v > math.MaxInt32 {
		return defaultValue
	}
	return int32(v)
}

// Validate returns an error if any value would make the cluster cache fail: a negative duration or size, a list
// semaphore or attempt limit below 1, or a zero events processing interval while batch events processing is enabled.
func (c ClusterCacheConfig) Validate() error {
	var errs []error
	for _, d := range []struct {
		name  string
		value time.Duration
	}{
		{"resync duration", c.ResyncDuration},
		{"watch resync duration", c.WatchResyncDuration},
		{"sync retry timeout", c.SyncRetryTimeout},
		{"events processing interval", c.EventsProcessingInterval},
	} {
		if d.value < 0 {
			errs = append(errs, fmt.Errorf("cluster cache %s must not be negative, got %s", d.name, d.value))
		}
	}
	if c.ListPageSize < 0 {
		errs = append(errs, fmt.Errorf("cluster cache list page size must not be negative, got %d", c.ListPageSize))
	}
	if c.ListPageBufferSize < 1 {
		errs = append(errs, fmt.Errorf("cluster cache list page buffer size must be at least 1, got %d", c.ListPageBufferSize))
	}
	if c.ListSemaphoreSize < 1 {
		errs = append(errs, fmt.Errorf("cluster cache list semaphore size must be at least 1, got %d", c.ListSemaphoreSize))
	}
	if c.AttemptLimit < 1 {
		errs = append(errs, fmt.Errorf("cluster cache attempt limit must be at least 1, got %d", c.AttemptLimit))
	}
	if c.BatchEventsProcessing && c.EventsProcessingInterval == 0 {
		errs = append(errs, errors.New("cluster cache events processing interval must be greater than 0 when batch events processing is enabled"))
	}
	return errors.Join(errs...)
}

type LiveStateCache interface {
	// Returns k8s server version
	GetVersionsInfo(server *appv1.Cluster) (string, []kube.APIResourceInfo, error)
	// Returns true of given group kind is a namespaced resource
	IsNamespaced(server *appv1.Cluster, gk schema.GroupKind) (bool, error)
	// Returns synced cluster cache
	GetClusterCache(server *appv1.Cluster) (clustercache.ClusterCache, error)
	// Executes give callback against resources specified by the keys and all its children
	IterateHierarchyV2(server *appv1.Cluster, keys []kube.ResourceKey, action func(child appv1.ResourceNode, appName string) bool) error
	// Returns state of live nodes which correspond for target nodes of specified application.
	GetManagedLiveObjs(destCluster *appv1.Cluster, a *appv1.Application, targetObjs []*unstructured.Unstructured) (map[kube.ResourceKey]*unstructured.Unstructured, error)
	// Returns the live PodInfo of pods and, if any is scheduled, the cluster's Node/Pod index
	GetClusterHosts(server *appv1.Cluster, pods []kube.ResourceKey) (map[kube.ResourceKey]PodInfo, *ClusterHosts, error)
	// Returns all top level resources (resources without owner references) of a specified namespace
	GetNamespaceTopLevelResources(server *appv1.Cluster, namespace string) (map[kube.ResourceKey]appv1.ResourceNode, error)
	// Starts watching resources of each controlled cluster.
	Run(ctx context.Context) error
	// Returns information about monitored clusters
	GetClustersInfo() []clustercache.ClusterInfo
	// Init must be executed before cache can be used
	Init() error
	// UpdateShard will update the shard of ClusterSharding when the shard has changed.
	UpdateShard(shard int) bool
}

type ObjectUpdatedHandler = func(managedByApp map[string]bool, ref corev1.ObjectReference)

// ManagedCRDIndex is the name of the application informer index that maps a CustomResourceDefinition name to the
// applications that list it among their managed resources.
const ManagedCRDIndex = "managedCRD"

// ManagedCRDIndexFunc indexes an application by the names of the CustomResourceDefinitions among its managed resources.
// When an update to a CustomResourceDefinition resolves to no application, the cache uses this index to find the
// applications to refresh.
func ManagedCRDIndexFunc(obj any) ([]string, error) {
	app, ok := obj.(*appv1.Application)
	if !ok {
		return nil, nil
	}
	var crds []string
	for _, res := range app.Status.Resources {
		if kube.IsCRDGroupVersionKind(schema.GroupVersionKind{Group: res.Group, Kind: res.Kind}) {
			crds = append(crds, res.Name)
		}
	}
	return crds, nil
}

type PodInfo struct {
	NodeName         string
	ResourceRequests corev1.ResourceList
	Phase            corev1.PodPhase
}

type NodeInfo struct {
	Name       string
	Capacity   corev1.ResourceList
	SystemInfo corev1.NodeSystemInfo
	Labels     map[string]string
}

type ResourceInfo struct {
	Info    []appv1.InfoItem
	AppName string
	Images  []string
	Health  *health.HealthStatus
	// NetworkingInfo are available only for known types involved into networking: Ingress, Service, Pod
	NetworkingInfo *appv1.ResourceNetworkingInfo
	// PodInfo is available for pods only
	PodInfo *PodInfo
	// NodeInfo is available for nodes only
	NodeInfo *NodeInfo

	manifestHash string
}

func NewLiveStateCache(
	db db.ArgoDB,
	appInformer cache.SharedIndexInformer,
	settingsMgr *settings.SettingsManager,
	metricsServer *metrics.MetricsServer,
	onObjectUpdated ObjectUpdatedHandler,
	clusterSharding sharding.ClusterShardingCache,
	resourceTracking argo.ResourceTracking,
	clusterCacheConfig ClusterCacheConfig,
	ignoreNormalizerOpts normalizers.IgnoreNormalizerOpts,
) LiveStateCache {
	return &liveStateCache{
		appInformer:          appInformer,
		db:                   db,
		clusters:             make(map[string]clustercache.ClusterCache),
		hosts:                make(map[string]*clusterHostsEntry),
		onObjectUpdated:      onObjectUpdated,
		settingsMgr:          settingsMgr,
		metricsServer:        metricsServer,
		clusterSharding:      clusterSharding,
		resourceTracking:     resourceTracking,
		clusterCacheConfig:   clusterCacheConfig,
		ignoreNormalizerOpts: ignoreNormalizerOpts,
	}
}

type cacheSettings struct {
	clusterSettings     clustercache.Settings
	appInstanceLabelKey string
	trackingMethod      appv1.TrackingMethod
	installationID      string
	// resourceOverrides provides a list of ignored differences to ignore watched resource updates
	resourceOverrides map[string]appv1.ResourceOverride
	// resourceUpdatesNormalizer applies resourceOverrides. Building it compiles every ignore rule, so
	// it is built once with the settings rather than for each resource event. It is nil if it could
	// not be built, in which case no resource update is ignored.
	resourceUpdatesNormalizer diff.Normalizer

	// ignoreResourceUpdates is a flag to enable resource-ignore rules.
	ignoreResourceUpdatesEnabled bool
	// manifestCompressionEnabled controls whether resource manifests are stored gzip-compressed in memory.
	manifestCompressionEnabled bool
	manifestStorageType        clustercache.ManifestStorageType
	manifestCompressionType    clustercache.ManifestCompressionType
	// clusterCABundle is the default CA bundle from argocd-default-cluster-ca-cm. Tracking it here makes a change to the
	// bundle invalidate the cache and refresh the REST config of clusters that rely on it.
	clusterCABundle []byte
}

type liveStateCache struct {
	db                   db.ArgoDB
	appInformer          cache.SharedIndexInformer
	onObjectUpdated      ObjectUpdatedHandler
	settingsMgr          *settings.SettingsManager
	metricsServer        *metrics.MetricsServer
	clusterSharding      sharding.ClusterShardingCache
	resourceTracking     argo.ResourceTracking
	ignoreNormalizerOpts normalizers.IgnoreNormalizerOpts
	clusterCacheConfig   ClusterCacheConfig

	clusters      map[string]clustercache.ClusterCache
	cacheSettings cacheSettings
	lock          sync.RWMutex

	// hosts holds each cluster's index for GetClusterHosts, alongside clusters.
	hosts map[string]*clusterHostsEntry
}

func (c *liveStateCache) loadCacheSettings() (*cacheSettings, error) {
	appInstanceLabelKey, err := c.settingsMgr.GetAppInstanceLabelKey()
	if err != nil {
		return nil, err
	}
	trackingMethod, err := c.settingsMgr.GetTrackingMethod()
	if err != nil {
		return nil, err
	}
	installationID, err := c.settingsMgr.GetInstallationID()
	if err != nil {
		return nil, err
	}
	resourceUpdatesOverrides, err := c.settingsMgr.GetIgnoreResourceUpdatesOverrides()
	if err != nil {
		return nil, err
	}
	ignoreResourceUpdatesEnabled, err := c.settingsMgr.GetIsIgnoreResourceUpdatesEnabled()
	if err != nil {
		return nil, err
	}
	manifestCompressionEnabled, err := c.settingsMgr.GetIsManifestCompressionEnabled()
	if err != nil {
		return nil, err
	}
	manifestStorage, err := c.settingsMgr.GetManifestStorage()
	if err != nil {
		return nil, err
	}
	manifestCompression, err := c.settingsMgr.GetManifestCompression()
	if err != nil {
		return nil, err
	}
	resourcesFilter, err := c.settingsMgr.GetResourcesFilter()
	if err != nil {
		return nil, err
	}
	resourceOverrides, err := c.settingsMgr.GetResourceOverrides()
	if err != nil {
		return nil, err
	}
	clusterCABundle, err := c.settingsMgr.GetClusterCABundle()
	if err != nil {
		return nil, err
	}
	clusterSettings := clustercache.Settings{
		ResourceHealthOverride: lua.ResourceHealthOverrides(resourceOverrides),
		ResourcesFilter:        resourcesFilter,
	}
	resourceUpdatesNormalizer, err := normalizers.NewIgnoreNormalizer(nil, resourceUpdatesOverrides, c.ignoreNormalizerOpts)
	if err != nil {
		// Not fatal: without manifest hashes, no resource update is ignored.
		log.Errorf("Failed to create the normalizer for ignoring resource updates: %v", err)
		resourceUpdatesNormalizer = nil
	}

	return &cacheSettings{
		clusterSettings:              clusterSettings,
		appInstanceLabelKey:          appInstanceLabelKey,
		trackingMethod:               appv1.TrackingMethod(trackingMethod),
		installationID:               installationID,
		resourceOverrides:            resourceUpdatesOverrides,
		resourceUpdatesNormalizer:    resourceUpdatesNormalizer,
		ignoreResourceUpdatesEnabled: ignoreResourceUpdatesEnabled,
		manifestCompressionEnabled:   manifestCompressionEnabled,
		manifestStorageType:          clustercache.ManifestStorageType(manifestStorage),
		manifestCompressionType:      clustercache.ManifestCompressionType(manifestCompression),
		clusterCABundle:              clusterCABundle,
	}, nil
}

func asResourceNode(r *clustercache.Resource, namespaceResources map[kube.ResourceKey]*clustercache.Resource) appv1.ResourceNode {
	gv, err := schema.ParseGroupVersion(r.Ref.APIVersion)
	if err != nil {
		gv = schema.GroupVersion{}
	}
	parentRefs := make([]appv1.ResourceRef, len(r.OwnerRefs))
	for i, ownerRef := range r.OwnerRefs {
		ownerGvk := schema.FromAPIVersionAndKind(ownerRef.APIVersion, ownerRef.Kind)
		parentRef := appv1.ResourceRef{
			Group:   ownerGvk.Group,
			Kind:    ownerGvk.Kind,
			Version: ownerGvk.Version,
			Name:    ownerRef.Name,
			UID:     string(ownerRef.UID),
		}

		// Look up the parent in namespace resources
		// If found, it's namespaced and we use its namespace
		// If not found, it must be cluster-scoped (namespace = "")
		parentKey := kube.NewResourceKey(ownerGvk.Group, ownerGvk.Kind, r.Ref.Namespace, ownerRef.Name)
		if parent, ok := namespaceResources[parentKey]; ok {
			parentRef.Namespace = parent.Ref.Namespace
		} else {
			// Not in namespace => must be cluster-scoped
			parentRef.Namespace = ""
			// Debug logging for cross-namespace relationships
			if r.Ref.Namespace != "" {
				log.Debugf("Cross-namespace ref: %s/%s in namespace %s has parent %s/%s (cluster-scoped)",
					r.Ref.Kind, r.Ref.Name, r.Ref.Namespace, ownerGvk.Kind, ownerRef.Name)
			}
		}
		parentRefs[i] = parentRef
	}
	var resHealth *appv1.HealthStatus
	resourceInfo := resInfo(r)
	if resourceInfo.Health != nil {
		resHealth = &appv1.HealthStatus{Status: resourceInfo.Health.Status, Message: resourceInfo.Health.Message}
	}
	return appv1.ResourceNode{
		UID:             string(r.Ref.UID),
		Name:            r.Ref.Name,
		Group:           gv.Group,
		Version:         gv.Version,
		Kind:            r.Ref.Kind,
		Namespace:       r.Ref.Namespace,
		ParentRefs:      parentRefs,
		Info:            resourceInfo.Info,
		ResourceVersion: r.ResourceVersion,
		NetworkingInfo:  resourceInfo.NetworkingInfo,
		Images:          resourceInfo.Images,
		Health:          resHealth,
		CreatedAt:       r.CreationTimestamp,
	}
}

func resInfo(r *clustercache.Resource) *ResourceInfo {
	info, ok := r.Info.(*ResourceInfo)
	if !ok || info == nil {
		info = &ResourceInfo{}
	}
	return info
}

func isRootAppNode(r *clustercache.Resource) bool {
	return resInfo(r).AppName != "" && len(r.OwnerRefs) == 0
}

func getApp(r *clustercache.Resource, ns map[kube.ResourceKey]*clustercache.Resource) string {
	name, _ := getAppRecursive(r, ns, map[kube.ResourceKey]bool{})
	return name
}

func ownerRefGV(ownerRef metav1.OwnerReference) schema.GroupVersion {
	gv, err := schema.ParseGroupVersion(ownerRef.APIVersion)
	if err != nil {
		gv = schema.GroupVersion{}
	}
	return gv
}

// getAppRecursive returns the app of r or of its closest ancestor that has one. onPath holds the
// resources between the starting resource and r, to detect ownership cycles; the returned bool is
// false if one was found.
func getAppRecursive(r *clustercache.Resource, ns map[kube.ResourceKey]*clustercache.Resource, onPath map[kube.ResourceKey]bool) (string, bool) {
	key := r.ResourceKey()
	appName := resInfo(r).AppName
	if onPath[key] {
		// Don't log onPath itself: handing the map to the logger would make every call allocate it.
		log.Warnf("Circular dependency detected: %s is its own ancestor.", key.String())
		return appName, false
	}
	if appName != "" || len(r.OwnerRefs) == 0 {
		return appName, true
	}
	onPath[key] = true
	defer delete(onPath, key)
	for _, ownerRef := range r.OwnerRefs {
		gv := ownerRefGV(ownerRef)
		if parent, ok := ns[kube.NewResourceKey(gv.Group, ownerRef.Kind, r.Ref.Namespace, ownerRef.Name)]; ok {
			app, ok := getAppRecursive(parent, ns, onPath)
			if app != "" || !ok {
				return app, ok
			}
		}
	}
	return "", true
}

// skipAppRequeuing checks if the object is an API type which we want to skip requeuing against.
// We ignore API types which have a high churn rate, and/or whose updates are irrelevant to the app
func skipAppRequeuing(key kube.ResourceKey) bool {
	return key.Group == "" && key.Kind == kube.EndpointsKind
}

func skipResourceUpdate(oldInfo, newInfo *ResourceInfo) bool {
	if oldInfo == nil || newInfo == nil {
		return false
	}
	isSameHealthStatus := (oldInfo.Health == nil && newInfo.Health == nil) || oldInfo.Health != nil && newInfo.Health != nil && oldInfo.Health.Status == newInfo.Health.Status
	isSameManifest := oldInfo.manifestHash != "" && newInfo.manifestHash != "" && oldInfo.manifestHash == newInfo.manifestHash
	return isSameHealthStatus && isSameManifest
}

// shouldHashManifest validates if the API resource needs to be hashed.
// If there's an app name from resource tracking, or if this is itself an app, we should generate a hash.
// Otherwise, the hashing should be skipped to save CPU time.
func shouldHashManifest(appName string, gvk schema.GroupVersionKind, un *unstructured.Unstructured) bool {
	// Only hash if the resource belongs to an app OR argocd.argoproj.io/ignore-resource-updates is present and set to true
	// Best      - Only hash for resources that are part of an app or their dependencies
	// (current) - Only hash for resources that are part of an app + all apps that might be from an ApplicationSet
	// Orphan    - If orphan is enabled, hash should be made on all resource of that namespace and a config to disable it
	// Worst     - Hash all resources watched by Argo
	isTrackedResource := appName != "" || (gvk.Group == application.Group && gvk.Kind == application.ApplicationKind)

	// If the resource is not a tracked resource, we will look up argocd.argoproj.io/ignore-resource-updates and decide
	// whether we generate hash or not.
	// If argocd.argoproj.io/ignore-resource-updates is presented and is true, return true
	// Else return false
	if !isTrackedResource {
		if val, ok := un.GetAnnotations()[AnnotationIgnoreResourceUpdates]; ok {
			applyResourcesUpdate, err := strconv.ParseBool(val)
			if err != nil {
				applyResourcesUpdate = false
			}
			return applyResourcesUpdate
		}
		return false
	}

	return isTrackedResource
}

// isRetryableError is a helper method to see whether an error
// returned from the dynamic client is potentially retryable.
func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	return apierrors.IsInternalError(err) ||
		apierrors.IsInvalid(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsUnexpectedObjectError(err) ||
		apierrors.IsUnexpectedServerError(err) ||
		isResourceQuotaConflictErr(err) ||
		isTransientNetworkErr(err) ||
		isExceededQuotaErr(err) ||
		isHTTP2GoawayErr(err) ||
		errors.Is(err, syscall.ECONNRESET)
}

func isHTTP2GoawayErr(err error) bool {
	return strings.Contains(err.Error(), "http2: server sent GOAWAY and closed the connection")
}

func isExceededQuotaErr(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota")
}

func isResourceQuotaConflictErr(err error) bool {
	return apierrors.IsConflict(err) && strings.Contains(err.Error(), "Operation cannot be fulfilled on resourcequota")
}

func isTransientNetworkErr(err error) bool {
	if _, ok := errors.AsType[net.Error](err); ok {
		var dnsErr *net.DNSError
		var opErr *net.OpError
		var unknownNetworkErr net.UnknownNetworkError
		var urlErr *url.Error
		switch {
		case errors.As(err, &dnsErr), errors.As(err, &opErr), errors.As(err, &unknownNetworkErr):
			return true
		case errors.As(err, &urlErr):
			// For a URL error, where it replies "connection closed"
			// retry again.
			return strings.Contains(err.Error(), "Connection closed by foreign host")
		}
	}

	errorString := err.Error()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		errorString = fmt.Sprintf("%s %s", errorString, exitErr.Stderr)
	}
	if strings.Contains(errorString, "net/http: TLS handshake timeout") ||
		strings.Contains(errorString, "i/o timeout") ||
		strings.Contains(errorString, "connection timed out") ||
		strings.Contains(errorString, "connection reset by peer") {
		return true
	}
	return false
}

func (c *liveStateCache) getCluster(cluster *appv1.Cluster) (clustercache.ClusterCache, error) {
	c.lock.RLock()
	clusterCache, ok := c.clusters[cluster.Server]
	c.lock.RUnlock()

	if ok {
		return clusterCache, nil
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	clusterCache, ok = c.clusters[cluster.Server]
	if ok {
		return clusterCache, nil
	}
	cacheSettings := c.cacheSettings

	if c.clusterSharding == nil {
		return nil, fmt.Errorf("unable to handle cluster %s: cluster sharding is not configured", cluster.Server)
	}

	// The cluster passed by the caller may be stale: an app refresh resolves its destination cluster
	// before generating manifests and only asks for the cluster cache afterwards. If the cluster secret
	// is deleted in between, creating the cache from that object would resurrect the deleted cluster
	// with its old credentials. Because the cache is keyed by server URL, a cluster registered later
	// with the same URL (e.g. a re-used API server address) would then keep using the old CA and
	// credentials until the controller restarts. Re-resolve the cluster before creating a cache entry.
	// The cluster informer read here is not ordered with the cluster watch that drives the event
	// handlers below, so this narrows the window from the duration of a refresh to the lag between
	// the two informers rather than closing it. Only a cluster that is no longer registered is
	// rejected: on any other error the cluster passed by the caller is used, as before.
	latest, err := c.db.GetCluster(context.Background(), cluster.Server)
	switch {
	case err == nil:
		cluster = latest
	case status.Code(err) == codes.NotFound:
		return nil, fmt.Errorf("error getting cluster %s: %w", cluster.Server, err)
	default:
		log.Warnf("Failed to re-resolve cluster %s, using the cluster passed by the caller: %v", cluster.Server, err)
	}

	if !c.canHandleCluster(cluster) {
		return nil, fmt.Errorf("controller is configured to ignore cluster %s", cluster.Server)
	}

	resourceCustomLabels, err := c.settingsMgr.GetResourceCustomLabels()
	if err != nil {
		return nil, fmt.Errorf("error getting custom label: %w", err)
	}

	respectRBAC, err := c.settingsMgr.RespectRBAC()
	if err != nil {
		return nil, fmt.Errorf("error getting value for %v: %w", settings.RespectRBAC, err)
	}

	clusterCacheConfig, err := clusterCacheRESTConfig(clusterWithCABundle(cluster, cacheSettings.clusterCABundle))
	if err != nil {
		return nil, fmt.Errorf("error getting cluster RESTConfig: %w", err)
	}

	clusterCacheOpts := []clustercache.UpdateSettingsFunc{
		clustercache.SetListSemaphore(semaphore.NewWeighted(c.clusterCacheConfig.ListSemaphoreSize)),
		clustercache.SetListPageSize(c.clusterCacheConfig.ListPageSize),
		clustercache.SetListPageBufferSize(c.clusterCacheConfig.ListPageBufferSize),
		clustercache.SetWatchResyncTimeout(c.clusterCacheConfig.WatchResyncDuration),
		clustercache.SetClusterSyncRetryTimeout(c.clusterCacheConfig.SyncRetryTimeout),
		clustercache.SetResyncTimeout(c.clusterCacheConfig.ResyncDuration),
		clustercache.SetSettings(cacheSettings.clusterSettings),
		clustercache.SetNamespaces(cluster.Namespaces),
		clustercache.SetClusterResources(cluster.ClusterResources),
		clustercache.SetPopulateResourceInfoHandler(func(un *unstructured.Unstructured, isRoot bool) (any, bool) {
			res := &ResourceInfo{}
			populateNodeInfo(un, res, resourceCustomLabels)
			c.lock.RLock()
			cacheSettings := c.cacheSettings
			c.lock.RUnlock()

			res.Health, _ = health.GetResourceHealth(un, cacheSettings.clusterSettings.ResourceHealthOverride)

			appName := c.resourceTracking.GetAppName(un, cacheSettings.appInstanceLabelKey, cacheSettings.trackingMethod, cacheSettings.installationID)
			if isRoot && appName != "" {
				res.AppName = appName
			}

			gvk := un.GroupVersionKind()

			if cacheSettings.ignoreResourceUpdatesEnabled && cacheSettings.resourceUpdatesNormalizer != nil && shouldHashManifest(appName, gvk, un) {
				hash, err := generateManifestHash(un, cacheSettings.resourceUpdatesNormalizer)
				if err != nil {
					log.Errorf("Failed to generate manifest hash: %v", err)
				} else {
					res.manifestHash = hash
				}
			}

			// edge case. we do not label CRDs, so they miss the tracking label we inject. But we still
			// want the full resource to be available in our cache (to diff), so we store all CRDs
			shouldCacheManifest := res.AppName != "" || gvk.Kind == kube.CustomResourceDefinitionKind
			return res, shouldCacheManifest
		}),
		clustercache.SetLogr(logutils.NewLogrusLogger(log.WithField("server", cluster.Server))),
		clustercache.SetRetryOptions(c.clusterCacheConfig.AttemptLimit, c.clusterCacheConfig.RetryUseBackoff, isRetryableError),
		clustercache.SetRespectRBAC(respectRBAC),
		clustercache.SetBatchEventsProcessing(c.clusterCacheConfig.BatchEventsProcessing),
		clustercache.SetEventProcessingInterval(c.clusterCacheConfig.EventsProcessingInterval),
		clustercache.SetManifestCompressionEnabled(cacheSettings.manifestCompressionEnabled),
		clustercache.SetManifestStorageType(cacheSettings.manifestStorageType),
		clustercache.SetManifestCompressionType(cacheSettings.manifestCompressionType),
	}

	clusterCache = clustercache.NewClusterCache(clusterCacheConfig, clusterCacheOpts...)

	_ = clusterCache.OnResourceUpdated(func(newRes *clustercache.Resource, oldRes *clustercache.Resource, namespaceResources map[kube.ResourceKey]*clustercache.Resource) {
		c.dropHostsOnNodeAdded(cluster.Server, newRes, oldRes)
		c.handleResourceUpdated(cluster.Server, newRes, oldRes, namespaceResources)
	})

	_ = clusterCache.OnEvent(func(_ watch.EventType, un *unstructured.Unstructured) {
		gvk := un.GroupVersionKind()
		c.metricsServer.IncClusterEventsCount(cluster.Server, gvk.Group, gvk.Kind)
	})

	_ = clusterCache.OnProcessEventsHandler(func(duration time.Duration, processedEventsNumber int) {
		c.metricsServer.ObserveResourceEventsProcessingDuration(cluster.Server, duration, processedEventsNumber)
	})

	_ = clusterCache.OnRelistDrift(func(gk schema.GroupKind, missing, stale, newerMissing, newerStale int) {
		c.metricsServer.AddRelistDrift(cluster.Server, gk.Group, gk.Kind, missing, stale, newerMissing, newerStale)
	})

	c.clusters[cluster.Server] = clusterCache
	c.hosts[cluster.Server] = &clusterHostsEntry{}

	return clusterCache, nil
}

func (c *liveStateCache) getSyncedCluster(server *appv1.Cluster) (clustercache.ClusterCache, error) {
	clusterCache, err := c.getCluster(server)
	if err != nil {
		return nil, fmt.Errorf("error getting cluster: %w", err)
	}
	err = clusterCache.EnsureSynced()
	if err != nil {
		return nil, fmt.Errorf("error synchronizing cache state : %w", err)
	}
	return clusterCache, nil
}

func (c *liveStateCache) invalidate(cacheSettings cacheSettings, refreshRESTConfigs bool) {
	log.Info("invalidating live state cache")
	c.lock.Lock()
	c.cacheSettings = cacheSettings
	clusters := maps.Clone(c.clusters)
	c.lock.Unlock()

	for server, clust := range clusters {
		var extraUpdates []clustercache.UpdateSettingsFunc
		if refreshRESTConfigs {
			restConfig, err := c.restConfigUsingDefaultCABundle(server, cacheSettings.clusterCABundle)
			if err != nil {
				c.dropClusterCache(server, clust, err)
				continue
			}
			if restConfig != nil {
				extraUpdates = append(extraUpdates, clustercache.SetConfig(restConfig))
			}
		}
		clust.Invalidate(cacheSettingsUpdates(cacheSettings, extraUpdates...)...)
	}
	c.lock.Lock()
	for server := range c.hosts {
		c.hosts[server] = &clusterHostsEntry{}
	}
	c.lock.Unlock()
	log.Info("live state cache invalidated")
}

func (c *liveStateCache) invalidateClustersUsingDefaultCABundle(cacheSettings cacheSettings) {
	c.lock.Lock()
	c.cacheSettings = cacheSettings
	clusters := maps.Clone(c.clusters)
	c.lock.Unlock()

	for server, cluster := range clusters {
		restConfig, err := c.restConfigUsingDefaultCABundle(server, cacheSettings.clusterCABundle)
		if err != nil {
			c.dropClusterCache(server, cluster, err)
			continue
		}
		if restConfig == nil {
			continue
		}
		log.Infof("Default cluster CA bundle changed, invalidating cluster %s", server)
		cluster.Invalidate(cacheSettingsUpdates(cacheSettings, clustercache.SetConfig(restConfig))...)
		c.lock.Lock()
		if _, ok := c.hosts[server]; ok {
			c.hosts[server] = &clusterHostsEntry{}
		}
		c.lock.Unlock()
	}
}

func cacheSettingsUpdates(cacheSettings cacheSettings, extraUpdates ...clustercache.UpdateSettingsFunc) []clustercache.UpdateSettingsFunc {
	return append([]clustercache.UpdateSettingsFunc{
		clustercache.SetSettings(cacheSettings.clusterSettings),
		clustercache.SetManifestCompressionEnabled(cacheSettings.manifestCompressionEnabled),
		clustercache.SetManifestStorageType(cacheSettings.manifestStorageType),
		clustercache.SetManifestCompressionType(cacheSettings.manifestCompressionType),
	}, extraUpdates...)
}

func (c *liveStateCache) applyCacheSettings(nextCacheSettings cacheSettings) {
	c.lock.Lock()
	otherSettingsChanged, caBundleChanged := compareCacheSettings(c.cacheSettings, nextCacheSettings)
	if otherSettingsChanged || caBundleChanged {
		c.cacheSettings = nextCacheSettings
	}
	c.lock.Unlock()
	switch {
	case otherSettingsChanged:
		c.invalidate(nextCacheSettings, caBundleChanged)
	case caBundleChanged:
		c.invalidateClustersUsingDefaultCABundle(nextCacheSettings)
	}
}

func compareCacheSettings(prev, next cacheSettings) (otherSettingsChanged, caBundleChanged bool) {
	caBundleChanged = !bytes.Equal(prev.clusterCABundle, next.clusterCABundle)
	prev.clusterCABundle, next.clusterCABundle = nil, nil
	// The normalizer is derived from resourceOverrides, which is compared, and holds compiled rules that never compare equal.
	prev.resourceUpdatesNormalizer, next.resourceUpdatesNormalizer = nil, nil
	return !reflect.DeepEqual(prev, next), caBundleChanged
}

func (c *liveStateCache) restConfigUsingDefaultCABundle(server string, caBundle []byte) (*rest.Config, error) {
	cluster, err := c.db.GetCluster(context.Background(), server)
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster: %w", err)
	}
	if !cluster.DependsOnDefaultCABundle() {
		return nil, nil
	}
	return clusterCacheRESTConfig(clusterWithCABundle(cluster, caBundle))
}

func (c *liveStateCache) dropClusterCache(server string, cluster clustercache.ClusterCache, err error) {
	log.Warnf("Failed to refresh REST config of cluster %s, dropping its cache: %v", server, err)
	cluster.Invalidate()
	c.lock.Lock()
	if c.clusters[server] == cluster {
		delete(c.clusters, server)
		delete(c.hosts, server)
	}
	c.lock.Unlock()
}

func clusterWithCABundle(cluster *appv1.Cluster, caBundle []byte) *appv1.Cluster {
	if !cluster.DependsOnDefaultCABundle() || bytes.Equal(cluster.DefaultCABundle, caBundle) {
		return cluster
	}
	cluster = cluster.DeepCopy()
	cluster.DefaultCABundle = caBundle
	return cluster
}

func clusterCacheRESTConfig(cluster *appv1.Cluster) (*rest.Config, error) {
	restConfig, err := cluster.RESTConfig()
	if err != nil {
		return nil, err
	}
	if log.GetLevel() < log.DebugLevel {
		restConfig.WarningHandler = rest.NoWarnings{}
	}
	return restConfig, nil
}

func (c *liveStateCache) IsNamespaced(server *appv1.Cluster, gk schema.GroupKind) (bool, error) {
	clusterInfo, err := c.getSyncedCluster(server)
	if err != nil {
		return false, err
	}
	return clusterInfo.IsNamespaced(gk)
}

func (c *liveStateCache) IterateHierarchyV2(server *appv1.Cluster, keys []kube.ResourceKey, action func(child appv1.ResourceNode, appName string) bool) error {
	clusterInfo, err := c.getSyncedCluster(server)
	if err != nil {
		return err
	}
	clusterInfo.IterateHierarchyV2(keys, func(resource *clustercache.Resource, namespaceResources map[kube.ResourceKey]*clustercache.Resource) bool {
		return action(asResourceNode(resource, namespaceResources), getApp(resource, namespaceResources))
	})
	return nil
}

func (c *liveStateCache) GetNamespaceTopLevelResources(server *appv1.Cluster, namespace string) (map[kube.ResourceKey]appv1.ResourceNode, error) {
	clusterInfo, err := c.getSyncedCluster(server)
	if err != nil {
		return nil, err
	}
	resources := clusterInfo.FindResources(namespace, clustercache.TopLevelResource)

	// Top-level resources have no owners, so asResourceNode has no parents to look up.
	res := make(map[kube.ResourceKey]appv1.ResourceNode, len(resources))
	for k, r := range resources {
		res[k] = asResourceNode(r, nil)
	}
	return res, nil
}

func (c *liveStateCache) GetManagedLiveObjs(destCluster *appv1.Cluster, a *appv1.Application, targetObjs []*unstructured.Unstructured) (map[kube.ResourceKey]*unstructured.Unstructured, error) {
	clusterInfo, err := c.getSyncedCluster(destCluster)
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster info for %q: %w", destCluster.Server, err)
	}
	// isManaged runs for every cached resource under the cache lock.
	instanceName := a.InstanceName(c.settingsMgr.GetNamespace())
	return clusterInfo.GetManagedLiveObjs(targetObjs, func(r *clustercache.Resource) bool {
		return resInfo(r).AppName == instanceName
	})
}

func (c *liveStateCache) GetVersionsInfo(server *appv1.Cluster) (string, []kube.APIResourceInfo, error) {
	clusterInfo, err := c.getSyncedCluster(server)
	if err != nil {
		return "", nil, fmt.Errorf("failed to get cluster info for %q: %w", server.Server, err)
	}
	return clusterInfo.GetServerVersion(), clusterInfo.GetAPIResources(), nil
}

func (c *liveStateCache) handleResourceUpdated(server string, newRes *clustercache.Resource, oldRes *clustercache.Resource, namespaceResources map[kube.ResourceKey]*clustercache.Resource) {
	var ref corev1.ObjectReference
	if newRes != nil {
		ref = newRes.Ref
	} else {
		ref = oldRes.Ref
	}

	c.lock.RLock()
	cacheSettings := c.cacheSettings
	c.lock.RUnlock()

	if cacheSettings.ignoreResourceUpdatesEnabled && oldRes != nil && newRes != nil && skipResourceUpdate(resInfo(oldRes), resInfo(newRes)) {
		// Additional check for debug level so we don't need to evaluate the
		// format string in case of non-debug scenarios
		if log.GetLevel() >= log.DebugLevel {
			namespace := ref.Namespace
			if ref.Namespace == "" {
				namespace = "(cluster-scoped)"
			}
			log.WithFields(log.Fields{
				"server":      server,
				"namespace":   namespace,
				"name":        ref.Name,
				"api-version": ref.APIVersion,
				"kind":        ref.Kind,
			}).Debug("Ignoring change of object because none of the watched resource fields have changed")
		}
		return
	}

	c.onObjectUpdated(c.appsToNotify(server, ref, newRes, oldRes, namespaceResources), ref)
}

func (c *liveStateCache) appsToNotify(server string, ref corev1.ObjectReference, newRes, oldRes *clustercache.Resource, namespaceResources map[kube.ResourceKey]*clustercache.Resource) map[string]bool {
	toNotify := make(map[string]bool)
	for _, r := range []*clustercache.Resource{newRes, oldRes} {
		if r == nil {
			continue
		}
		app := getApp(r, namespaceResources)
		if app == "" || skipAppRequeuing(r.ResourceKey()) {
			continue
		}
		toNotify[app] = isRootAppNode(r) || toNotify[app]
	}
	if len(toNotify) == 0 && kube.IsCRDGroupVersionKind(ref.GroupVersionKind()) {
		for _, app := range c.appsManagingCRD(server, ref.Name) {
			toNotify[app] = true
		}
	}
	return toNotify
}

func (c *liveStateCache) appsManagingCRD(server string, crdName string) []string {
	if c.appInformer == nil {
		return nil
	}
	objs, err := c.appInformer.GetIndexer().ByIndex(ManagedCRDIndex, crdName)
	if err != nil {
		log.Warnf("Failed to look up applications managing CRD %q: %v", crdName, err)
		return nil
	}
	server = strings.TrimRight(server, "/")
	var apps []string
	for _, obj := range objs {
		app, ok := obj.(*appv1.Application)
		if !ok {
			continue
		}
		destServer, err := argo.GetDestinationServer(context.Background(), app.Spec.Destination, c.db)
		if err != nil {
			log.Debugf("Failed to get destination server of application %q: %v", app.QualifiedName(), err)
			continue
		}
		if destServer == server {
			apps = append(apps, app.QualifiedName())
		}
	}
	return apps
}

func (c *liveStateCache) isClusterHasApps(apps []any, cluster *appv1.Cluster) bool {
	for _, obj := range apps {
		app, ok := obj.(*appv1.Application)
		if !ok {
			continue
		}
		destCluster, err := argo.GetDestinationCluster(context.Background(), app.Spec.Destination, c.db)
		if err != nil {
			log.Warnf("Failed to get destination cluster: %v", err)
			continue
		}
		if destCluster.Server == cluster.Server {
			return true
		}
	}
	return false
}

func (c *liveStateCache) watchSettings(ctx context.Context) {
	updateCh := make(chan *settings.ArgoCDSettings, 1)
	c.settingsMgr.Subscribe(updateCh)

	done := false
	for !done {
		select {
		case <-updateCh:
			nextCacheSettings, err := c.loadCacheSettings()
			if err != nil {
				log.Warnf("Failed to read updated settings: %v", err)
				continue
			}

			c.applyCacheSettings(*nextCacheSettings)
		case <-ctx.Done():
			done = true
		}
	}
	log.Info("shutting down settings watch")
	c.settingsMgr.Unsubscribe(updateCh)
	close(updateCh)
}

func (c *liveStateCache) Init() error {
	cacheSettings, err := c.loadCacheSettings()
	if err != nil {
		return fmt.Errorf("error loading cache settings: %w", err)
	}
	c.cacheSettings = *cacheSettings
	return nil
}

// Run watches for resource changes annotated with application label on all registered clusters and schedule corresponding app refresh.
func (c *liveStateCache) Run(ctx context.Context) error {
	go c.watchSettings(ctx)

	kube.RetryUntilSucceed(ctx, clustercache.ClusterRetryTimeout, "watch clusters", logutils.NewLogrusLogger(logutils.NewWithCurrentConfig()), func() error {
		return c.db.WatchClusters(ctx, c.handleAddEvent, c.handleModEvent, c.handleDeleteEvent)
	})

	<-ctx.Done()
	c.invalidate(c.cacheSettings, false)
	return nil
}

func (c *liveStateCache) canHandleCluster(cluster *appv1.Cluster) bool {
	return c.clusterSharding.IsManagedCluster(cluster)
}

func (c *liveStateCache) handleAddEvent(cluster *appv1.Cluster) {
	c.clusterSharding.Add(cluster)
	if !c.canHandleCluster(cluster) {
		log.Infof("Ignoring cluster %s", cluster.Server)
		return
	}
	c.lock.Lock()
	_, ok := c.clusters[cluster.Server]
	c.lock.Unlock()
	if !ok {
		c.warmUpClusterCacheIfHasApps(cluster)
	}
}

func (c *liveStateCache) warmUpClusterCacheIfHasApps(cluster *appv1.Cluster) {
	log.Debugf("Checking if cluster %s has apps, appInformer set: %t", cluster.Server, c.appInformer != nil)
	if c.appInformer == nil {
		log.Warn("Cannot get a cluster appInformer. Cache may not be started this time")
		return
	}
	if c.isClusterHasApps(c.appInformer.GetStore().List(), cluster) {
		go func() {
			_, _ = c.getSyncedCluster(cluster)
		}()
	}
}

func (c *liveStateCache) handleModEvent(oldCluster *appv1.Cluster, newCluster *appv1.Cluster) {
	c.clusterSharding.Update(oldCluster, newCluster)
	c.lock.Lock()
	cluster, ok := c.clusters[newCluster.Server]
	c.lock.Unlock()
	if ok {
		if !c.canHandleCluster(newCluster) {
			cluster.Invalidate()
			c.lock.Lock()
			delete(c.clusters, newCluster.Server)
			delete(c.hosts, newCluster.Server)
			c.lock.Unlock()
			return
		}

		var updateSettings []clustercache.UpdateSettingsFunc
		if !reflect.DeepEqual(oldCluster.Config, newCluster.Config) {
			newClusterRESTConfig, err := clusterCacheRESTConfig(newCluster)
			if err != nil {
				c.dropClusterCache(newCluster.Server, cluster, err)
				return
			}
			updateSettings = append(updateSettings, clustercache.SetConfig(newClusterRESTConfig))
		}
		if !reflect.DeepEqual(oldCluster.Namespaces, newCluster.Namespaces) {
			updateSettings = append(updateSettings, clustercache.SetNamespaces(newCluster.Namespaces))
		}
		if !reflect.DeepEqual(oldCluster.ClusterResources, newCluster.ClusterResources) {
			updateSettings = append(updateSettings, clustercache.SetClusterResources(newCluster.ClusterResources))
		}
		forceInvalidate := false
		if newCluster.RefreshRequestedAt != nil &&
			cluster.GetClusterInfo().LastCacheSyncTime != nil &&
			cluster.GetClusterInfo().LastCacheSyncTime.Before(newCluster.RefreshRequestedAt.Time) {
			forceInvalidate = true
		}

		if len(updateSettings) > 0 || forceInvalidate {
			cluster.Invalidate(updateSettings...)
			c.lock.Lock()
			if _, ok := c.hosts[newCluster.Server]; ok {
				c.hosts[newCluster.Server] = &clusterHostsEntry{}
			}
			c.lock.Unlock()
			go func() {
				// warm up cluster cache
				_ = cluster.EnsureSynced()
			}()
		}
	} else if c.canHandleCluster(newCluster) {
		c.warmUpClusterCacheIfHasApps(newCluster)
	}
}

func (c *liveStateCache) handleDeleteEvent(clusterServer string) {
	c.lock.RLock()
	c.clusterSharding.Delete(clusterServer)
	cluster, ok := c.clusters[clusterServer]
	c.lock.RUnlock()
	if ok {
		cluster.Invalidate()
		c.lock.Lock()
		delete(c.clusters, clusterServer)
		delete(c.hosts, clusterServer)
		c.lock.Unlock()
	}
}

func (c *liveStateCache) GetClustersInfo() []clustercache.ClusterInfo {
	clusters := make(map[string]clustercache.ClusterCache)
	c.lock.RLock()
	for k := range c.clusters {
		clusters[k] = c.clusters[k]
	}
	c.lock.RUnlock()

	res := make([]clustercache.ClusterInfo, 0)
	for server, c := range clusters {
		info := c.GetClusterInfo()
		info.Server = server
		res = append(res, info)
	}
	return res
}

func (c *liveStateCache) GetClusterCache(server *appv1.Cluster) (clustercache.ClusterCache, error) {
	return c.getSyncedCluster(server)
}

// UpdateShard will update the shard of ClusterSharding when the shard has changed.
func (c *liveStateCache) UpdateShard(shard int) bool {
	return c.clusterSharding.UpdateShard(shard)
}
