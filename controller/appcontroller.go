package controller

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"net/http"
	"reflect"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	resourceutil "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/resource"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubemeta"
	jsonpatch "github.com/evanphx/json-patch"
	log "github.com/sirupsen/logrus"
	otel_codes "go.opentelemetry.io/otel/codes"
	"golang.org/x/sync/semaphore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	informerv1 "k8s.io/client-go/informers/apps/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	commitclient "github.com/argoproj/argo-cd/v3/commitserver/apiclient"
	"github.com/argoproj/argo-cd/v3/common"
	statecache "github.com/argoproj/argo-cd/v3/controller/cache"
	"github.com/argoproj/argo-cd/v3/controller/hydrator"
	hydratortypes "github.com/argoproj/argo-cd/v3/controller/hydrator/types"
	"github.com/argoproj/argo-cd/v3/controller/metrics"
	"github.com/argoproj/argo-cd/v3/controller/sharding"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application"
	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-cd/v3/pkg/client/informers/externalversions/application/v1alpha1"
	applisters "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	applog "github.com/argoproj/argo-cd/v3/util/app/log"
	"github.com/argoproj/argo-cd/v3/util/app/path"
	"github.com/argoproj/argo-cd/v3/util/argo"
	argodiff "github.com/argoproj/argo-cd/v3/util/argo/diff"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
	"github.com/argoproj/argo-cd/v3/util/env"
	"github.com/argoproj/argo-cd/v3/util/stats"

	"github.com/argoproj/argo-cd/v3/pkg/ratelimiter"
	appstatecache "github.com/argoproj/argo-cd/v3/util/cache/appstate"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
	"github.com/argoproj/argo-cd/v3/util/glob"
	"github.com/argoproj/argo-cd/v3/util/helm"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	logutils "github.com/argoproj/argo-cd/v3/util/log"
	settings_util "github.com/argoproj/argo-cd/v3/util/settings"
	traceutil "github.com/argoproj/argo-cd/v3/util/trace"
)

const (
	updateOperationStateTimeout             = 1 * time.Second
	defaultDeploymentInformerResyncDuration = 10 * time.Second
	// orphanedIndex contains application which monitor orphaned resources by namespace
	orphanedIndex = "orphaned"
	// hydrationDestinationIndex contains applications by the repository and branch they hydrate to
	hydrationDestinationIndex = "hydrationDestination"
	// appOperationRequeueDelay is the batching window used when a managed resource changes.
	// The burst of resource change events during a sync is batched by the delaying queue into a
	// single operation processing per window, batching status and operationState writes.
	appOperationRequeueDelay = 5 * time.Second
	// appOperationMaxRequeueInterval is the backstop interval at which an in-progress operation
	// re-enqueues itself. It bounds how long the controller can go without polling an ongoing sync.
	appOperationMaxRequeueInterval = 30 * time.Second
)

type CompareWith int

const (
	// Compare live application state against state defined in latest git revision with no resolved revision caching.
	CompareWithLatestForceResolve CompareWith = 3
	// Compare live application state against state defined in latest git revision.
	CompareWithLatest CompareWith = 2
	// Compare live application state against state defined using revision of most recent comparison.
	CompareWithRecent CompareWith = 1
	// Skip comparison and only refresh application resources tree
	ComparisonWithNothing CompareWith = 0
)

func init() {
	settings_util.ConfigureGoClientFeatures()
}

func (a CompareWith) Max(b CompareWith) CompareWith {
	return CompareWith(math.Max(float64(a), float64(b)))
}

func (a CompareWith) Pointer() *CompareWith {
	return &a
}

// ApplicationController is the controller for application resources.
type ApplicationController struct {
	cache                *appstatecache.Cache
	namespace            string
	kubeClientset        kubernetes.Interface
	kubectl              kube.Kubectl
	applicationClientset appclientset.Interface
	auditLogger          *argo.AuditLogger
	// queue contains app namespace/name
	appRefreshQueue workqueue.TypedRateLimitingInterface[string]
	// queue contains app namespace/name/comparisonType and used to request app refresh with the predefined comparison type
	appComparisonTypeRefreshQueue workqueue.TypedRateLimitingInterface[string]
	appOperationQueue             workqueue.TypedRateLimitingInterface[string]
	projectRefreshQueue           workqueue.TypedRateLimitingInterface[string]
	appHydrateQueue               workqueue.TypedRateLimitingInterface[string]
	hydrationQueue                workqueue.TypedRateLimitingInterface[hydratortypes.HydrationQueueKey]
	appInformer                   cache.SharedIndexInformer
	appLister                     applisters.ApplicationLister
	projInformer                  cache.SharedIndexInformer
	appStateManager               AppStateManager
	stateCache                    statecache.LiveStateCache
	statusRefreshTimeout          time.Duration
	statusHardRefreshTimeout      time.Duration
	statusRefreshJitter           time.Duration
	selfHealTimeout               time.Duration
	selfHealBackoff               *wait.Backoff
	syncTimeout                   time.Duration
	db                            db.ArgoDB
	repoClientset                 apiclient.Clientset
	settingsMgr                   *settings_util.SettingsManager
	refreshRequestedApps          map[string]CompareWith
	refreshRequestedAppsMutex     *sync.Mutex
	metricsServer                 *metrics.MetricsServer
	metricsClusterLabels          []string
	kubectlSemaphore              *semaphore.Weighted
	clusterSharding               sharding.ClusterShardingCache
	projByNameCache               sync.Map
	applicationNamespaces         []string
	ignoreNormalizerOpts          normalizers.IgnoreNormalizerOpts
	lastReconciledAt              map[string]time.Time
	lastReconciledAtMutex         sync.RWMutex
	reconciledAtCache             *appstatecache.Cache
	reconciledAtHeartbeat         time.Duration
	startedAt                     time.Time

	// dynamicClusterDistributionEnabled if disabled deploymentInformer is never initialized
	dynamicClusterDistributionEnabled bool
	deploymentInformer                informerv1.DeploymentInformer

	hydrator *hydrator.Hydrator
}

// NewApplicationController creates new instance of ApplicationController.
func NewApplicationController(
	namespace string,
	settingsMgr *settings_util.SettingsManager,
	kubeClientset kubernetes.Interface,
	applicationClientset appclientset.Interface,
	repoClientset apiclient.Clientset,
	commitClientset commitclient.Clientset,
	argoCache *appstatecache.Cache,
	reconciledAtCache *appstatecache.Cache,
	kubectl kube.Kubectl,
	appResyncPeriod time.Duration,
	appHardResyncPeriod time.Duration,
	appResyncJitter time.Duration,
	reconciledAtHeartbeat time.Duration,
	selfHealTimeout time.Duration,
	selfHealBackoff *wait.Backoff,
	syncTimeout time.Duration,
	repoErrorGracePeriod time.Duration,
	metricsPort int,
	metricsCacheExpiration time.Duration,
	metricsApplicationLabels []string,
	metricsApplicationConditions []string,
	metricsSyncWindows bool,
	metricsClusterLabels []string,
	kubectlParallelismLimit int64,
	persistResourceHealth bool,
	clusterSharding sharding.ClusterShardingCache,
	applicationNamespaces []string,
	rateLimiterConfig *ratelimiter.AppControllerRateLimiterConfig,
	serverSideDiff bool,
	dynamicClusterDistributionEnabled bool,
	ignoreNormalizerOpts normalizers.IgnoreNormalizerOpts,
	enableK8sEvent []string,
	hydratorEnabled bool,
	clusterCacheConfig statecache.ClusterCacheConfig,
) (*ApplicationController, error) {
	log.Infof("appResyncPeriod=%v, appHardResyncPeriod=%v, appResyncJitter=%v", appResyncPeriod, appHardResyncPeriod, appResyncJitter)
	if err := clusterCacheConfig.Validate(); err != nil {
		return nil, fmt.Errorf("invalid cluster cache configuration: %w", err)
	}
	db := db.NewDB(namespace, settingsMgr, kubeClientset)
	if reconciledAtCache == nil {
		reconciledAtCache = argoCache
	}
	if rateLimiterConfig == nil {
		rateLimiterConfig = ratelimiter.GetDefaultAppRateLimiterConfig()
		log.Info("Using default workqueue rate limiter config")
	}
	ctrl := ApplicationController{
		cache:                             argoCache,
		reconciledAtCache:                 reconciledAtCache,
		namespace:                         namespace,
		kubeClientset:                     kubeClientset,
		kubectl:                           kubectl,
		applicationClientset:              applicationClientset,
		appRefreshQueue:                   workqueue.NewTypedRateLimitingQueueWithConfig(ratelimiter.NewCustomAppControllerRateLimiter[string](rateLimiterConfig), workqueue.TypedRateLimitingQueueConfig[string]{Name: "app_reconciliation_queue"}),
		appOperationQueue:                 workqueue.NewTypedRateLimitingQueueWithConfig(ratelimiter.NewCustomAppControllerRateLimiter[string](rateLimiterConfig), workqueue.TypedRateLimitingQueueConfig[string]{Name: "app_operation_processing_queue"}),
		projectRefreshQueue:               workqueue.NewTypedRateLimitingQueueWithConfig(ratelimiter.NewCustomAppControllerRateLimiter[string](rateLimiterConfig), workqueue.TypedRateLimitingQueueConfig[string]{Name: "project_reconciliation_queue"}),
		appComparisonTypeRefreshQueue:     workqueue.NewTypedRateLimitingQueue(ratelimiter.NewCustomAppControllerRateLimiter[string](rateLimiterConfig)),
		appHydrateQueue:                   workqueue.NewTypedRateLimitingQueueWithConfig(ratelimiter.NewCustomAppControllerRateLimiter[string](rateLimiterConfig), workqueue.TypedRateLimitingQueueConfig[string]{Name: "app_hydration_queue"}),
		hydrationQueue:                    workqueue.NewTypedRateLimitingQueueWithConfig(ratelimiter.NewCustomAppControllerRateLimiter[hydratortypes.HydrationQueueKey](rateLimiterConfig), workqueue.TypedRateLimitingQueueConfig[hydratortypes.HydrationQueueKey]{Name: "manifest_hydration_queue"}),
		db:                                db,
		repoClientset:                     repoClientset,
		statusRefreshTimeout:              appResyncPeriod,
		statusHardRefreshTimeout:          appHardResyncPeriod,
		statusRefreshJitter:               appResyncJitter,
		refreshRequestedApps:              make(map[string]CompareWith),
		lastReconciledAt:                  make(map[string]time.Time),
		reconciledAtHeartbeat:             reconciledAtHeartbeat,
		startedAt:                         time.Now(),
		refreshRequestedAppsMutex:         &sync.Mutex{},
		auditLogger:                       argo.NewAuditLogger(kubeClientset, common.CommandApplicationController, enableK8sEvent),
		settingsMgr:                       settingsMgr,
		selfHealTimeout:                   selfHealTimeout,
		selfHealBackoff:                   selfHealBackoff,
		syncTimeout:                       syncTimeout,
		clusterSharding:                   clusterSharding,
		projByNameCache:                   sync.Map{},
		applicationNamespaces:             applicationNamespaces,
		dynamicClusterDistributionEnabled: dynamicClusterDistributionEnabled,
		ignoreNormalizerOpts:              ignoreNormalizerOpts,
		metricsClusterLabels:              metricsClusterLabels,
	}
	if hydratorEnabled {
		ctrl.hydrator = hydrator.NewHydrator(&ctrl, appResyncPeriod, commitClientset, repoClientset, db)
	}
	if kubectlParallelismLimit > 0 {
		ctrl.kubectlSemaphore = semaphore.NewWeighted(kubectlParallelismLimit)
	}
	kubectl.SetOnKubectlRun(ctrl.onKubectlRun)
	appInformer, appLister := ctrl.newApplicationInformerAndLister()
	indexers := cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}
	projInformer := v1alpha1.NewAppProjectInformer(applicationClientset, namespace, appResyncPeriod, indexers)
	var err error
	_, err = projInformer.AddEventHandler(ctrl.appProjectEventHandlerFuncs())
	if err != nil {
		return nil, err
	}

	factory := informers.NewSharedInformerFactoryWithOptions(ctrl.kubeClientset, defaultDeploymentInformerResyncDuration, informers.WithNamespace(settingsMgr.GetNamespace()))

	var deploymentInformer informerv1.DeploymentInformer

	// only initialize deployment informer if dynamic distribution is enabled
	if dynamicClusterDistributionEnabled {
		deploymentInformer = factory.Apps().V1().Deployments()
	}

	readinessHealthCheck := func(_ *http.Request) error {
		if dynamicClusterDistributionEnabled {
			applicationControllerName := env.StringFromEnv(common.EnvAppControllerName, common.DefaultApplicationControllerName)
			appControllerDeployment, err := deploymentInformer.Lister().Deployments(settingsMgr.GetNamespace()).Get(applicationControllerName)
			if err != nil {
				if !apierrors.IsNotFound(err) {
					return fmt.Errorf("error retrieving Application Controller Deployment: %w", err)
				}
				appControllerDeployment = nil
			}
			if appControllerDeployment != nil {
				if appControllerDeployment.Spec.Replicas != nil && int(*appControllerDeployment.Spec.Replicas) <= 0 {
					return fmt.Errorf("application controller deployment replicas is not set or is less than 0, replicas: %d", *appControllerDeployment.Spec.Replicas)
				}
				shard := env.ParseNumFromEnv(common.EnvControllerShard, -1, -math.MaxInt32, math.MaxInt32)
				shard, err := sharding.GetOrUpdateShardFromConfigMap(kubeClientset.(*kubernetes.Clientset), settingsMgr, int(*appControllerDeployment.Spec.Replicas), shard)
				if err != nil {
					return fmt.Errorf("error while updating the heartbeat for to the Shard Mapping ConfigMap: %w", err)
				}

				// update the shard number in the clusterSharding, and resync all applications if the shard number is updated
				if ctrl.clusterSharding.UpdateShard(shard) {
					// update shard number in stateCache
					ctrl.stateCache.UpdateShard(shard)

					// resync all applications
					if err := ctrl.resyncAppsAfterShardChange(); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}

	metricsAddr := fmt.Sprintf("0.0.0.0:%d", metricsPort)

	ctrl.metricsServer, err = metrics.NewMetricsServer(metricsAddr, appLister, ctrl.canProcessAppWithDestination, readinessHealthCheck, metricsApplicationLabels, metricsApplicationConditions, ctrl.getAppProj, metricsSyncWindows)
	if err != nil {
		return nil, err
	}
	if metricsCacheExpiration.Seconds() != 0 {
		err = ctrl.metricsServer.SetExpiration(metricsCacheExpiration)
		if err != nil {
			return nil, err
		}
	}
	stateCache := statecache.NewLiveStateCache(db, appInformer, ctrl.settingsMgr, ctrl.metricsServer, ctrl.handleObjectUpdated, clusterSharding, argo.NewResourceTracking(), clusterCacheConfig, ignoreNormalizerOpts)
	appStateManager := NewAppStateManager(db, applicationClientset, repoClientset, namespace, kubectl, ctrl.onKubectlRun, ctrl.settingsMgr, stateCache, ctrl.metricsServer, argoCache, ctrl.statusRefreshTimeout, argo.NewResourceTracking(), persistResourceHealth, repoErrorGracePeriod, serverSideDiff, ignoreNormalizerOpts)
	ctrl.appInformer = appInformer
	ctrl.appLister = appLister
	ctrl.projInformer = projInformer
	ctrl.deploymentInformer = deploymentInformer
	ctrl.appStateManager = appStateManager
	ctrl.stateCache = stateCache

	return &ctrl, nil
}

func (ctrl *ApplicationController) InvalidateProjectsCache(names ...string) {
	if len(names) > 0 {
		for _, name := range names {
			ctrl.projByNameCache.Delete(name)
		}
	} else if ctrl != nil {
		ctrl.projByNameCache.Range(func(key, _ any) bool {
			ctrl.projByNameCache.Delete(key)
			return true
		})
	}
}

func (ctrl *ApplicationController) GetMetricsServer() *metrics.MetricsServer {
	return ctrl.metricsServer
}

func (ctrl *ApplicationController) onKubectlRun(command string) (kube.CleanupFunc, error) {
	ctrl.metricsServer.IncKubectlExec(command)
	if ctrl.kubectlSemaphore != nil {
		if err := ctrl.kubectlSemaphore.Acquire(context.Background(), 1); err != nil {
			return nil, err
		}
		ctrl.metricsServer.IncKubectlExecPending(command)
	}
	return func() {
		if ctrl.kubectlSemaphore != nil {
			ctrl.kubectlSemaphore.Release(1)
			ctrl.metricsServer.DecKubectlExecPending(command)
		}
	}, nil
}

func isSelfReferencedApp(app *appv1.Application, ref corev1.ObjectReference) bool {
	gvk := ref.GroupVersionKind()
	return ref.UID == app.UID &&
		ref.Name == app.Name &&
		ref.Namespace == app.Namespace &&
		gvk.Group == application.Group &&
		gvk.Kind == application.ApplicationKind
}

func (ctrl *ApplicationController) newAppProjCache(name string) *appProjCache {
	return &appProjCache{name: name, ctrl: ctrl}
}

type appProjCache struct {
	name string
	ctrl *ApplicationController

	lock    sync.Mutex
	appProj *appv1.AppProject
}

// GetAppProject gets an AppProject from the cache. If the AppProject is not
// yet cached, retrieves the AppProject from the K8s control plane and stores
// in the cache.
func (projCache *appProjCache) GetAppProject(ctx context.Context) (*appv1.AppProject, error) {
	projCache.lock.Lock()
	defer projCache.lock.Unlock()
	if projCache.appProj != nil {
		return projCache.appProj, nil
	}
	proj, err := argo.GetAppProjectByName(ctx, projCache.name, applisters.NewAppProjectLister(projCache.ctrl.projInformer.GetIndexer()), projCache.ctrl.namespace, projCache.ctrl.settingsMgr, projCache.ctrl.db)
	if err != nil {
		return nil, err
	}
	projCache.appProj = proj
	return projCache.appProj, nil
}

// getAppProj gets the AppProject for the given Application app.
func (ctrl *ApplicationController) getAppProj(app *appv1.Application) (*appv1.AppProject, error) {
	projCache, _ := ctrl.projByNameCache.Load(app.Spec.GetProject())
	if projCache == nil {
		projCache = ctrl.newAppProjCache(app.Spec.GetProject())
		ctrl.projByNameCache.Store(app.Spec.GetProject(), projCache)
	}
	proj, err := projCache.(*appProjCache).GetAppProject(context.TODO())
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, err
		}
		return nil, fmt.Errorf("could not retrieve AppProject '%s' from cache: %w", app.Spec.Project, err)
	}
	if !proj.IsAppNamespacePermitted(app, ctrl.namespace) {
		return nil, argo.ErrProjectNotPermitted(app.GetName(), app.GetNamespace(), proj.GetName())
	}
	return proj, nil
}

func (ctrl *ApplicationController) handleObjectUpdated(managedByApp map[string]bool, ref corev1.ObjectReference) {
	// if namespaced resource is not managed by any app it might be orphaned resource of some other apps
	if len(managedByApp) == 0 && ref.Namespace != "" {
		// retrieve applications which monitor orphaned resources in the same namespace and refresh them unless resource is denied in app project
		if objs, err := ctrl.appInformer.GetIndexer().ByIndex(orphanedIndex, ref.Namespace); err == nil {
			for i := range objs {
				app, ok := objs[i].(*appv1.Application)
				if !ok {
					continue
				}

				managedByApp[app.InstanceName(ctrl.namespace)] = true
			}
		}
	}
	for appName, isManagedResource := range managedByApp {
		// The appName is given as <namespace>_<name>, but the indexer needs it
		// format <namespace>/<name>
		appKey := ctrl.toAppKey(appName)
		obj, exists, err := ctrl.appInformer.GetIndexer().GetByKey(appKey)
		app, ok := obj.(*appv1.Application)
		if exists && err == nil && ok && isSelfReferencedApp(app, ref) {
			// Don't force refresh app if related resource is application itself. This prevents infinite reconciliation loop.
			continue
		}

		if !ctrl.canProcessApp(obj) {
			// Don't force refresh app if app belongs to a different controller shard or is outside the allowed namespaces.
			continue
		}

		logCtx := log.WithFields(applog.GetAppLogFields(app))
		// Enforce application's permission for the source namespace
		_, err = ctrl.getAppProj(app)
		if err != nil {
			logCtx.WithError(err).Errorf("Unable to determine project for app")
			continue
		}

		level := ComparisonWithNothing
		if isManagedResource {
			level = CompareWithRecent
		}

		namespace := ref.Namespace
		if ref.Namespace == "" {
			namespace = "(cluster-scoped)"
		}

		refreshLogCtx := logCtx.WithFields(log.Fields{
			"comparison-level": level,
			"namespace":        namespace,
			"name":             ref.Name,
			"api-version":      ref.APIVersion,
			"kind":             ref.Kind,
			"server":           app.Spec.Destination.Server,
			"cluster-name":     app.Spec.Destination.Name,
		})
		// A managed resource change triggers an actual reconciliation (CompareWithRecent),
		// so log it at Info to give visibility into what caused the reconcile. Other object
		// updates (orphan, child of managed resources) only refresh the resource tree,
		// so keep them at Debug level to limit noise.
		if isManagedResource {
			refreshLogCtx.Info("Requesting app refresh caused by object update")
		} else {
			refreshLogCtx.Debug("Requesting app refresh caused by object update")
		}

		ctrl.requestAppRefresh(app.QualifiedName(), &level, nil)

		if isManagedResource && ctrl.shouldProcessOperation(app) {
			// When a managed object is updated, we re-evaluate the ongoing sync operation for progress.
			ctrl.appOperationQueue.AddAfter(ctrl.toAppKey(app.QualifiedName()), appOperationRequeueDelay)
		}
	}
}

// setAppManagedResources will build a list of ResourceDiff based on the provided comparisonResult
// and persist app resources related data in the cache. Will return the persisted ApplicationTree.
func (ctrl *ApplicationController) setAppManagedResources(ctx context.Context, destCluster *appv1.Cluster, a *appv1.Application, comparisonResult *comparisonResult) (*appv1.ApplicationTree, error) {
	ts := stats.NewTimingStats()
	defer func() {
		logCtx := log.WithFields(applog.GetAppLogFields(a))
		for k, v := range ts.Timings() {
			logCtx = logCtx.WithField(k, v.Milliseconds())
		}
		logCtx = logCtx.WithField("time_ms", time.Since(ts.StartTime).Milliseconds())
		logCtx.Debug("Finished setting app managed resources")
	}()
	managedResources, err := ctrl.hideSecretData(ctx, destCluster, a, comparisonResult)
	ts.AddCheckpoint("hide_secret_data_ms")
	if err != nil {
		return nil, fmt.Errorf("error getting managed resources: %w", err)
	}
	tree, err := ctrl.getResourceTree(destCluster, a, managedResources)
	ts.AddCheckpoint("get_resource_tree_ms")
	if err != nil {
		return nil, fmt.Errorf("error getting resource tree: %w", err)
	}
	err = ctrl.cache.SetAppResourcesTree(a.InstanceName(ctrl.namespace), tree)
	ts.AddCheckpoint("set_app_resources_tree_ms")
	if err != nil {
		return nil, fmt.Errorf("error setting app resource tree: %w", err)
	}
	err = ctrl.cache.SetAppManagedResources(a.InstanceName(ctrl.namespace), managedResources)
	ts.AddCheckpoint("set_app_managed_resources_ms")
	if err != nil {
		return nil, fmt.Errorf("error setting app managed resources: %w", err)
	}
	return tree, nil
}

// returns true of given resources exist in the namespace by default and not managed by the user
func isKnownOrphanedResourceExclusion(key kube.ResourceKey, proj *appv1.AppProject) bool {
	if key.Namespace == "default" && key.Group == "" && key.Kind == kube.ServiceKind && key.Name == "kubernetes" {
		return true
	}
	if key.Group == "" && key.Kind == kube.ServiceAccountKind && key.Name == "default" {
		return true
	}
	if key.Group == "" && key.Kind == "ConfigMap" && key.Name == "kube-root-ca.crt" {
		return true
	}
	list := proj.Spec.OrphanedResources.Ignore
	for _, item := range list {
		if item.Kind == "" || glob.Match(item.Kind, key.Kind) {
			if glob.Match(item.Group, key.Group) {
				if item.Name == "" || glob.Match(item.Name, key.Name) {
					return true
				}
			}
		}
	}
	return false
}

func (ctrl *ApplicationController) getResourceTree(destCluster *appv1.Cluster, a *appv1.Application, managedResources []*appv1.ResourceDiff) (*appv1.ApplicationTree, error) {
	ts := stats.NewTimingStats()
	defer func() {
		logCtx := log.WithFields(applog.GetAppLogFields(a))
		for k, v := range ts.Timings() {
			logCtx = logCtx.WithField(k, v.Milliseconds())
		}
		logCtx = logCtx.WithField("time_ms", time.Since(ts.StartTime).Milliseconds())
		logCtx.Debug("Finished getting resource tree")
	}()
	nodes := make([]appv1.ResourceNode, 0)
	proj, err := ctrl.getAppProj(a)
	ts.AddCheckpoint("get_app_proj_ms")
	if err != nil {
		return nil, fmt.Errorf("failed to get project: %w", err)
	}

	orphanedNodesMap := make(map[kube.ResourceKey]appv1.ResourceNode)
	warnOrphaned := true
	if proj.Spec.OrphanedResources != nil {
		orphanedNodesMap, err = ctrl.stateCache.GetNamespaceTopLevelResources(destCluster, a.Spec.Destination.Namespace)
		if err != nil {
			return nil, fmt.Errorf("failed to get namespace top-level resources: %w", err)
		}
		warnOrphaned = proj.Spec.OrphanedResources.IsWarn()
	}
	ts.AddCheckpoint("get_orphaned_resources_ms")
	managedResourcesKeys := make([]kube.ResourceKey, 0, len(managedResources))
	for i := range managedResources {
		managedResource := managedResources[i]
		delete(orphanedNodesMap, kube.NewResourceKey(managedResource.Group, managedResource.Kind, managedResource.Namespace, managedResource.Name))
		live, err := kubemeta.NewKubeJson([]byte(managedResource.LiveState))
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal live state of managed resources: %w", err)
		}

		if live.IsEmpty() {
			target, err := kubemeta.NewKubeJson([]byte(managedResource.TargetState))
			if err != nil {
				return nil, fmt.Errorf("failed to unmarshal target state of managed resources: %w", err)
			}
			nodes = append(nodes, appv1.ResourceNode{
				Version:   target.GroupVersionKind().Version,
				Name:      managedResource.Name,
				Kind:      managedResource.Kind,
				Group:     managedResource.Group,
				Namespace: managedResource.Namespace,
				Health: &appv1.HealthStatus{
					Status: health.HealthStatusMissing,
				},
			})
		} else {
			managedResourcesKeys = append(managedResourcesKeys, kubemeta.GetResourceKey(live))
		}
	}
	// Process managed resources and their children, including cross-namespace relationships
	// from cluster-scoped parents (e.g., Crossplane CompositeResourceDefinitions)
	err = ctrl.stateCache.IterateHierarchyV2(destCluster, managedResourcesKeys, func(child appv1.ResourceNode, _ string) bool {
		permitted, _ := proj.IsResourcePermitted(schema.GroupKind{Group: child.Group, Kind: child.Kind}, child.Name, child.Namespace, destCluster, func(project string) ([]*appv1.Cluster, error) {
			clusters, err := ctrl.db.GetProjectClusters(context.TODO(), project)
			if err != nil {
				return nil, fmt.Errorf("failed to get project clusters: %w", err)
			}
			return clusters, nil
		})
		if !permitted {
			return false
		}
		nodes = append(nodes, child)
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("failed to iterate resource hierarchy v2: %w", err)
	}
	ts.AddCheckpoint("process_managed_resources_ms")
	orphanedNodes := make([]appv1.ResourceNode, 0)
	orphanedNodesKeys := make([]kube.ResourceKey, 0, len(orphanedNodesMap))
	for k := range orphanedNodesMap {
		if k.Namespace != "" && proj.IsGroupKindNamePermitted(k.GroupKind(), k.Name, true) && !isKnownOrphanedResourceExclusion(k, proj) {
			orphanedNodesKeys = append(orphanedNodesKeys, k)
		}
	}
	// Many resources in a namespace carry the same app name, so each name is looked up once.
	appExists := map[string]bool{}
	// Process orphaned resources
	err = ctrl.stateCache.IterateHierarchyV2(destCluster, orphanedNodesKeys, func(child appv1.ResourceNode, appName string) bool {
		belongToAnotherApp := false
		if appName != "" {
			exists, checked := appExists[appName]
			if !checked {
				_, found, err := ctrl.appInformer.GetIndexer().GetByKey(ctrl.toAppKey(appName))
				exists = found && err == nil
				appExists[appName] = exists
			}
			belongToAnotherApp = exists
		}

		if belongToAnotherApp {
			return false
		}

		permitted, _ := proj.IsResourcePermitted(schema.GroupKind{Group: child.Group, Kind: child.Kind}, child.Name, child.Namespace, destCluster, func(project string) ([]*appv1.Cluster, error) {
			return ctrl.db.GetProjectClusters(context.TODO(), project)
		})

		if !permitted {
			return false
		}
		orphanedNodes = append(orphanedNodes, child)
		return true
	})
	if err != nil {
		return nil, err
	}

	var conditions []appv1.ApplicationCondition
	if len(orphanedNodes) > 0 && warnOrphaned {
		conditions = []appv1.ApplicationCondition{{
			Type:    appv1.ApplicationConditionOrphanedResourceWarning,
			Message: fmt.Sprintf("Application has %d orphaned resources", len(orphanedNodes)),
		}}
	}
	ctrl.metricsServer.SetOrphanedResourcesMetric(a, len(orphanedNodes))
	a.Status.SetConditions(conditions, map[appv1.ApplicationConditionType]bool{appv1.ApplicationConditionOrphanedResourceWarning: true})
	sort.Slice(orphanedNodes, func(i, j int) bool {
		return orphanedNodes[i].ResourceRef.String() < orphanedNodes[j].ResourceRef.String()
	})
	ts.AddCheckpoint("process_orphaned_resources_ms")

	hosts, err := ctrl.getAppHosts(destCluster, a, nodes)
	if err != nil {
		return nil, fmt.Errorf("failed to get app hosts: %w", err)
	}
	ts.AddCheckpoint("get_app_hosts_ms")
	return &appv1.ApplicationTree{Nodes: nodes, OrphanedNodes: orphanedNodes, Hosts: hosts}, nil
}

func (ctrl *ApplicationController) getAppHosts(destCluster *appv1.Cluster, a *appv1.Application, appNodes []appv1.ResourceNode) ([]appv1.HostInfo, error) {
	ts := stats.NewTimingStats()
	defer func() {
		logCtx := log.WithFields(applog.GetAppLogFields(a))
		for k, v := range ts.Timings() {
			logCtx = logCtx.WithField(k, v.Milliseconds())
		}
		logCtx = logCtx.WithField("time_ms", time.Since(ts.StartTime).Milliseconds())
		logCtx.Debug("Finished getting app hosts")
	}()
	supportedResourceNames := map[corev1.ResourceName]bool{
		corev1.ResourceCPU:     true,
		corev1.ResourceStorage: true,
		corev1.ResourceMemory:  true,
	}
	var appPods []kube.ResourceKey
	for _, node := range appNodes {
		if node.Group == "" && node.Kind == kube.PodKind {
			appPods = append(appPods, kube.NewResourceKey(node.Group, node.Kind, node.Namespace, node.Name))
		}
	}
	if len(appPods) == 0 {
		return nil, nil
	}

	// The app's own pods are read live, since their changes are what refresh
	// the app; only neighbors come from the shared index.
	livePods, index, err := ctrl.stateCache.GetClusterHosts(destCluster, appPods)
	ts.AddCheckpoint("get_cluster_hosts_ms")
	if err != nil || index == nil {
		return nil, err
	}
	appPodsByNode := map[string][]statecache.PodInfo{}
	for _, pod := range livePods {
		appPodsByNode[pod.NodeName] = append(appPodsByNode[pod.NodeName], pod)
	}
	allNodesInfo := index.Nodes
	neighborRequests := index.NeighborRequests(slices.Collect(maps.Keys(appPodsByNode)), appPods)
	allowedNodeLabels := ctrl.settingsMgr.GetAllowedNodeLabels()

	var hosts []appv1.HostInfo
	for nodeName, podsOnNode := range appPodsByNode {
		node, ok := allNodesInfo[nodeName]
		if !ok {
			continue
		}

		resources := map[corev1.ResourceName]appv1.HostResourceInfo{}
		for name, resource := range node.Capacity {
			info := resources[name]
			info.ResourceName = name
			info.Capacity += resource.MilliValue()
			resources[name] = info
		}

		for _, pod := range podsOnNode {
			for name, resource := range pod.ResourceRequests {
				if !supportedResourceNames[name] {
					continue
				}

				info := resources[name]
				info.RequestedByApp += resource.MilliValue()
				resources[name] = info
			}
		}

		for name, total := range neighborRequests[nodeName] {
			if !supportedResourceNames[name] {
				continue
			}
			info := resources[name]
			info.RequestedByNeighbors += total
			resources[name] = info
		}

		var resourcesInfo []appv1.HostResourceInfo
		for _, info := range resources {
			if supportedResourceNames[info.ResourceName] && info.Capacity > 0 {
				resourcesInfo = append(resourcesInfo, info)
			}
		}
		sort.Slice(resourcesInfo, func(i, j int) bool {
			return resourcesInfo[i].ResourceName < resourcesInfo[j].ResourceName
		})

		nodeLabels := make(map[string]string)
		for _, label := range allowedNodeLabels {
			if val, ok := node.Labels[label]; ok {
				nodeLabels[label] = val
			}
		}

		hosts = append(hosts, appv1.HostInfo{Name: nodeName, SystemInfo: node.SystemInfo, ResourcesInfo: resourcesInfo, Labels: nodeLabels})
	}
	ts.AddCheckpoint("process_app_pods_by_node_ms")
	return hosts, nil
}

func (ctrl *ApplicationController) hideSecretData(ctx context.Context, destCluster *appv1.Cluster, app *appv1.Application, comparisonResult *comparisonResult) ([]*appv1.ResourceDiff, error) {
	items := make([]*appv1.ResourceDiff, len(comparisonResult.managedResources))
	for i := range comparisonResult.managedResources {
		res := comparisonResult.managedResources[i]
		item := appv1.ResourceDiff{
			Namespace:       res.Namespace,
			Name:            res.Name,
			Group:           res.Group,
			Kind:            res.Kind,
			Hook:            res.Hook,
			ResourceVersion: res.ResourceVersion,
		}

		target := res.Target
		live := res.Live
		resDiff := res.Diff
		if res.Kind == kube.SecretKind && res.Group == "" {
			var err error
			hideAnnots := ctrl.settingsMgr.GetSensitiveAnnotations()
			target, live, err = diff.HideSecretData(res.Target, res.Live, hideAnnots)
			if err != nil {
				return nil, fmt.Errorf("error hiding secret data: %w", err)
			}
			// server-side diff removes webhook mutations on updates; recomputing
			// client-side here would resurrect that drift.
			useSSDResult := comparisonResult.diffConfig != nil &&
				comparisonResult.diffConfig.ServerSideDiff() &&
				res.Target != nil && res.Live != nil
			// gitops-engine SSD leaves masking to the caller, so resDiff still holds raw
			// Secret data and annotations. Re-mask both sides as a pair.
			if useSSDResult {
				var predicted, normalized *unstructured.Unstructured
				if len(resDiff.PredictedLive) > 0 && string(resDiff.PredictedLive) != "null" {
					predicted = &unstructured.Unstructured{}
					if err := json.Unmarshal(resDiff.PredictedLive, predicted); err != nil {
						return nil, fmt.Errorf("error unmarshaling predicted live for secret masking: %w", err)
					}
				}
				if len(resDiff.NormalizedLive) > 0 && string(resDiff.NormalizedLive) != "null" {
					normalized = &unstructured.Unstructured{}
					if err := json.Unmarshal(resDiff.NormalizedLive, normalized); err != nil {
						return nil, fmt.Errorf("error unmarshaling normalized live for secret masking: %w", err)
					}
				}
				predicted, normalized, err = diff.HideSecretData(predicted, normalized, hideAnnots)
				if err != nil {
					return nil, fmt.Errorf("error hiding secret data in diff result: %w", err)
				}
				if predicted != nil {
					resDiff.PredictedLive, err = json.Marshal(predicted)
					if err != nil {
						return nil, fmt.Errorf("error marshaling masked predicted live: %w", err)
					}
				}
				if normalized != nil {
					resDiff.NormalizedLive, err = json.Marshal(normalized)
					if err != nil {
						return nil, fmt.Errorf("error marshaling masked normalized live: %w", err)
					}
				}
			}
			if !useSSDResult {
				compareOptions, err := ctrl.settingsMgr.GetResourceCompareOptions()
				if err != nil {
					return nil, fmt.Errorf("error getting resource compare options: %w", err)
				}
				resourceOverrides, err := ctrl.settingsMgr.GetResourceOverrides()
				if err != nil {
					return nil, fmt.Errorf("error getting resource overrides: %w", err)
				}
				appLabelKey, err := ctrl.settingsMgr.GetAppInstanceLabelKey()
				if err != nil {
					return nil, fmt.Errorf("error getting app instance label key: %w", err)
				}
				trackingMethod, err := ctrl.settingsMgr.GetTrackingMethod()
				if err != nil {
					return nil, fmt.Errorf("error getting tracking method: %w", err)
				}

				clusterCache, err := ctrl.stateCache.GetClusterCache(destCluster)
				if err != nil {
					return nil, fmt.Errorf("error getting cluster cache: %w", err)
				}
				diffConfig, err := argodiff.NewDiffConfigBuilder().
					WithDiffSettings(app.Spec.IgnoreDifferences, resourceOverrides, compareOptions.IgnoreAggregatedRoles, ctrl.ignoreNormalizerOpts).
					WithTracking(appLabelKey, trackingMethod).
					WithNoCache().
					WithLogger(logutils.NewLogrusLogger(logutils.NewWithCurrentConfig())).
					WithOpenAPISchemaResolver(clusterCache.NewOpenAPISchemaResolver()).
					Build()
				if err != nil {
					return nil, fmt.Errorf("appcontroller error building diff config: %w", err)
				}

				diffResult, err := argodiff.StateDiff(ctx, live, target, diffConfig)
				if err != nil {
					return nil, fmt.Errorf("error applying diff: %w", err)
				}
				resDiff = diffResult
			}
		}

		if live != nil {
			data, err := json.Marshal(live)
			if err != nil {
				return nil, fmt.Errorf("error marshaling live json: %w", err)
			}
			item.LiveState = string(data)
		} else {
			item.LiveState = "null"
		}

		if target != nil {
			data, err := json.Marshal(target)
			if err != nil {
				return nil, fmt.Errorf("error marshaling target json: %w", err)
			}
			item.TargetState = string(data)
		} else {
			item.TargetState = "null"
		}
		item.PredictedLiveState = string(resDiff.PredictedLive)
		item.NormalizedLiveState = string(resDiff.NormalizedLive)
		item.Modified = resDiff.Modified

		items[i] = &item
	}
	return items, nil
}

// Run starts the Application CRD controller.
// normalizeHydrationProcessors clamps the configured number of manifest hydration workers to a safe
// minimum. The --hydration-processors flag / ARGOCD_APPLICATION_CONTROLLER_HYDRATION_PROCESSORS env var
// can be set to 0 or a negative value on the command line (the env default is clamped, but an explicit
// flag value is not). Starting zero workers would silently stall hydration, so fall back to a single
// worker and warn. See https://github.com/argoproj/argo-cd/issues/27926.
func normalizeHydrationProcessors(hydrationProcessors int) int {
	if hydrationProcessors < 1 {
		log.Warnf("hydration-processors was set to %d; hydration requires at least one worker, using 1 instead", hydrationProcessors)
		return 1
	}
	return hydrationProcessors
}

func (ctrl *ApplicationController) Run(ctx context.Context, statusProcessors int, operationProcessors int, hydrationProcessors int) {
	defer runtime.HandleCrash()
	defer ctrl.appRefreshQueue.ShutDown()
	defer ctrl.appComparisonTypeRefreshQueue.ShutDown()
	defer ctrl.appOperationQueue.ShutDown()
	defer ctrl.projectRefreshQueue.ShutDown()
	defer ctrl.appHydrateQueue.ShutDown()
	defer ctrl.hydrationQueue.ShutDown()

	ctrl.RegisterClusterSecretUpdater(ctx)
	ctrl.metricsServer.RegisterClustersInfoSource(ctx, ctrl.stateCache, ctrl.db, ctrl.metricsClusterLabels)

	if ctrl.dynamicClusterDistributionEnabled {
		// only start deployment informer if dynamic distribution is enabled
		go ctrl.deploymentInformer.Informer().Run(ctx.Done())
	}

	clusters, err := ctrl.db.ListClusters(ctx)
	if err != nil {
		log.WithError(err).Warn("Cannot init sharding. Error while querying clusters list from database")
	} else {
		appItems, err := ctrl.getAppList(metav1.ListOptions{})

		if err != nil {
			log.WithError(err).Warn("Cannot init sharding. Error while querying application list from database")
		} else {
			ctrl.clusterSharding.Init(clusters, appItems)
		}
	}

	go ctrl.appInformer.Run(ctx.Done())
	go ctrl.projInformer.Run(ctx.Done())

	errors.CheckError(ctrl.stateCache.Init())

	if !cache.WaitForCacheSync(ctx.Done(), ctrl.appInformer.HasSynced, ctrl.projInformer.HasSynced) {
		log.Error("Timed out waiting for caches to sync")
		return
	}

	go func() { errors.CheckError(ctrl.stateCache.Run(ctx)) }()
	go func() { errors.CheckError(ctrl.metricsServer.ListenAndServe()) }()

	for range statusProcessors {
		go wait.Until(func() {
			for ctrl.processAppRefreshQueueItem() {
			}
		}, time.Second, ctx.Done())
	}

	for range operationProcessors {
		go wait.Until(func() {
			for ctrl.processAppOperationQueueItem() {
			}
		}, time.Second, ctx.Done())
	}

	go wait.Until(func() {
		for ctrl.processAppComparisonTypeQueueItem() {
		}
	}, time.Second, ctx.Done())

	go wait.Until(func() {
		for ctrl.processProjectQueueItem(ctx) {
		}
	}, time.Second, ctx.Done())

	if ctrl.hydrator != nil {
		// The app hydrate queue is keyed per application. Its only job is to decide whether the
		// app needs hydration and, if so, enqueue the (deduped) hydration key. The Hydrating
		// status mark and all subsequent per-app status writes live on the hydration queue side,
		// so this worker is just an enqueuer and a single goroutine is sufficient
		// (https://github.com/argoproj/argo-cd/issues/27926).
		go wait.Until(func() {
			for ctrl.processAppHydrateQueueItem() {
			}
		}, time.Second, ctx.Done())

		// The hydration queue does the heavy lifting (marking apps Hydrating, generating
		// manifests, committing to the hydrated branch, and writing the per-app statuses) and is
		// keyed by {SourceRepoURL, SourceTargetRevision, DestinationBranch}. Because it is a
		// rate-limiting workqueue, the same key is never processed by two workers at once, so
		// additional workers only parallelize hydration across *distinct* keys. The per-key dedup
		// is also what makes the status writes safe to do inside this worker rather than ahead of
		// time on the app hydrate queue. This is the concurrency knob requested in #27926.
		for range normalizeHydrationProcessors(hydrationProcessors) {
			go wait.Until(func() {
				for ctrl.processHydrationQueueItem() {
				}
			}, time.Second, ctx.Done())
		}
	}

	<-ctx.Done()
}

// requestAppRefresh adds a request for given app to the refresh queue. appName
// needs to be the qualified name of the application, i.e. <namespace>/<name>.
func (ctrl *ApplicationController) requestAppRefresh(appName string, compareWith *CompareWith, after *time.Duration) {
	key := ctrl.toAppKey(appName)

	if compareWith != nil && after != nil {
		ctrl.appComparisonTypeRefreshQueue.AddAfter(fmt.Sprintf("%s/%d", key, *compareWith), *after)
	} else {
		if compareWith != nil {
			ctrl.refreshRequestedAppsMutex.Lock()
			ctrl.refreshRequestedApps[key] = compareWith.Max(ctrl.refreshRequestedApps[key])
			ctrl.refreshRequestedAppsMutex.Unlock()
		}
		if after != nil {
			ctrl.appRefreshQueue.AddAfter(key, *after)
		} else {
			ctrl.appRefreshQueue.AddRateLimited(key)
		}
	}
}

func (ctrl *ApplicationController) isRefreshRequested(appName string) (bool, CompareWith) {
	ctrl.refreshRequestedAppsMutex.Lock()
	defer ctrl.refreshRequestedAppsMutex.Unlock()
	level, ok := ctrl.refreshRequestedApps[appName]
	if ok {
		delete(ctrl.refreshRequestedApps, appName)
	}
	return ok, level
}

func (ctrl *ApplicationController) processAppOperationQueueItem() (processNext bool) {
	appKey, shutdown := ctrl.appOperationQueue.Get()
	if shutdown {
		processNext = false
		return processNext
	}
	processNext = true
	defer func() {
		if r := recover(); r != nil {
			log.WithField("appkey", appKey).Errorf("Recovered from panic: %+v\n%s", r, debug.Stack())
		}
		ctrl.appOperationQueue.Done(appKey)
	}()

	obj, exists, err := ctrl.appInformer.GetIndexer().GetByKey(appKey)
	if err != nil {
		log.WithField("appkey", appKey).WithError(err).Error("Failed to get application from informer index")
		return processNext
	}
	if !exists {
		// This happens after app was deleted, but the work queue still had an entry for it.
		return processNext
	}
	origApp, ok := obj.(*appv1.Application)
	if !ok {
		log.WithField("appkey", appKey).Warn("Key in index is not an application")
		return processNext
	}
	if !ctrl.shouldProcessOperation(origApp) {
		// Exit early if the app was added to the operation queue,
		// but it does not need to process an operation.
		return processNext
	}
	app := origApp.DeepCopy()

	logCtx := log.WithFields(applog.GetAppLogFields(app))
	ts := stats.NewTimingStats()
	defer func() {
		for k, v := range ts.Timings() {
			logCtx = logCtx.WithField(k, v.Milliseconds())
		}
		logCtx = logCtx.WithField("time_ms", time.Since(ts.StartTime).Milliseconds())
		logCtx.Debug("Finished processing app operation queue item")
	}()

	if app.Operation != nil {
		// If we get here, we are about to process an operation, but we cannot rely on informer since it might have stale data.
		// So always retrieve the latest version to ensure it is not stale to avoid unnecessary syncing.
		// We cannot rely on informer since applications might be updated by both application controller and api server.
		freshApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.ObjectMeta.Namespace).Get(context.Background(), app.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				ctrl.evictDeletedApp(app)
			} else {
				logCtx.WithError(err).Error("Failed to retrieve latest application state")
			}
			return processNext
		}
		app = freshApp
	}
	ts.AddCheckpoint("get_fresh_app_ms")

	if app.Operation != nil {
		ctrl.processRequestedAppOperation(app)
		ts.AddCheckpoint("process_requested_app_operation_ms")
	} else if app.DeletionTimestamp != nil {
		// processAppOperationQueueItem is a workqueue entry point with no inbound request context, so
		// context.Background() roots the deletion operation's context tree.
		ctx := context.Background()
		if err = ctrl.finalizeApplicationDeletion(ctx, app, func(project string) ([]*appv1.Cluster, error) {
			return ctrl.db.GetProjectClusters(ctx, project)
		}); err != nil {
			ctrl.setAppCondition(app, appv1.ApplicationCondition{
				Type:    appv1.ApplicationConditionDeletionError,
				Message: err.Error(),
			})
			message := fmt.Sprintf("Unable to delete application resources: %v", err.Error())
			ctrl.logAppEvent(ctx, app, argo.EventInfo{Reason: argo.EventReasonStatusRefreshed, Type: corev1.EventTypeWarning}, message)
		} else {
			// Clear DeletionError condition if deletion is progressing successfully
			app.Status.SetConditions([]appv1.ApplicationCondition{}, map[appv1.ApplicationConditionType]bool{appv1.ApplicationConditionDeletionError: true})
		}
		ts.AddCheckpoint("finalize_application_deletion_ms")
	}
	return processNext
}

// shouldProcessOperation reports whether an application needs to be handled by the operation queue.
// It is used to avoid enqueuing and processing application operations unnecessarily.
func (ctrl *ApplicationController) shouldProcessOperation(app *appv1.Application) bool {
	return app.Operation != nil || app.DeletionTimestamp != nil
}

func (ctrl *ApplicationController) processAppComparisonTypeQueueItem() (processNext bool) {
	key, shutdown := ctrl.appComparisonTypeRefreshQueue.Get()
	processNext = true

	defer func() {
		if r := recover(); r != nil {
			log.WithField("appkey", key).Errorf("Recovered from panic: %+v\n%s", r, debug.Stack())
		}
		ctrl.appComparisonTypeRefreshQueue.Done(key)
	}()
	if shutdown {
		processNext = false
		return processNext
	}

	if parts := strings.Split(key, "/"); len(parts) != 3 {
		log.WithField("appkey", key).Warn("Unexpected key format in appComparisonTypeRefreshTypeQueue. Key should consist of namespace/name/comparisonType")
	} else {
		compareWith, err := strconv.Atoi(parts[2])
		if err != nil {
			log.WithField("appkey", key).WithError(err).Warn("Unable to parse comparison type")
			return processNext
		}
		ctrl.requestAppRefresh(ctrl.toAppQualifiedName(parts[1], parts[0]), CompareWith(compareWith).Pointer(), nil)
	}
	return processNext
}

func (ctrl *ApplicationController) processProjectQueueItem(ctx context.Context) (processNext bool) {
	key, shutdown := ctrl.projectRefreshQueue.Get()
	processNext = true

	defer func() {
		if r := recover(); r != nil {
			log.WithField("key", key).Errorf("Recovered from panic: %+v\n%s", r, debug.Stack())
		}
		ctrl.projectRefreshQueue.Done(key)
	}()
	if shutdown {
		processNext = false
		return processNext
	}
	obj, exists, err := ctrl.projInformer.GetIndexer().GetByKey(key)
	if err != nil {
		log.WithField("key", key).WithError(err).Error("Failed to get project from informer index")
		return processNext
	}
	if !exists {
		// This happens after appproj was deleted, but the work queue still had an entry for it.
		return processNext
	}
	origProj, ok := obj.(*appv1.AppProject)
	if !ok {
		log.WithField("key", key).Warnf("Key in index is not an appproject")
		return processNext
	}

	if origProj.DeletionTimestamp != nil && origProj.HasFinalizer() {
		if err := ctrl.finalizeProjectDeletion(ctx, origProj.DeepCopy()); err != nil {
			log.WithError(err).Warn("Failed to finalize project deletion")
			// A fixed delay rather than AddRateLimited: the controller's default rate limiter has no
			// per-item backoff (WORKQUEUE_FAILURE_COOLDOWN is 0), so AddRateLimited would retry within a
			// millisecond and the single project worker would spin against an unreachable API server.
			ctrl.projectRefreshQueue.AddAfter(key, projectFinalizeRetryDelay)
			return processNext
		}
	}
	ctrl.projectRefreshQueue.Forget(key)
	return processNext
}

func (ctrl *ApplicationController) finalizeProjectDeletion(ctx context.Context, proj *appv1.AppProject) error {
	apps, err := ctrl.appLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("error listing applications: %w", err)
	}
	var cached []*appv1.Application
	for _, app := range apps {
		if ctrl.appReferencesProject(app, proj) {
			cached = append(cached, app)
		}
	}
	if len(cached) == 0 {
		return ctrl.removeProjectFinalizer(ctx, proj)
	}
	// A cached Application can outlive the real one (see writeBackToInformer), so confirm the references
	// against the API server before refusing to release the finalizer.
	lookupCtx, cancel := context.WithTimeout(ctx, liveAppLookupTimeout)
	defer cancel()
	live, err := ctrl.firstLiveApp(lookupCtx, proj, cached)
	if err != nil {
		// Fail closed: the finalizer stays and the caller requeues.
		return fmt.Errorf("cannot confirm the %d applications referencing project %q: %w", len(cached), proj.Name, err)
	}
	if live == nil {
		log.Warnf("Removing project '%s' finalizer: none of its %d cached references exist on the API server", proj.Name, len(cached))
		return ctrl.removeProjectFinalizer(ctx, proj)
	}
	log.Infof("Cannot remove project '%s' finalizer as it is still referenced by application %s", proj.Name, live.QualifiedName())
	return nil
}

// liveAppLookupTimeout bounds firstLiveApp, which runs on the single project worker. It does not cover the
// finalizer patch that may follow, which runs on the worker's own context.
const liveAppLookupTimeout = 30 * time.Second

// projectFinalizeRetryDelay is how long processProjectQueueItem waits before retrying a project whose
// finalization failed. The project informer's resync re-drives the project independently of this.
const projectFinalizeRetryDelay = 10 * time.Second

// firstLiveApp returns the first of apps that still exists on the API server and still references proj, or
// nil when none do. Per-Application Gets rather than a list: the first candidate usually answers. A Get
// without a ResourceVersion is a quorum read, so it cannot be served by the watch cache holding the very
// copies being checked. NotFound copies are evicted; any other error is returned, so an unreachable API
// server is never read as "gone".
func (ctrl *ApplicationController) firstLiveApp(ctx context.Context, proj *appv1.AppProject, apps []*appv1.Application) (*appv1.Application, error) {
	for _, app := range apps {
		live, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(ctx, app.Name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			ctrl.evictDeletedApp(app)
		case err != nil:
			return nil, fmt.Errorf("error getting application %q: %w", app.QualifiedName(), err)
		case ctrl.appReferencesProject(live, proj):
			return live, nil
		}
	}
	return nil, nil
}

// appReferencesProject reports whether app references proj and is permitted to do so.
func (ctrl *ApplicationController) appReferencesProject(app *appv1.Application, proj *appv1.AppProject) bool {
	return app.Spec.GetProject() == proj.Name && ctrl.isAppNamespaceAllowed(app) && proj.IsAppNamespacePermitted(app, ctrl.namespace)
}

// evictDeletedApp drops an Application the API server reported NotFound from the informer store and cluster
// sharding. Nothing else prunes such a copy (see writeBackToInformer): it would be reconciled on every
// resync and counted as a project reference until the next relist.
//
// The UID check guards a same-name replacement but cannot guarantee it: Get and Delete are separate store
// operations and Delete matches by key, so a replacement inserted in that window is evicted too and returns
// only on relist.
func (ctrl *ApplicationController) evictDeletedApp(app *appv1.Application) {
	obj, exists, err := ctrl.appInformer.GetStore().Get(app)
	if err != nil || !exists {
		return
	}
	if cached, ok := obj.(*appv1.Application); !ok || cached.UID != app.UID {
		return
	}
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	if err := ctrl.appInformer.GetStore().Delete(app); err != nil {
		logCtx.WithError(err).Warn("Failed to evict deleted application from informer store")
		return
	}
	ctrl.clusterSharding.DeleteApp(app)
	logCtx.Info("Evicted application from informer store: it no longer exists on the API server")
}

func (ctrl *ApplicationController) removeProjectFinalizer(ctx context.Context, proj *appv1.AppProject) error {
	proj.RemoveFinalizer()
	var patch []byte
	patch, _ = json.Marshal(map[string]any{
		"metadata": map[string]any{
			"finalizers": proj.Finalizers,
		},
	})
	_, err := ctrl.applicationClientset.ArgoprojV1alpha1().AppProjects(ctrl.namespace).Patch(ctx, proj.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// shouldBeDeleted returns whether a given resource obj should be deleted on cascade delete of application app
func (ctrl *ApplicationController) shouldBeDeleted(app *appv1.Application, obj *unstructured.Unstructured) bool {
	deleteOption := resourceutil.GetAnnotationOptionValue(obj, synccommon.AnnotationSyncOptions, synccommon.SyncOptionDelete)
	if deleteOption == nil && app.Spec.SyncPolicy != nil {
		deleteOption = app.Spec.SyncPolicy.SyncOptions.GetOptionValue(synccommon.SyncOptionDelete)
	}

	return !kube.IsCRD(obj) && !isSelfReferencedApp(app, kube.GetObjectRef(obj)) &&
		(deleteOption == nil || *deleteOption != synccommon.SyncValueFalse) &&
		!resourceutil.HasAnnotationOption(obj, helm.ResourcePolicyAnnotation, helm.ResourcePolicyKeep)
}

func (ctrl *ApplicationController) getPermittedAppLiveObjects(destCluster *appv1.Cluster, app *appv1.Application, proj *appv1.AppProject, projectClusters func(project string) ([]*appv1.Cluster, error)) (map[kube.ResourceKey]*unstructured.Unstructured, error) {
	objsMap, err := ctrl.stateCache.GetManagedLiveObjs(destCluster, app, []*unstructured.Unstructured{})
	if err != nil {
		return nil, err
	}
	// Don't delete live resources which are not permitted in the app project
	for k, v := range objsMap {
		permitted, err := proj.IsLiveResourcePermitted(v, destCluster, projectClusters)
		if err != nil {
			return nil, err
		}

		if !permitted {
			delete(objsMap, k)
		}
	}
	return objsMap, nil
}

func (ctrl *ApplicationController) finalizeApplicationDeletion(ctx context.Context, app *appv1.Application, projectClusters func(project string) ([]*appv1.Cluster, error)) (retErr error) {
	ctx, span := tracer.Start(ctx, "controller.finalizeApplicationDeletion")
	setAppTraceAttrs(span, app)
	defer func() { traceutil.EndSpan(span, retErr) }()
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	// Get refreshed application info, since informer app copy might be stale
	cachedApp := app
	app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(ctx, app.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			ctrl.evictDeletedApp(cachedApp)
		} else {
			logCtx.WithError(err).Error("Unable to get refreshed application info prior deleting resources")
		}
		return nil
	}
	proj, err := ctrl.getAppProj(app)
	if err != nil {
		return err
	}

	// Get destination cluster
	destCluster, err := argo.GetDestinationCluster(ctx, app.Spec.Destination, ctrl.db)
	if err != nil {
		logCtx.WithError(err).Warn("Unable to get destination cluster")
		app.UnSetCascadedDeletion()
		app.UnSetPostDeleteFinalizerAll()
		app.UnSetPreDeleteFinalizerAll()
		if err := ctrl.updateFinalizers(app); err != nil {
			return err
		}
		logCtx.Infof("Resource entries removed from undefined cluster")
		return nil
	}

	clusterRESTConfig, err := destCluster.RESTConfig()
	if err != nil {
		return err
	}
	config := metrics.AddMetricsTransportWrapper(ctrl.metricsServer, app, clusterRESTConfig)

	// Apply impersonation config if necessary
	if err := ctrl.applyImpersonationConfig(config, proj, app, destCluster); err != nil {
		return fmt.Errorf("cannot apply impersonation: %w", err)
	}

	// Handle PreDelete hooks - run them before any deletion occurs
	if app.HasPreDeleteFinalizer() {
		objsMap, err := ctrl.getPermittedAppLiveObjects(destCluster, app, proj, projectClusters)
		if err != nil {
			return fmt.Errorf("error getting permitted app live objects: %w", err)
		}

		done, err := ctrl.executePreDeleteHooks(ctx, app, proj, destCluster, objsMap, config, logCtx)
		if err != nil {
			return fmt.Errorf("error executing pre-delete hooks: %w", err)
		}
		if !done {
			// PreDelete hooks are still running - wait for them to complete
			return nil
		}
		// PreDelete hooks are done - remove the finalizer so we can continue with deletion
		app.UnSetPreDeleteFinalizer()
		if err := ctrl.updateFinalizers(app); err != nil {
			return fmt.Errorf("error updating pre-delete finalizers: %w", err)
		}
	}

	if app.CascadedDeletion() {
		deletionApproved := app.IsDeletionConfirmed(app.DeletionTimestamp.Time)
		logCtx.Infof("Deleting resources")
		// ApplicationDestination points to a valid cluster, so we may clean up the live objects
		objs := make([]*unstructured.Unstructured, 0)
		objsMap, err := ctrl.getPermittedAppLiveObjects(destCluster, app, proj, projectClusters)
		if err != nil {
			return err
		}

		for k := range objsMap {
			// Wait for objects pending deletion to complete before proceeding with next sync wave
			if objsMap[k].GetDeletionTimestamp() != nil {
				logCtx.Infof("%d objects remaining for deletion", len(objsMap))
				return nil
			}

			if ctrl.shouldBeDeleted(app, objsMap[k]) {
				objs = append(objs, objsMap[k])
				if res, ok := app.Status.FindResource(k); ok && res.RequiresDeletionConfirmation && !deletionApproved {
					logCtx.Infof("Resource %v requires manual confirmation to delete", k)
					return nil
				}
			}
		}

		filteredObjs := FilterObjectsForDeletion(objs)

		propagationPolicy := metav1.DeletePropagationForeground
		if app.GetPropagationPolicy() == appv1.BackgroundPropagationPolicyFinalizer {
			propagationPolicy = metav1.DeletePropagationBackground
		}
		logCtx.Infof("Deleting application's resources with %s propagation policy", propagationPolicy)

		err = kube.RunAllAsync(len(filteredObjs), func(i int) error {
			obj := filteredObjs[i]
			return ctrl.kubectl.DeleteResource(ctx, config, obj.GroupVersionKind(), obj.GetName(), obj.GetNamespace(), metav1.DeleteOptions{PropagationPolicy: &propagationPolicy})
		})
		if err != nil {
			return err
		}

		objsMap, err = ctrl.getPermittedAppLiveObjects(destCluster, app, proj, projectClusters)
		if err != nil {
			return err
		}

		for k, obj := range objsMap {
			if !ctrl.shouldBeDeleted(app, obj) {
				delete(objsMap, k)
			}
		}
		if len(objsMap) > 0 {
			logCtx.Infof("%d objects remaining for deletion", len(objsMap))
			return nil
		}
		logCtx.Infof("Successfully deleted %d resources", len(objs))
		app.UnSetCascadedDeletion()
		return ctrl.updateFinalizers(app)
	}

	if app.HasPostDeleteFinalizer() {
		objsMap, err := ctrl.getPermittedAppLiveObjects(destCluster, app, proj, projectClusters)
		if err != nil {
			return err
		}

		done, err := ctrl.executePostDeleteHooks(ctx, app, proj, destCluster, objsMap, config, logCtx)
		if err != nil {
			return err
		}
		if !done {
			return nil
		}
		app.UnSetPostDeleteFinalizer()
		return ctrl.updateFinalizers(app)
	}

	if app.HasPreDeleteFinalizer("cleanup") {
		objsMap, err := ctrl.getPermittedAppLiveObjects(destCluster, app, proj, projectClusters)
		if err != nil {
			return fmt.Errorf("error getting permitted app live objects for pre-delete cleanup: %w", err)
		}

		done, err := ctrl.cleanupPreDeleteHooks(ctx, objsMap, config, logCtx)
		if err != nil {
			return fmt.Errorf("error cleaning up pre-delete hooks: %w", err)
		}
		if !done {
			return nil
		}
		app.UnSetPreDeleteFinalizer("cleanup")
		return ctrl.updateFinalizers(app)
	}

	if app.HasPostDeleteFinalizer("cleanup") {
		objsMap, err := ctrl.getPermittedAppLiveObjects(destCluster, app, proj, projectClusters)
		if err != nil {
			return err
		}

		done, err := ctrl.cleanupPostDeleteHooks(ctx, objsMap, config, logCtx)
		if err != nil {
			return err
		}
		if !done {
			return nil
		}
		app.UnSetPostDeleteFinalizer("cleanup")
		return ctrl.updateFinalizers(app)
	}

	if !app.CascadedDeletion() && !app.HasPostDeleteFinalizer() && !app.HasPreDeleteFinalizer() {
		if err := ctrl.cache.SetAppManagedResources(app.InstanceName(ctrl.namespace), nil); err != nil {
			return err
		}

		if err := ctrl.cache.SetAppResourcesTree(app.InstanceName(ctrl.namespace), nil); err != nil {
			return err
		}
		ctrl.projectRefreshQueue.Add(fmt.Sprintf("%s/%s", ctrl.namespace, app.Spec.GetProject()))
	}

	return nil
}

func (ctrl *ApplicationController) updateFinalizers(app *appv1.Application) error {
	_, err := ctrl.getAppProj(app)
	if err != nil {
		return fmt.Errorf("error getting project: %w", err)
	}

	var patch []byte
	patch, _ = json.Marshal(map[string]any{
		"metadata": map[string]any{
			"finalizers": app.Finalizers,
		},
	})

	_, err = ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Patch(context.Background(), app.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func (ctrl *ApplicationController) setAppCondition(app *appv1.Application, condition appv1.ApplicationCondition) {
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	// do nothing if app already has same condition
	for _, c := range app.Status.Conditions {
		if c.Message == condition.Message && c.Type == condition.Type {
			return
		}
	}

	app.Status.SetConditions([]appv1.ApplicationCondition{condition}, map[appv1.ApplicationConditionType]bool{condition.Type: true})

	var patch []byte
	patch, err := json.Marshal(map[string]any{
		"status": map[string]any{
			"conditions": app.Status.Conditions,
		},
	})
	if err == nil {
		_, err = ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Patch(context.Background(), app.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	}
	if err != nil {
		logCtx.WithError(err).Error("Unable to set application condition")
	}
}

func (ctrl *ApplicationController) processRequestedAppOperation(app *appv1.Application) {
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	// processAppOperationQueueItem is a workqueue entry point with no inbound request
	// context, so context.Background() roots this operation's context tree.
	ctx := context.Background()
	ctx, span := tracer.Start(ctx, "controller.Operation")
	setAppTraceAttrs(span, app)
	var state *appv1.OperationState
	// requeuedForRetry marks the retry-backoff early return, where no sync work is
	// performed this cycle and the app is only rescheduled for a future retry.
	requeuedForRetry := false
	// Registered first so it runs last: after the panic-recovery and timing defers below have
	// finalized state. The operation reports failure via state.Phase (not a return value), so map
	// a terminal failed phase onto the span status; panics are handled by the recovery defer.
	defer func() {
		if state != nil && state.Phase.Failed() {
			span.SetStatus(otel_codes.Error, state.Message)
		}
		span.End()
	}()
	defer func() {
		// Recover from any unexpected panics and automatically set the status to be failed
		if r := recover(); r != nil {
			logCtx.Errorf("Recovered from panic: %+v\n%s", r, debug.Stack())
			span.SetStatus(otel_codes.Error, fmt.Sprintf("%v", r))
			state.Phase = synccommon.OperationError
			if rerr, ok := r.(error); ok {
				span.RecordError(rerr)
				state.Message = rerr.Error()
			} else {
				state.Message = fmt.Sprintf("%v", r)
			}
			ctrl.setOperationState(ctx, app, state)
		}
	}()
	ts := stats.NewTimingStats()
	defer func() {
		for k, v := range ts.Timings() {
			logCtx = logCtx.WithField(k, v.Milliseconds())
		}
		logCtx = logCtx.WithField("time_ms", time.Since(ts.StartTime).Milliseconds())
		if state != nil {
			logCtx = logCtx.WithField("phase", state.Phase)
			logCtx = logCtx.WithField("retryCount", state.RetryCount)
			logCtx = logCtx.WithField("startedAt", state.StartedAt.Unix())
			if state.FinishedAt != nil {
				logCtx = logCtx.WithField("finishedAt", state.FinishedAt.Unix())
			}
			// Always publish `revisions` as an array so the field type is stable.
			revisions := []string{}
			if state.SyncResult != nil {
				if len(state.SyncResult.Revisions) > 0 {
					revisions = state.SyncResult.Revisions
				} else if state.SyncResult.Revision != "" {
					revisions = []string{state.SyncResult.Revision}
				}
			}
			logCtx = logCtx.WithField("revisions", revisions)
		}
		if requeuedForRetry {
			logCtx.Debug("Finished processing requested app operation")
		} else {
			logCtx.Info("Finished processing requested app operation")
		}
	}()

	requeueAfter := appOperationMaxRequeueInterval
	defer func() {
		// Re-enqueue the app onto the operation queue to keep polling the in-progress sync.
		// Cap the delay by the remaining sync timeout so a timeout is enforced promptly.
		if ctrl.syncTimeout > 0 && state != nil && state.Phase != synccommon.OperationTerminating {
			if remaining := time.Until(state.StartedAt.Add(ctrl.syncTimeout)); remaining < requeueAfter {
				requeueAfter = remaining
			}
		}
		ctrl.appOperationQueue.AddAfter(ctrl.toAppKey(app.QualifiedName()), requeueAfter)
	}()

	terminatingCause := ""
	if isOperationInProgress(app) {
		state = app.Status.OperationState.DeepCopy()
		switch {
		case state.Phase == synccommon.OperationTerminating:
			logCtx.Infof("Resuming in-progress operation. phase: %s, message: %s", state.Phase, state.Message)
			// state.Message may just be a leftover sync message: the Terminate UI/API action
			// only sets Phase to Terminating, it does not update Message. Only use it as the
			// terminating cause when it matches the size-limit fallback message from setOperationState.
			if isSizeLimitTerminationCause(state.Message) {
				terminatingCause = state.Message
			}
		case ctrl.syncTimeout != time.Duration(0) && time.Now().After(state.StartedAt.Add(ctrl.syncTimeout)):
			state.Phase = synccommon.OperationTerminating
			state.Message = "operation is terminating due to timeout"
			terminatingCause = "controller sync timeout"
			ctrl.setOperationState(ctx, app, state)
			logCtx.Infof("Terminating in-progress operation due to timeout. Started at: %v, timeout: %v", state.StartedAt, ctrl.syncTimeout)
		case state.Phase == synccommon.OperationRunning && state.FinishedAt != nil:
			// Failed operation with retry strategy might be in-progress and has completion time
			retryAt, err := app.Status.OperationState.Operation.Retry.NextRetryAt(state.FinishedAt.Time, state.RetryCount)
			if err != nil {
				state.Phase = synccommon.OperationError
				state.Message = err.Error()
				ctrl.setOperationState(ctx, app, state)
				return
			}
			retryAfter := time.Until(retryAt)

			if retryAfter > 0 {
				logCtx.Infof("Skipping retrying in-progress operation. Attempting again at: %s", retryAt.Format(time.RFC3339))
				requeueAfter = retryAfter
				requeuedForRetry = true
				return
			}

			// Remove the desired revisions if the sync failed and we are retrying. The latest revision from the source will be used.
			extraMsg := ""
			if state.Operation.Retry.Refresh {
				extraMsg += " with latest revisions"
				state.Operation.Sync.Revision = ""
				state.Operation.Sync.Revisions = nil
			}

			// Get rid of sync results and null out previous operation completion time
			// This will start the retry attempt
			state.Message = fmt.Sprintf("Retrying operation%s. Attempt #%d", extraMsg, state.RetryCount)
			state.FinishedAt = nil
			state.SyncResult = nil
			ctrl.setOperationStateIfPhase(ctx, app, state, synccommon.OperationRunning)
			logCtx.Infof("Retrying operation%s. Attempt #%d", extraMsg, state.RetryCount)
		default:
			logCtx.Infof("Resuming in-progress operation. phase: %s, message: %s", state.Phase, state.Message)
		}
	} else {
		state = NewOperationState(*app.Operation)
		var expectedPhase synccommon.OperationPhase
		if app.Status.OperationState != nil {
			expectedPhase = app.Status.OperationState.Phase
		}
		ctrl.setOperationStateIfPhase(ctx, app, state, expectedPhase)
		logCtx.Infof("Initialized new operation: %v", *app.Operation)
	}
	ts.AddCheckpoint("initial_operation_stage_ms")

	terminating := state.Phase == synccommon.OperationTerminating

	project, err := ctrl.getAppProj(app)
	if err == nil {
		// Start or resume the sync
		ctrl.appStateManager.SyncAppState(ctx, app, project, state)
	} else {
		state.Phase = synccommon.OperationError
		state.Message = fmt.Sprintf("Failed to load application project: %v", err)
	}
	ts.AddCheckpoint("sync_app_state_ms")

	switch state.Phase {
	case synccommon.OperationFailed, synccommon.OperationError:
		if !terminating && (state.RetryCount < state.Operation.Retry.Limit || state.Operation.Retry.Limit < 0) {
			now := metav1.Now()
			if retryAt, err := state.Operation.Retry.NextRetryAt(now.Time, state.RetryCount); err != nil {
				state.Phase = synccommon.OperationError
				state.Message = fmt.Sprintf("%s (failed to retry: %v)", state.Message, err)
			} else {
				// Set FinishedAt explicitly on a Running phase. This is a unique condition that will allow this
				// function to perform a retry the next time the operation is processed.
				state.Phase = synccommon.OperationRunning
				state.FinishedAt = &now
				state.RetryCount++
				state.Message = fmt.Sprintf("%s. Retrying attempt #%d at %s.", state.Message, state.RetryCount, retryAt.UTC().Format(time.RFC3339))
			}
		} else {
			if terminating && terminatingCause != "" {
				state.Message = fmt.Sprintf("%s, triggered by %s", state.Message, terminatingCause)
			}
			if state.RetryCount > 0 {
				state.Message = fmt.Sprintf("%s (retried %d times).", state.Message, state.RetryCount)
			}
		}
	}

	var expectedPhase synccommon.OperationPhase
	if state.Phase == synccommon.OperationRunning {
		// It's possible for an app to be terminated while we were operating on it. We do not want
		// to clobber the Terminated state with Running, so the patch only applies while the stored
		// phase is still Running. If it was terminated, the patch is rejected and the retry writes
		// Terminating instead. We will then get requeued to the workqueue, but next time the
		// SyncAppState will operate in a Terminating phase, allowing the worker to perform cleanup
		// (e.g. delete jobs, workflows, etc...)
		expectedPhase = synccommon.OperationRunning
	}

	ctrl.setOperationStateIfPhase(ctx, app, state, expectedPhase)
	ts.AddCheckpoint("final_set_operation_state_ms")
	if state.Phase.Completed() && (app.Operation.Sync != nil && !app.Operation.Sync.DryRun) {
		// if we just completed an operation, force a refresh so that UI will report up-to-date
		// sync/health information
		if _, err := cache.MetaNamespaceKeyFunc(app); err == nil {
			var compareWith CompareWith
			if state.Operation.InitiatedBy.Automated {
				// Do not force revision resolution on automated operations because
				// this would cause excessive Ls-Remote requests on monorepo commits
				compareWith = CompareWithLatest
			} else {
				// Force app refresh with using most recent resolved revision after sync,
				// so UI won't show a just synced application being out of sync if it was
				// synced after commit but before app. refresh (see #18153)
				compareWith = CompareWithLatestForceResolve
			}
			ctrl.requestAppRefresh(app.QualifiedName(), compareWith.Pointer(), nil)
		} else {
			logCtx.WithError(err).Warn("Fails to requeue application")
		}
	}
	ts.AddCheckpoint("request_app_refresh_ms")
}

func keepTerminating(freshApp *appv1.Application, state *appv1.OperationState) synccommon.OperationPhase {
	if freshApp.Status.OperationState == nil {
		return ""
	}
	if freshApp.Status.OperationState.Phase == synccommon.OperationTerminating {
		state.Phase = synccommon.OperationTerminating
		state.Message = "operation is terminating"
		state.FinishedAt = nil
	}
	return freshApp.Status.OperationState.Phase
}

func operationStatePatch(state *appv1.OperationState, expectedPhase synccommon.OperationPhase) ([]byte, error) {
	var patchOps []map[string]any
	if expectedPhase != "" {
		patchOps = append(patchOps, map[string]any{"op": "test", "path": "/status/operationState/phase", "value": expectedPhase})
	}
	// Replace the whole operationState since we re-evaluated the whole object
	patchOps = append(patchOps, map[string]any{"op": "add", "path": "/status/operationState", "value": state})
	if state.Phase.Completed() {
		// If operation is completed, clear the operation field to indicate no operation is in progress.
		patchOps = append(patchOps, map[string]any{"op": "add", "path": "/operation", "value": nil})
	}
	return json.Marshal(patchOps)
}

func (ctrl *ApplicationController) setOperationState(ctx context.Context, app *appv1.Application, state *appv1.OperationState) {
	ctrl.setOperationStateIfPhase(ctx, app, state, "")
}

func (ctrl *ApplicationController) setOperationStateIfPhase(ctx context.Context, app *appv1.Application, state *appv1.OperationState, expectedPhase synccommon.OperationPhase) {
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	if state.Phase == "" {
		// expose any bugs where we neglect to set phase
		panic("no phase was set")
	}
	if state.Phase.Completed() {
		now := metav1.Now()
		state.FinishedAt = &now
	}
	clearOperation := state.Phase.Completed() && app.Operation != nil
	if reflect.DeepEqual(app.Status.OperationState, state) && !clearOperation {
		logCtx.Infof("No operation updates necessary to '%s'. Skipping patch", app.QualifiedName())
		return
	}
	patchJSON, err := operationStatePatch(state, expectedPhase)
	if err != nil {
		logCtx.WithError(err).Error("error marshaling json")
		return
	}

	var marshalErr error
	var nonRetryableError error
	kube.RetryUntilSucceed(ctx, updateOperationStateTimeout, "Update application operation state", logutils.NewLogrusLogger(logutils.NewWithCurrentConfig()), func() error {
		_, err := ctrl.PatchAppWithWriteBack(ctx, app.Name, app.Namespace, types.JSONPatchType, patchJSON, metav1.PatchOptions{})
		if err != nil {
			// Stop retrying updating deleted application
			if apierrors.IsNotFound(err) {
				ctrl.evictDeletedApp(app)
				return nil
			}

			if isOperationStatePayloadTooLargeError(err) {
				nonRetryableError = err
				return nil
			}
			if expectedPhase != "" && apierrors.IsInvalid(err) {
				if freshApp, getErr := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(ctx, app.Name, metav1.GetOptions{}); getErr == nil {
					expectedPhase = keepTerminating(freshApp, state)
					if patchJSON, marshalErr = operationStatePatch(state, expectedPhase); marshalErr != nil {
						return nil
					}
				}
			}
			// kube.RetryUntilSucceed logs failed attempts at "debug" level, but we want to know if this fails. Log a
			// warning.
			logCtx.WithError(err).Warn("error patching application with operation state")
			return fmt.Errorf("error patching application with operation state: %w", err)
		}
		return nil
	})
	if marshalErr != nil {
		logCtx.WithError(marshalErr).Error("error marshaling json")
		return
	}

	// persistedState is the operation state actually written to the server. On the happy path
	// that's the state we were asked to persist; on the fallback path it's a different, shrunken
	// state (e.g. Terminating, or a minimal Error) and may be nil if nothing could be persisted.
	persistedState := state
	if nonRetryableError != nil {
		persistedState = ctrl.persistOperationStateFallback(app, state, nonRetryableError, logCtx)
		if persistedState == nil {
			return
		}
	}

	logCtx.Infof("updated '%s' operation (phase: %s)", app.QualifiedName(), persistedState.Phase)

	// Record completion telemetry against the state that was actually persisted (whose phase may
	// differ from the attempted state's, e.g. Succeeded -> Terminating or Running -> Error).
	if persistedState.Phase.Completed() {
		ctrl.recordOperationCompletion(ctx, app, logCtx, persistedState)
	}
}

// persistOperationStateFallback handles the case where the primary operation-state patch could
// not be persisted (e.g. the payload exceeds the Kubernetes resource size limit). It persists a
// shrunken fallback state, routing an oversized operation through Terminating before giving up,
// and finally a minimal terminal state if even the fallback is too large. It returns the state
// that was actually persisted (so the caller can record completion telemetry against it), or nil
// if nothing could be persisted.
func (ctrl *ApplicationController) persistOperationStateFallback(app *appv1.Application, state *appv1.OperationState, nonRetryableError error, logCtx *log.Entry) *appv1.OperationState {
	// Base the fallback on the state we tried to persist, not the old
	// app.Status.OperationState, so fields set in this reconcile (Operation, FinishedAt)
	// are not lost.
	fallbackStatus := state.DeepCopy()
	fallbackStatus.Phase = synccommon.OperationError
	fallbackStatus.Message = nonRetryableError.Error()

	// alreadyTerminating is true once we've already asked the operation to terminate
	// (below) and are back here because even the terminated state was too large to
	// persist. In that case we give up and finalize as an error instead of terminating
	// again, which would otherwise loop forever.
	alreadyTerminating := app.Status.OperationState != nil && app.Status.OperationState.Phase == synccommon.OperationTerminating

	if isOperationStatePayloadTooLargeError(nonRetryableError) {
		sizeLimitMessage := operationStateSizeLimitMessagePrefix + " and could not be persisted. Reduce the number of managed resources, set ApplyOutOfSyncOnly=true, lower spec.revisionHistoryLimit, or split the Application. error: " + nonRetryableError.Error()

		if !alreadyTerminating {
			// Request termination instead of jumping straight to an error state, so the next
			// reconcile drives the operation through the normal Terminating path (same as the
			// "Terminate" UI/API action) and cleans up any in-flight hooks before we give up.
			logCtx.WithError(nonRetryableError).Warn("Application operation status exceeds the Kubernetes resource size limit; requesting operation termination")
			fallbackStatus.Phase = synccommon.OperationTerminating
		} else {
			logCtx.WithError(nonRetryableError).Warn("Application operation status still exceeds the Kubernetes resource size limit after termination; falling back to operation error")
			fallbackStatus.Phase = synccommon.OperationError
		}
		fallbackStatus.Message = sizeLimitMessage

		// Shrink the fallback patch so it doesn't hit the same size limit, but keep the hook
		// results. When we route through Terminating (above), the next reconcile seeds the
		// sync context's initial state from SyncResult.Resources (see SyncAppState ->
		// WithInitialState). Terminate only cleans up hooks it can see as running/completed
		// there, so dropping hook results would make termination a silent no-op. Hook results
		// are few; the bulk that overflows the limit is the non-hook resource results, so drop
		// only those.
		if fallbackStatus.SyncResult != nil {
			var hookResults []*appv1.ResourceResult
			for _, res := range fallbackStatus.SyncResult.Resources {
				if res != nil && res.HookType != "" {
					hookResults = append(hookResults, res)
				}
			}
			fallbackStatus.SyncResult.Resources = hookResults
		}
	}

	if fallbackStatus.Phase.Completed() && fallbackStatus.FinishedAt == nil {
		now := metav1.Now()
		fallbackStatus.FinishedAt = &now
	}

	// Replace the whole operationState (same as the primary patch above) instead of
	// merging into it. A merge patch built from fallbackStatus would omit fields cleared
	// by `omitempty` (e.g. a nil SyncResult.Resources, zero RetryCount, empty Operation.Sync
	// fields) and, under RFC 7396 merge semantics, leave stale values from the previous
	// operation on the server. A JSON Patch replace guarantees omitted fields cannot persist.
	fallbackPatchOps := []map[string]any{
		{"op": "add", "path": "/status/operationState", "value": fallbackStatus},
	}
	if fallbackStatus.Phase.Completed() {
		// Mirrors the completed-phase handling above: once the operation has reached a
		// terminal phase, clear the requested operation so the controller doesn't
		// immediately re-attempt the same sync and hit the same size failure again.
		fallbackPatchOps = append(fallbackPatchOps, map[string]any{"op": "add", "path": "/operation", "value": nil})
	}

	fallbackPatchJSON, err := json.Marshal(fallbackPatchOps)
	if err != nil {
		logCtx.WithError(err).Error("Error marshaling fallback patch")
		return nil
	}

	if _, fbErr := ctrl.PatchAppWithWriteBack(context.Background(), app.Name, app.Namespace, types.JSONPatchType, fallbackPatchJSON, metav1.PatchOptions{}); fbErr != nil {
		if !isOperationStatePayloadTooLargeError(fbErr) {
			logCtx.WithError(fbErr).Error("Error persisting fallback status with error condition")
			return nil
		}
		// The fallback itself is still too large (e.g. the attempted operation carries large
		// local manifests). Give up preserving any of the attempted operation and persist the
		// smallest possible terminal state so the requested operation is cleared and the
		// controller stops looping.
		logCtx.WithError(fbErr).Warn("Fallback operation status still exceeds the Kubernetes resource size limit; persisting minimal terminal state")
		minimalFinishedAt := fallbackStatus.FinishedAt
		if minimalFinishedAt == nil {
			now := metav1.Now()
			minimalFinishedAt = &now
		}
		minimalStatus := &appv1.OperationState{
			Phase:      synccommon.OperationError,
			Message:    operationStateSizeLimitMessagePrefix + " and could not be persisted, even after dropping sync results. error: " + fbErr.Error(),
			StartedAt:  fallbackStatus.StartedAt,
			FinishedAt: minimalFinishedAt,
		}
		// Replace the whole operationState with the minimal struct (same as the primary and
		// regular fallback patches) instead of merging into it. A merge patch built from
		// minimalStatus would omit `omitempty` fields (syncResult, retryCount, operation) and,
		// under RFC 7396 merge semantics, leave the stale large values already on the server
		// untouched - defeating the point of this minimal patch. A JSON Patch replace drops them.
		minimalPatchOps := []map[string]any{
			{"op": "add", "path": "/status/operationState", "value": minimalStatus},
			{"op": "add", "path": "/operation", "value": nil},
		}
		minimalPatchJSON, mErr := json.Marshal(minimalPatchOps)
		if mErr != nil {
			logCtx.WithError(mErr).Error("Error marshaling minimal fallback patch")
			return nil
		}
		if _, mfbErr := ctrl.PatchAppWithWriteBack(context.Background(), app.Name, app.Namespace, types.JSONPatchType, minimalPatchJSON, metav1.PatchOptions{}); mfbErr != nil {
			logCtx.WithError(mfbErr).Error("Error persisting minimal fallback status")
			return nil
		}
		return minimalStatus
	}
	return fallbackStatus
}

// recordOperationCompletion emits the completion event and sync/duration metrics for a
// finalized operation state. It is called from the normal completion path and from the
// too-large-request fallback path once that path reaches a terminal phase.
func (ctrl *ApplicationController) recordOperationCompletion(ctx context.Context, app *appv1.Application, logCtx *log.Entry, state *appv1.OperationState) {
	eventInfo := argo.EventInfo{Reason: argo.EventReasonOperationCompleted}
	var messages []string
	if state.Operation.Sync != nil && len(state.Operation.Sync.Resources) > 0 {
		messages = []string{"Partial sync operation"}
	} else {
		messages = []string{"Sync operation"}
	}
	if state.SyncResult != nil {
		revision := state.SyncResult.Revision
		// Multi-source apps only populate Revisions. Join without spaces so the
		// revision stays a single token, matching the manual sync event.
		if len(state.SyncResult.Revisions) > 0 {
			revision = strings.Join(state.SyncResult.Revisions, ",")
		}
		messages = append(messages, "to", revision)
	}
	if state.Phase.Successful() {
		eventInfo.Type = corev1.EventTypeNormal
		messages = append(messages, "succeeded")
	} else {
		eventInfo.Type = corev1.EventTypeWarning
		messages = append(messages, "failed:", state.Message)
	}
	ctrl.logAppEvent(ctx, app, eventInfo, strings.Join(messages, " "))

	destCluster, err := argo.GetDestinationCluster(ctx, app.Spec.Destination, ctrl.db)
	if err != nil {
		logCtx.WithError(err).Warn("Unable to get destination cluster, setting dest_server label to empty string in sync metric")
	}
	destServer := ""
	if destCluster != nil {
		destServer = destCluster.Server
	}
	ctrl.metricsServer.IncSync(app, destServer, state)
	ctrl.metricsServer.IncAppSyncDuration(app, destServer, state)
}

// operationStateSizeLimitMessagePrefix marks the fallback message set when an operation is
// forced into Terminating because its state exceeds the Kubernetes resource size limit. It
// lets processRequestedAppOperation tell this known cause apart from a leftover message
// (e.g. the last sync status), which the Terminate UI/API action does not overwrite.
const operationStateSizeLimitMessagePrefix = "Operation state patch exceeds the Kubernetes resource size limit"

// isSizeLimitTerminationCause reports whether message is the fallback message set when an
// operation moved to Terminating because its state exceeded the Kubernetes resource size
// limit. Only this cause should be surfaced as "triggered by"; other preserved messages are
// not termination reasons.
func isSizeLimitTerminationCause(message string) bool {
	return strings.HasPrefix(message, operationStateSizeLimitMessagePrefix)
}

// isOperationStatePayloadTooLargeError returns true when the patch was rejected because the
// payload exceeds the allowed size. This covers two paths:
//   - HTTP 413 from the kube-apiserver (StatusReasonRequestEntityTooLarge)
//   - gRPC ResourceExhausted from etcd, forwarded as a 500 whose message contains the gRPC
//     error string (e.g. "rpc error: code = ResourceExhausted desc = trying to send message
//     larger than max"). status.FromError won't decode it because the error was already
//     unwrapped through the REST layer, so we fall back to string matching.
//   - etcdserver: request is too large
func isOperationStatePayloadTooLargeError(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsRequestEntityTooLargeError(err) {
		return true
	}

	if strings.Contains(err.Error(), "etcdserver: request is too large") {
		return true
	}

	if strings.Contains(err.Error(), "rpc error: code = ResourceExhausted desc = trying to send message larger than max") {
		return true
	}

	return false
}

// writeBackToInformer writes a just recently updated App back into the informer cache, so the controller
// does not operate on a stale app and repeat work.
//
// The store is shared with the reflector, so an unconditional Update resurrects an Application whose
// DELETED event the reflector already processed, and nothing prunes that copy. Skipping the write when the
// Application is gone narrows the window but cannot close it: Get and Update are separate store operations.
// So any path that learns an Application is NotFound must evictDeletedApp, and a store hit is not proof of
// existence.
func (ctrl *ApplicationController) writeBackToInformer(app *appv1.Application) {
	logCtx := log.WithFields(applog.GetAppLogFields(app)).WithField("informer-writeBack", true)
	obj, exists, err := ctrl.appInformer.GetStore().Get(app)
	if err != nil {
		logCtx.WithError(err).Error("failed to read informer store")
		return
	}
	if !exists {
		logCtx.Info("Skipping informer write-back: application no longer in informer store")
		return
	}
	cached, ok := obj.(*appv1.Application)
	if ok && cached.UID != app.UID {
		logCtx.Info("Skipping informer write-back: application was replaced under the same name")
		return
	}
	if ok {
		if cmp, err := resourceversion.CompareResourceVersion(cached.ResourceVersion, app.ResourceVersion); err == nil && cmp > 0 {
			logCtx.Info("Skipping informer write-back: informer store already has a newer version")
			return
		}
	}
	if err := ctrl.appInformer.GetStore().Update(app); err != nil {
		logCtx.WithError(err).Error("failed to update informer store")
		return
	}
}

// PatchAppWithWriteBack patches an application and writes it back to the informer cache
func (ctrl *ApplicationController) PatchAppWithWriteBack(ctx context.Context, name, ns string, pt types.PatchType, data []byte, opts metav1.PatchOptions, subresources ...string) (result *appv1.Application, err error) {
	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(ns).Patch(ctx, name, pt, data, opts, subresources...)
	if err != nil {
		return patchedApp, err
	}
	ctrl.writeBackToInformer(patchedApp)
	return patchedApp, err
}

func (ctrl *ApplicationController) processAppRefreshQueueItem() (processNext bool) {
	patchDuration := time.Duration(0) // time spent in doing patch/update calls
	setOpDuration := time.Duration(0) // time spent in doing Operation patch calls in autosync
	appKey, shutdown := ctrl.appRefreshQueue.Get()
	if shutdown {
		processNext = false
		return processNext
	}
	processNext = true
	defer func() {
		if r := recover(); r != nil {
			log.WithField("appkey", appKey).Errorf("Recovered from panic: %+v\n%s", r, debug.Stack())
		}
		ctrl.appRefreshQueue.Done(appKey)
	}()
	obj, exists, err := ctrl.appInformer.GetIndexer().GetByKey(appKey)
	if err != nil {
		log.WithField("appkey", appKey).WithError(err).Error("Failed to get application from informer index")
		return processNext
	}
	if !exists {
		// This happens after app was deleted, but the work queue still had an entry for it.
		return processNext
	}
	origApp, ok := obj.(*appv1.Application)
	if !ok {
		log.WithField("appkey", appKey).Warn("Key in index is not an application")
		return processNext
	}
	// needRefreshAppStatus only reads the application, so the informer's copy answers it and the
	// queue items that need no refresh never pay for a copy.
	needRefresh, refreshType, comparisonLevel := ctrl.needRefreshAppStatus(origApp, ctrl.statusRefreshTimeout, ctrl.statusHardRefreshTimeout)

	if !needRefresh {
		return processNext
	}
	origApp = origApp.DeepCopy()
	app := origApp.DeepCopy()
	logCtx := log.WithFields(applog.GetAppLogFields(app)).WithFields(log.Fields{
		"comparison-level": comparisonLevel,
		"dest-server":      origApp.Spec.Destination.Server,
		"dest-name":        origApp.Spec.Destination.Name,
		"dest-namespace":   origApp.Spec.Destination.Namespace,
	})

	// processAppRefreshQueueItem is a workqueue entry point with no inbound request
	// context, so context.Background() roots this reconciliation's context tree.
	ctx := context.Background()
	ctx, span := tracer.Start(ctx, "controller.Refresh")
	setAppTraceAttrs(span, origApp)
	defer span.End()

	startTime := time.Now()
	ts := stats.NewTimingStats()
	var destCluster *appv1.Cluster
	defer func() {
		reconcileDuration := time.Since(startTime)

		// We may or may not get to the point in the code where destCluster is set. Populate the dest_server label on a
		// best-effort basis.
		destServer := ""
		if destCluster != nil {
			destServer = destCluster.Server
		}
		ctrl.metricsServer.IncReconcile(origApp, destServer, reconcileDuration)
		for k, v := range ts.Timings() {
			logCtx = logCtx.WithField(k, v.Milliseconds())
		}
		logCtx.WithFields(log.Fields{
			"time_ms":  reconcileDuration.Milliseconds(),
			"patch_ms": patchDuration.Milliseconds(),
			"setop_ms": setOpDuration.Milliseconds(),
		}).Info("Reconciliation completed")
	}()

	if comparisonLevel == ComparisonWithNothing {
		// If the destination cluster is invalid, fallback to the normal reconciliation flow
		if destCluster, err = argo.GetDestinationCluster(ctx, app.Spec.Destination, ctrl.db); err == nil {
			managedResources := make([]*appv1.ResourceDiff, 0)
			if err := ctrl.cache.GetAppManagedResources(app.InstanceName(ctrl.namespace), &managedResources); err == nil {
				var tree *appv1.ApplicationTree
				if tree, err = ctrl.getResourceTree(destCluster, app, managedResources); err == nil {
					app.Status.Summary = tree.GetSummary(app)
					if err := ctrl.cache.SetAppResourcesTree(app.InstanceName(ctrl.namespace), tree); err != nil {
						logCtx.WithError(err).Error("Failed to cache resources tree")
						return processNext
					}
				}

				patchDuration = ctrl.persistReconciliationStatus(ctx, origApp, &app.Status)
				return processNext
			}
			logCtx.Warnf("Failed to get cached managed resources for tree reconciliation, fall back to full reconciliation")
		}
	}
	ts.AddCheckpoint("comparison_with_nothing_ms")

	project, hasErrors := ctrl.refreshAppConditions(ctx, app)
	ts.AddCheckpoint("refresh_app_conditions_ms")
	now := metav1.Now()
	if hasErrors {
		app.Status.Sync.Status = appv1.SyncStatusCodeUnknown
		app.Status.Health.Status = health.HealthStatusUnknown
		app.Status.Health.Message = ""
		patchDuration = ctrl.persistReconciliationStatus(ctx, origApp, &app.Status)

		if err := ctrl.cache.SetAppResourcesTree(app.InstanceName(ctrl.namespace), &appv1.ApplicationTree{}); err != nil {
			logCtx.WithError(err).Warn("failed to set app resource tree")
		}
		if err := ctrl.cache.SetAppManagedResources(app.InstanceName(ctrl.namespace), nil); err != nil {
			logCtx.WithError(err).Warn("failed to set app managed resources tree")
		}
		ts.AddCheckpoint("process_refresh_app_conditions_errors_ms")
		return processNext
	}

	destCluster, err = argo.GetDestinationCluster(ctx, app.Spec.Destination, ctrl.db)
	if err != nil {
		logCtx.WithError(err).Error("Failed to get destination cluster")
		// exit the reconciliation. ctrl.refreshAppConditions should have caught the error
		return processNext
	}

	var localManifests []string
	if opState := app.Status.OperationState; opState != nil && opState.Operation.Sync != nil {
		localManifests = opState.Operation.Sync.Manifests
	}

	revisions := make([]string, 0)
	sources := make([]appv1.ApplicationSource, 0)

	hasMultipleSources := app.Spec.HasMultipleSources()

	// If we have multiple sources, we use all the sources under `sources` field and ignore source under `source` field.
	// else we use the source under the source field.
	if hasMultipleSources {
		for _, source := range app.Spec.Sources {
			// We do not perform any filtering of duplicate sources.
			// Argo CD will apply and update the resources generated from the sources automatically
			// based on the order in which manifests were generated
			sources = append(sources, source)
			revisions = append(revisions, source.TargetRevision)
		}
		if comparisonLevel == CompareWithRecent {
			revisions = app.Status.Sync.Revisions
		}
	} else {
		revision := app.Spec.GetSource().TargetRevision
		if comparisonLevel == CompareWithRecent {
			revision = app.Status.Sync.Revision
		}
		revisions = append(revisions, revision)
		sources = append(sources, app.Spec.GetSource())
	}

	// useDiffCache judges expiry on reconciledAt, which the heartbeat lets lag;
	// CompareAppState writes conditions into app.Status, so swap rather than copy.
	persistedReconciledAt := app.Status.ReconciledAt
	app.Status.ReconciledAt = ctrl.statusWithEffectiveReconciledAt(app).ReconciledAt
	compareResult, err := ctrl.appStateManager.CompareAppState(ctx, app, project, revisions, sources, refreshType == appv1.RefreshTypeHard, comparisonLevel == CompareWithLatestForceResolve, localManifests, hasMultipleSources)
	app.Status.ReconciledAt = persistedReconciledAt

	ts.AddCheckpoint("compare_app_state_ms")

	if stderrors.Is(err, ErrCompareStateRepo) {
		logCtx.WithError(err).Warn("Ignoring temporary failed attempt to compare app state against repo")
		return processNext // short circuit if git error is encountered
	}

	for k, v := range compareResult.timings {
		logCtx = logCtx.WithField(k, v.Milliseconds())
	}

	ctrl.normalizeApplication(app)
	ts.AddCheckpoint("normalize_application_ms")

	tree, err := ctrl.setAppManagedResources(ctx, destCluster, app, compareResult)
	ts.AddCheckpoint("set_app_managed_resources_ms")
	if err != nil {
		logCtx.WithError(err).Error("Failed to cache app resources")
	} else {
		app.Status.Summary = tree.GetSummary(app)
	}

	// Set before autoSync, which compares it with the last sync's start to tell whether the target was resolved after it.
	if app.Status.ReconciledAt == nil || comparisonLevel >= CompareWithLatest {
		ctrl.noteReconciled(app.QualifiedName(), now.Time)
		app.Status.ReconciledAt = &now
	}

	canSync, _ := project.Spec.SyncWindows.Matches(app).CanSync(false, nil)
	if canSync {
		autoSyncCond, opDuration := ctrl.autoSync(ctx, app, compareResult.syncStatus, compareResult.resources, compareResult.revisionsMayHaveChanges)
		setOpDuration = opDuration
		autoSyncConditions := []appv1.ApplicationCondition{}
		if autoSyncCond != nil {
			autoSyncConditions = append(autoSyncConditions, *autoSyncCond)
		}
		// autoSync owns both condition types: whichever it did not return this round is cleared.
		app.Status.SetConditions(autoSyncConditions, map[appv1.ApplicationConditionType]bool{
			appv1.ApplicationConditionSyncError:             true,
			appv1.ApplicationConditionAutoSyncPausedWarning: true,
		})
	} else {
		logCtx.Info("Sync prevented by sync window")
	}
	ts.AddCheckpoint("auto_sync_ms")

	app.Status.Sync = *compareResult.syncStatus
	app.Status.Health.Status = compareResult.healthStatus
	app.Status.Health.Message = compareResult.healthMessage
	app.Status.Resources = compareResult.resources
	sort.Slice(app.Status.Resources, func(i, j int) bool {
		return resourceStatusKey(app.Status.Resources[i]) < resourceStatusKey(app.Status.Resources[j])
	})
	app.Status.SourceType = compareResult.appSourceType
	app.Status.SourceTypes = compareResult.appSourceTypes
	app.Status.ControllerNamespace = ctrl.namespace
	ts.AddCheckpoint("app_status_update_ms")
	// Update finalizers BEFORE persisting status to avoid race condition where app shows "Synced"
	// but doesn't have finalizers yet, which would allow deletion without running pre-delete hooks
	if (compareResult.hasPreDeleteHooks != app.HasPreDeleteFinalizer() ||
		compareResult.hasPreDeleteHooks != app.HasPreDeleteFinalizer("cleanup")) &&
		app.GetDeletionTimestamp() == nil {
		if compareResult.hasPreDeleteHooks {
			app.SetPreDeleteFinalizer()
			app.SetPreDeleteFinalizer("cleanup")
		} else {
			app.UnSetPreDeleteFinalizer()
			app.UnSetPreDeleteFinalizer("cleanup")
		}

		if err := ctrl.updateFinalizers(app); err != nil {
			logCtx.Errorf("Failed to update pre-delete finalizers: %v", err)
		}
	}
	if (compareResult.hasPostDeleteHooks != app.HasPostDeleteFinalizer() ||
		compareResult.hasPostDeleteHooks != app.HasPostDeleteFinalizer("cleanup")) &&
		app.GetDeletionTimestamp() == nil {
		if compareResult.hasPostDeleteHooks {
			app.SetPostDeleteFinalizer()
			app.SetPostDeleteFinalizer("cleanup")
		} else {
			app.UnSetPostDeleteFinalizer()
			app.UnSetPostDeleteFinalizer("cleanup")
		}

		if err := ctrl.updateFinalizers(app); err != nil {
			logCtx.WithError(err).Error("Failed to update post-delete finalizers")
		}
	}
	ts.AddCheckpoint("process_finalizers_ms")
	patchDuration = ctrl.persistReconciliationStatus(ctx, origApp, &app.Status)
	// This is a partly a duplicate of patch_ms, but more descriptive and allows to have measurement for the next step.
	ts.AddCheckpoint("persist_app_status_ms")
	return processNext
}

func (ctrl *ApplicationController) processAppHydrateQueueItem() (processNext bool) {
	appKey, shutdown := ctrl.appHydrateQueue.Get()
	if shutdown {
		processNext = false
		return processNext
	}
	processNext = true
	defer func() {
		if r := recover(); r != nil {
			log.WithField("appkey", appKey).Errorf("Recovered from panic: %+v\n%s", r, debug.Stack())
		}
		ctrl.appHydrateQueue.Done(appKey)
	}()
	obj, exists, err := ctrl.appInformer.GetIndexer().GetByKey(appKey)
	if err != nil {
		log.WithField("appkey", appKey).WithError(err).Error("Failed to get application from informer index")
		return processNext
	}
	if !exists {
		// This happens after app was deleted, but the work queue still had an entry for it.
		return processNext
	}
	origApp, ok := obj.(*appv1.Application)
	if !ok {
		log.WithField("appkey", appKey).Warn("Key in index is not an application")
		return processNext
	}

	ctrl.hydrator.ProcessAppHydrateQueueItem(origApp)

	log.WithFields(applog.GetAppLogFields(origApp)).Debug("Successfully processed app hydrate queue item")
	return processNext
}

func (ctrl *ApplicationController) processHydrationQueueItem() (processNext bool) {
	hydrationKey, shutdown := ctrl.hydrationQueue.Get()
	if shutdown {
		processNext = false
		return processNext
	}
	processNext = true

	logCtx := log.WithFields(log.Fields{
		"sourceRepoURL":        hydrationKey.SourceRepoURL,
		"sourceTargetRevision": hydrationKey.SourceTargetRevision,
		"destinationRepoURL":   hydrationKey.DestinationRepoURL,
		"destinationBranch":    hydrationKey.DestinationBranch,
	})

	defer func() {
		if r := recover(); r != nil {
			logCtx.Errorf("Recovered from panic: %+v\n%s", r, debug.Stack())
		}
		ctrl.hydrationQueue.Done(hydrationKey)
	}()

	logCtx.Debug("Processing hydration queue item")

	ctrl.hydrator.ProcessHydrationQueueItem(hydrationKey)

	logCtx.Debug("Successfully processed hydration queue item")
	return processNext
}

func resourceStatusKey(res appv1.ResourceStatus) string {
	return res.Group + "/" + res.Kind + "/" + res.Namespace + "/" + res.Name
}

func currentSourceEqualsSyncedSource(app *appv1.Application) bool {
	if app.Spec.HasMultipleSources() {
		return app.Spec.Sources.Equals(app.Status.Sync.ComparedTo.Sources)
	}
	source := app.Spec.GetSource()
	return source.Equals(&app.Status.Sync.ComparedTo.Source)
}

// needRefreshAppStatus answers if application status needs to be refreshed.
// Returns true if application never been compared, has changed or comparison result has expired.
// Additionally, it returns whether full refresh was requested or not.
// If full refresh is requested then target and live state should be reconciled, else only live state tree should be updated.
func (ctrl *ApplicationController) needRefreshAppStatus(app *appv1.Application, statusRefreshTimeout, statusHardRefreshTimeout time.Duration) (bool, appv1.RefreshType, CompareWith) {
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	var reason string
	compareWith := CompareWithLatest
	refreshType := appv1.RefreshTypeNormal

	effectiveStatus := ctrl.statusWithEffectiveReconciledAt(app)
	softExpired, hardExpired := comparisonExpiry(effectiveStatus, statusRefreshTimeout, statusHardRefreshTimeout)

	if requestedType, ok := app.IsRefreshRequested(); ok {
		compareWith = CompareWithLatestForceResolve
		// user requested app refresh.
		refreshType = requestedType
		reason = fmt.Sprintf("%s refresh requested", refreshType)
	} else {
		if !currentSourceEqualsSyncedSource(app) {
			reason = "spec.source differs"
			compareWith = CompareWithLatestForceResolve
			if app.Spec.HasMultipleSources() {
				reason = "at least one of the spec.sources differs"
			}
		} else if hardExpired || softExpired {
			// The commented line below mysteriously crashes if app.Status.ReconciledAt is nil
			// reason = fmt.Sprintf("comparison expired. reconciledAt: %v, expiry: %v", app.Status.ReconciledAt, statusRefreshTimeout)
			// TODO: find existing Golang bug or create a new one
			// Report what the decision was made against, plus the value in the CR
			// when the heartbeat has let the two drift apart.
			reconciledAtStr := "never"
			if effectiveStatus.ReconciledAt != nil {
				reconciledAtStr = effectiveStatus.ReconciledAt.String()
			}
			if !app.Status.ReconciledAt.Equal(effectiveStatus.ReconciledAt) {
				persistedStr := "never"
				if app.Status.ReconciledAt != nil {
					persistedStr = app.Status.ReconciledAt.String()
				}
				reconciledAtStr = fmt.Sprintf("%s (persisted: %s)", reconciledAtStr, persistedStr)
			}
			reason = fmt.Sprintf("comparison expired, requesting refresh. reconciledAt: %v, expiry: %v", reconciledAtStr, statusRefreshTimeout)
			if hardExpired {
				reason = fmt.Sprintf("comparison expired, requesting hard refresh. reconciledAt: %v, expiry: %v", reconciledAtStr, statusHardRefreshTimeout)
				refreshType = appv1.RefreshTypeHard
			}
		} else if app.Spec.Destination != app.Status.Sync.ComparedTo.Destination {
			reason = "spec.destination differs"
		} else if app.HasChangedManagedNamespaceMetadata() {
			reason = "spec.syncPolicy.managedNamespaceMetadata differs"
		} else if !app.Spec.IgnoreDifferences.Equals(app.Status.Sync.ComparedTo.IgnoreDifferences) {
			reason = "spec.ignoreDifferences differs"
		} else if requested, level := ctrl.isRefreshRequested(app.QualifiedName()); requested {
			compareWith = level
			reason = "controller refresh requested"
		}
	}

	if reason != "" {
		logCtx.Infof("Refreshing app status (%s), level (%d)", reason, compareWith)
		return true, refreshType, compareWith
	}
	return false, refreshType, compareWith
}

// noteReconciled records in memory that the named app was reconciled at t. No-op
// while the heartbeat is disabled: nothing reads the map then.
func (ctrl *ApplicationController) noteReconciled(qualifiedName string, t time.Time) {
	if ctrl.reconciledAtHeartbeat <= 0 {
		return
	}
	ctrl.lastReconciledAtMutex.Lock()
	defer ctrl.lastReconciledAtMutex.Unlock()
	ctrl.lastReconciledAt[qualifiedName] = t
}

// forgetReconciled drops an app's in-memory reconcile time, bounding the map.
func (ctrl *ApplicationController) forgetReconciled(qualifiedName string) {
	if ctrl.reconciledAtHeartbeat <= 0 {
		return
	}
	ctrl.lastReconciledAtMutex.Lock()
	defer ctrl.lastReconciledAtMutex.Unlock()
	delete(ctrl.lastReconciledAt, qualifiedName)
}

// statusWithEffectiveReconciledAt returns a copy of the app's status whose
// ReconciledAt is the latter of the persisted and in-memory values: expiry must be
// judged on what the controller did, not on what it last wrote down.
func (ctrl *ApplicationController) statusWithEffectiveReconciledAt(app *appv1.Application) appv1.ApplicationStatus {
	status := app.Status
	if ctrl.reconciledAtHeartbeat <= 0 {
		// Nothing can lag, and overriding here would hide a failed status write from
		// the expiry check that would otherwise retry it.
		return status
	}
	ctrl.lastReconciledAtMutex.RLock()
	inMemory, ok := ctrl.lastReconciledAt[app.QualifiedName()]
	ctrl.lastReconciledAtMutex.RUnlock()
	if !ok {
		// After a restart or reshard the persisted value can be a heartbeat old and expire
		// the fleet at once: use the cached value, else spread over the first R.
		if status.ReconciledAt == nil {
			return status
		}
		var seed time.Time
		err := ctrl.reconciledAtCache.GetAppReconciledAt(app.InstanceName(ctrl.namespace), &seed)
		if err != nil && !stderrors.Is(err, appstatecache.ErrCacheMiss) {
			log.WithError(err).Warnf("Failed to read cached reconciledAt for %s", app.QualifiedName())
		}
		firstPass := ctrl.statusRefreshTimeout > 0 && time.Since(ctrl.startedAt) < ctrl.statusRefreshTimeout
		if firstPass && (err != nil || seed.Before(ctrl.startedAt.Add(-ctrl.statusRefreshTimeout))) {
			seed = ctrl.startedAt.Add(-time.Duration(rand.Int63n(int64(ctrl.statusRefreshTimeout))))
		} else if err != nil {
			seed = status.ReconciledAt.Time
		}
		// Recorded even on a miss, so the cache is asked once; capped against clock skew.
		if now := time.Now(); seed.After(now) {
			seed = now
		}
		ctrl.lastReconciledAtMutex.Lock()
		if existing, found := ctrl.lastReconciledAt[app.QualifiedName()]; found {
			seed = existing
		} else {
			ctrl.lastReconciledAt[app.QualifiedName()] = seed
		}
		ctrl.lastReconciledAtMutex.Unlock()
		inMemory = seed
	}
	if status.ReconciledAt == nil || status.ReconciledAt.Time.Before(inMemory) {
		effective := metav1.NewTime(inMemory)
		status.ReconciledAt = &effective
	}
	return status
}

// shouldPersistReconciledAt reports whether status.reconciledAt should be written
// on this pass: always with the heartbeat disabled, otherwise only when unset,
// staler than the heartbeat, or still trailing the last operation's finishedAt.
// `argocd app wait`, notifications and progressive sync all read
// reconciledAt > finishedAt as "the post-sync reconcile ran".
func (ctrl *ApplicationController) shouldPersistReconciledAt(status appv1.ApplicationStatus, now time.Time) bool {
	persisted := status.ReconciledAt
	if ctrl.reconciledAtHeartbeat <= 0 || persisted == nil {
		return true
	}
	if opState := status.OperationState; opState != nil && opState.FinishedAt != nil && persisted.Before(opState.FinishedAt) {
		return true
	}
	return persisted.Time.Add(ctrl.reconciledAtHeartbeat).Before(now)
}

// comparisonExpiry reports whether soft/hard comparison windows have expired.
// A nil ReconciledAt means the app has never been reconciled: soft expiry always
// applies so it gets a first compare; hard expiry applies only when hard timeout is enabled.
// A timeout <= 0 disables time-based expiry only (e.g. timeout.reconciliation=0s).
func comparisonExpiry(status appv1.ApplicationStatus, statusRefreshTimeout, statusHardRefreshTimeout time.Duration) (softExpired, hardExpired bool) {
	if status.ReconciledAt == nil {
		return true, statusHardRefreshTimeout > 0
	}
	softExpired = statusRefreshTimeout > 0 && status.Expired(statusRefreshTimeout)
	hardExpired = statusHardRefreshTimeout > 0 && status.Expired(statusHardRefreshTimeout)
	return softExpired, hardExpired
}

func (ctrl *ApplicationController) refreshAppConditions(ctx context.Context, app *appv1.Application) (*appv1.AppProject, bool) {
	errorConditions := make([]appv1.ApplicationCondition, 0)
	proj, err := ctrl.getAppProj(app)
	if err != nil {
		errorConditions = append(errorConditions, ctrl.projectErrorToCondition(err, app))
	} else {
		specConditions, err := argo.ValidatePermissions(ctx, &app.Spec, proj, ctrl.db)
		if err != nil {
			errorConditions = append(errorConditions, appv1.ApplicationCondition{
				Type:    appv1.ApplicationConditionUnknownError,
				Message: err.Error(),
			})
		} else {
			errorConditions = append(errorConditions, specConditions...)
		}
	}
	app.Status.SetConditions(errorConditions, map[appv1.ApplicationConditionType]bool{
		appv1.ApplicationConditionInvalidSpecError: true,
		appv1.ApplicationConditionUnknownError:     true,
	})
	return proj, len(errorConditions) > 0
}

// normalizeApplication normalizes an application.spec and additionally persists updates if it changed
func (ctrl *ApplicationController) normalizeApplication(app *appv1.Application) {
	// NormalizeApplicationSpec returns a modified copy, so the original spec is left as it was.
	origSpec := app.Spec
	app.Spec = *argo.NormalizeApplicationSpec(&app.Spec)
	logCtx := log.WithFields(applog.GetAppLogFields(app))

	// Only the spec can differ, so the patch is built from the spec alone rather than from the
	// whole application. status.resources and status.history would otherwise be marshaled twice
	// on every refresh.
	patch, modified, err := diff.CreateTwoWayMergePatch(
		appv1.Application{Spec: origSpec},
		appv1.Application{Spec: app.Spec},
		appv1.Application{})

	if err != nil {
		logCtx.WithError(err).Error("error constructing app spec patch")
	} else if modified {
		_, err := ctrl.PatchAppWithWriteBack(context.Background(), app.Name, app.Namespace, types.MergePatchType, patch, metav1.PatchOptions{})
		if err != nil {
			logCtx.WithError(err).Error("Error persisting normalized application spec")
		} else {
			logCtx.Infof("Normalized app spec: %s", string(patch))
		}
	}
}

func createMergePatch(orig, newV any) ([]byte, bool, error) {
	origBytes, err := json.Marshal(orig)
	if err != nil {
		return nil, false, err
	}
	newBytes, err := json.Marshal(newV)
	if err != nil {
		return nil, false, err
	}
	if bytes.Equal(origBytes, newBytes) {
		return []byte("{}"), false, nil
	}
	patch, err := jsonpatch.CreateMergePatch(origBytes, newBytes)
	if err != nil {
		return nil, false, err
	}
	return patch, string(patch) != "{}", nil
}

// persistReconciliationStatus persists updates to application status and consumes the refresh and refresh-timestamp annotations.
func (ctrl *ApplicationController) persistReconciliationStatus(ctx context.Context, orig *appv1.Application, newStatus *appv1.ApplicationStatus) time.Duration {
	duration := ctrl.persistAppStatus(ctx, orig, newStatus)
	return duration + ctrl.handleRefreshAnnotation(ctx, orig, appv1.AnnotationKeyRefresh, appv1.AnnotationKeyRefreshTimestamp)
}

// Conditionally removes given refresh annotation (for application refresh or hydration)
// and its accompanying timestamp annotation. If there are no such annotations it does nothing.
//
// The annotations are left in place if the timestamp annotation value has changed in k8s.
//
// It builds a single JSONPatch request to remove the annotations, which contains
// a "test" operation to ensure that timestamp value matches before deleting.
//
// In most cases the annotations are not modified and are successfully removed.
//
// If patch operation fails, it tests whether it was because of the timestamp change:
// If so, both annotations remain so an additional refresh/hydration operation will be performed.
// Otherwise it re-reads the actual application manifest state and retries the operation
// according to the updated manifest (in case one of the annotations was deleted externally).
//
// It returns duration of all external patch request that were performed.
func (ctrl *ApplicationController) handleRefreshAnnotation(ctx context.Context, orig *appv1.Application, annotation, timestampAnnotation string) (patchDuration time.Duration) {
	// spanErr records a failed patch operation on the span so a trace doesn't look successful when
	// the patch below failed. These are Kubernetes API errors, not repo URLs, so
	// recording the message via EndSpan does not risk leaking credentials.
	var spanErr error
	// FIXME: remove check when caller function in hydrator gets tracing added
	if ctx != nil {
		// NB: leaf span only — the annotations patch below deliberately stays on context.Background() so a
		// canceled reconcile ctx never aborts a durable status write. The span just measures it.
		_, span := tracer.Start(ctx, "controller.handleRefreshAnnotations")
		setAppTraceAttrs(span, orig)
		defer func() { traceutil.EndSpan(span, spanErr) }()
	}

	logCtx := log.WithFields(applog.GetAppLogFields(orig))
	origAnnotations := orig.GetAnnotations()
	patchDuration, err := ctrl.removeRefreshAnnotationCombo(orig, annotation, timestampAnnotation)
	if err != nil {
		var status apierrors.APIStatus
		if stderrors.As(err, &status) && status.Status().Code == http.StatusUnprocessableEntity {
			// ensure that the error comes from the timestamp annotation that was modified during
			// refresh.

			origTimestamp, hasTimestamp := origAnnotations[timestampAnnotation]
			if hasTimestamp {
				// If the JSONPatch test operation fails the API server returns status code 422 -
				// Unprocessable entity, but there is no way to be 100% sure from the error only
				// that it happened because of the timestamp value mismatch in test, so we get the
				// value from the Application manifest and compare.
				// We fetch from k8s directly, because Informer might still have the old version
				newApp, getErr := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(orig.GetNamespace()).Get(context.Background(), orig.GetName(), metav1.GetOptions{})
				if getErr != nil {
					spanErr = getErr
					logCtx.Errorf("Unexpected error getting application: %v", getErr)
					return
				}
				newAnnotations := newApp.GetAnnotations()
				if newAnnotations != nil {
					newTimestamp, hasNewTimestamp := newAnnotations[timestampAnnotation]
					_, hasAnnotation := newAnnotations[annotation]
					if hasAnnotation && hasNewTimestamp && newTimestamp != origTimestamp {
						// there is refresh set and refresh timestamp changed,
						// new refresh was requested while the old one was running
						logCtx.Infof("New request arrived while processing: %s changed from %s to %s", timestampAnnotation, origTimestamp, newTimestamp)
					} else {
						// there was some other change (like deleted refresh annotation)
						// retry the operation with the updated annotations
						retryDuration, retryErr := ctrl.removeRefreshAnnotationCombo(newApp, annotation, timestampAnnotation)
						if retryErr != nil {
							spanErr = retryErr
							logCtx.Errorf("Unexpected error retrying removal of annotations %s, %s, %v", annotation, timestampAnnotation, retryErr)
						}
						patchDuration += retryDuration
					}
				}
			} else {
				// probably externally removed refresh/hydrate annotation
				logCtx.Infof("Failed to remove annotation %s (removed externally?): %v", annotation, err)
			}
		} else {
			spanErr = err
			logCtx.Errorf("Unexpected error removing annotations %s, %s, %v", annotation, timestampAnnotation, err)
		}
	}
	return
}

var rfc6901Encoder = strings.NewReplacer("/", "~1", "~", "~0")

func (ctrl *ApplicationController) removeRefreshAnnotationCombo(app *appv1.Application, annotation, timestampAnnotation string) (patchDuration time.Duration, err error) {
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	annotations := app.GetAnnotations()
	jsonPatch := []map[string]any{}
	if refreshTS, ok := annotations[timestampAnnotation]; ok {
		timestampAnnotationPath := "/metadata/annotations/" + rfc6901Encoder.Replace(timestampAnnotation)
		jsonPatch = append(jsonPatch, []map[string]any{
			{
				"op":    "test",
				"path":  timestampAnnotationPath,
				"value": refreshTS,
			},
			{
				"op":   "remove",
				"path": timestampAnnotationPath,
			},
		}...)
	}
	if _, ok := annotations[annotation]; ok {
		annotationPath := "/metadata/annotations/" + rfc6901Encoder.Replace(annotation)
		jsonPatch = append(jsonPatch, map[string]any{
			"op":   "remove",
			"path": annotationPath,
		})
	}

	if len(jsonPatch) != 0 {
		var patch []byte
		patch, err = json.Marshal(jsonPatch)
		if err != nil {
			logCtx.Errorf("Unexpected error marshaling JSON patch: %v", err)
			return
		}
		start := time.Now()
		defer func() {
			patchDuration = time.Since(start)
		}()
		logCtx.Debugf("Patching annotations: %s", string(patch))
		_, err = ctrl.PatchAppWithWriteBack(context.Background(), app.GetName(), app.GetNamespace(), types.JSONPatchType, patch, metav1.PatchOptions{})
		if err == nil {
			logCtx.Debugf("Successfully patched annotations")
		} else {
			logCtx.Debugf("Got error patching annotations: %v", err)
		}
	} else {
		logCtx.Debugf("No changes required for %s, %s annotations. Skipping patching annotations", annotation, timestampAnnotation)
	}
	return
}

// persistAppStatus persists updates to application status
// If no changes were made, it is a no-op
func (ctrl *ApplicationController) persistAppStatus(ctx context.Context, orig *appv1.Application, newStatus *appv1.ApplicationStatus) (patchDuration time.Duration) {
	// NB: leaf span only — the status patch below deliberately stays on context.Background() so a
	// canceled reconcile ctx never aborts a durable status write. The span just measures it.
	_, span := tracer.Start(ctx, "controller.persistAppStatus")
	setAppTraceAttrs(span, orig)
	// spanErr records a failed status write on the span so a trace doesn't look successful when
	// the patch below failed. These are Kubernetes API/merge-patch errors, not repo URLs, so
	// recording the message via EndSpan does not risk leaking credentials.
	var spanErr error
	defer func() { traceutil.EndSpan(span, spanErr) }()
	logCtx := log.WithFields(applog.GetAppLogFields(orig))
	if orig.Status.Sync.Status != newStatus.Sync.Status {
		message := fmt.Sprintf("Updated sync status: %s -> %s", orig.Status.Sync.Status, newStatus.Sync.Status)
		ctrl.logAppEvent(context.TODO(), orig, argo.EventInfo{Reason: argo.EventReasonResourceUpdated, Type: corev1.EventTypeNormal}, message)
	}
	if orig.Status.Health.Status != newStatus.Health.Status {
		// Update the last transition time to now. This should be the ONLY place in code where this is set, because it's
		// the only place that is reliably aware of the previous and updated health statuses.
		now := metav1.Now()
		newStatus.Health.LastTransitionTime = &now

		message := fmt.Sprintf("Updated health status: %s -> %s", orig.Status.Health.Status, newStatus.Health.Status)
		if newStatus.Health.Message != "" {
			message = fmt.Sprintf("%s (%s)", message, newStatus.Health.Message)
		}
		ctrl.logAppEvent(context.TODO(), orig, argo.EventInfo{Reason: argo.EventReasonResourceUpdated, Type: corev1.EventTypeNormal}, message)
	} else {
		// make sure the last transition time is the same and populated if the health is the same
		newStatus.Health.LastTransitionTime = orig.Status.Health.LastTransitionTime
		if newStatus.ResourceHealthSource != appv1.ResourceHealthLocationInline {
			// Preserve the existing health message if the resource health is not inline to avoid
			// updating the status. In that case, the health message is persisted and reflects
			// what caused the last health transition instead of the immediate state.
			newStatus.Health.Message = orig.Status.Health.Message
		}
	}
	reconciledAtChanged := !newStatus.ReconciledAt.Equal(orig.Status.ReconciledAt)
	defer func() {
		// Shared so restarts and reshards start from the real value; async to keep Redis off this path.
		if spanErr == nil && reconciledAtChanged && newStatus.ReconciledAt != nil && ctrl.reconciledAtHeartbeat > 0 {
			name, t := orig.InstanceName(ctrl.namespace), newStatus.ReconciledAt.Time
			go func() {
				if err := ctrl.reconciledAtCache.SetAppReconciledAt(name, &t); err != nil {
					log.WithError(err).Warnf("Failed to cache reconciledAt for %s", name)
				}
			}()
		}
	}()
	patch, modified, err := createMergePatch(
		&appv1.Application{Status: orig.Status},
		&appv1.Application{Status: *newStatus})
	if err != nil {
		spanErr = err
		logCtx.WithError(err).Error("Error constructing app status patch")
		return patchDuration
	}
	if !modified {
		logCtx.Infof("No status changes. Skipping patch")
		return patchDuration
	}
	// With the heartbeat on, a reconciledAt-only change is held back; any other
	// change carries it. A requested refresh always writes it: progressive sync
	// waits on reconciledAt passing its step transition and re-annotates until it does.
	if reconciledAtChanged && newStatus.ReconciledAt != nil && ctrl.reconciledAtHeartbeat > 0 {
		if _, requested := orig.IsRefreshRequested(); !requested && !ctrl.shouldPersistReconciledAt(orig.Status, newStatus.ReconciledAt.Time) {
			var p struct {
				Status map[string]json.RawMessage `json:"status"`
			}
			if json.Unmarshal(patch, &p) == nil && len(p.Status) == 1 && p.Status["reconciledAt"] != nil {
				logCtx.Infof("No status changes. Skipping patch")
				return patchDuration
			}
		}
	}
	// calculate time for patch call
	start := time.Now()
	defer func() {
		patchDuration = time.Since(start)
	}()
	_, err = ctrl.PatchAppWithWriteBack(context.Background(), orig.Name, orig.Namespace, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		spanErr = err
		if reconciledAtChanged {
			// Let the stale persisted reconciledAt drive expiry here so the write is retried; recorded
			// so the startup jitter or this replica's cache read can't mask it. NotFound: app is gone.
			if orig.Status.ReconciledAt != nil && !apierrors.IsNotFound(err) {
				ctrl.noteReconciled(orig.QualifiedName(), orig.Status.ReconciledAt.Time)
			} else {
				ctrl.forgetReconciled(orig.QualifiedName())
			}
		}
		if apierrors.IsRequestEntityTooLargeError(err) {
			logCtx.WithError(err).Warn("Application status exceeds the Kubernetes resource size limit; falling back to error condition only")
			fallbackStatus := orig.Status.DeepCopy()
			fallbackStatus.SetConditions([]appv1.ApplicationCondition{
				{
					Type:    appv1.ApplicationConditionUnknownError,
					Message: "Application status exceeds the Kubernetes resource size limit and could not be persisted. The displayed status may be stale. Reduce the number of managed resources, set ApplyOutOfSyncOnly=true, lower spec.revisionHistoryLimit, or split the Application.",
				},
			},
				map[appv1.ApplicationConditionType]bool{
					appv1.ApplicationConditionUnknownError: true,
				})

			fallbackPatch, modified, mpErr := createMergePatch(
				&appv1.Application{
					Status: orig.Status,
				},
				&appv1.Application{
					Status: *fallbackStatus,
				},
			)
			if mpErr != nil {
				logCtx.WithError(mpErr).Error("Error constructing fallback status patch")
				return patchDuration
			}
			if !modified {
				return patchDuration
			}
			if _, err = ctrl.PatchAppWithWriteBack(context.Background(), orig.Name, orig.Namespace, types.MergePatchType, fallbackPatch, metav1.PatchOptions{}); err != nil {
				logCtx.WithError(err).Error("Error persisting fallback status with error condition")
			}
		} else {
			logCtx.WithError(err).Warn("Error updating application")
		}
		if apierrors.IsNotFound(err) {
			ctrl.evictDeletedApp(orig)
		}
	} else {
		logCtx.Infof("Update successful")
	}
	return patchDuration
}

// autoSync will initiate a sync operation for an application configured with automated sync
func (ctrl *ApplicationController) autoSync(ctx context.Context, app *appv1.Application, syncStatus *appv1.SyncStatus, resources []appv1.ResourceStatus, shouldCompareRevisions bool) (*appv1.ApplicationCondition, time.Duration) {
	_, span := tracer.Start(ctx, "controller.autoSync")
	setAppTraceAttrs(span, app)
	defer span.End()
	logCtx := log.WithFields(applog.GetAppLogFields(app))
	ts := stats.NewTimingStats()
	defer func() {
		for k, v := range ts.Timings() {
			logCtx = logCtx.WithField(k, v.Milliseconds())
		}
		logCtx = logCtx.WithField("time_ms", time.Since(ts.StartTime).Milliseconds())
		logCtx.Debug("Finished auto sync")
	}()
	if app.Spec.SyncPolicy == nil || !app.Spec.SyncPolicy.IsAutomatedSyncEnabled() {
		return nil, 0
	}

	if app.Operation != nil {
		logCtx.Infof("Skipping auto-sync: another operation is in progress")
		return nil, 0
	}
	if app.DeletionTimestamp != nil && !app.DeletionTimestamp.IsZero() {
		logCtx.Infof("Skipping auto-sync: deletion in progress")
		return nil, 0
	}

	checkedRollback := rolledBackRecord{app.Status.RolledBackRevision, slices.Clone(app.Status.RolledBackRevisions), app.Status.AutoSyncResumeCode}
	if skip, cond := ctrl.skipRolledBackRevision(ctx, app, syncStatus, logCtx); skip {
		return cond, 0
	}

	// Only perform auto-sync if we detect OutOfSync status. This is to prevent us from attempting
	// a sync when application is already in a Synced or Unknown state
	if syncStatus.Status != appv1.SyncStatusCodeOutOfSync {
		logCtx.Infof("Skipping auto-sync: application status is %s", syncStatus.Status)
		return nil, 0
	}

	if !app.Spec.SyncPolicy.Automated.GetPrune() {
		requirePruneOnly := true
		for _, r := range resources {
			if r.Status != appv1.SyncStatusCodeSynced && !r.RequiresPruning {
				requirePruneOnly = false
				break
			}
		}
		if requirePruneOnly {
			logCtx.Infof("Skipping auto-sync: need to prune extra resources only but automated prune is disabled")
			return nil, 0
		}
	}

	source := new(app.Spec.GetSource())
	desiredRevisions := []string{syncStatus.Revision}
	if app.Spec.HasMultipleSources() {
		source = nil
		desiredRevisions = syncStatus.Revisions
	}

	op := appv1.Operation{
		Sync: &appv1.SyncOperation{
			Source:      source,
			Revision:    syncStatus.Revision,
			Prune:       app.Spec.SyncPolicy.Automated.GetPrune(),
			SyncOptions: app.Spec.SyncPolicy.SyncOptions,
			Sources:     app.Spec.Sources,
			Revisions:   syncStatus.Revisions,
		},
		InitiatedBy: appv1.OperationInitiator{Automated: true},
		Retry:       appv1.RetryStrategy{Limit: ctrl.settingsMgr.GetSyncRetryLimit()},
	}
	if app.Spec.SyncPolicy.Retry != nil {
		op.Retry = *app.Spec.SyncPolicy.Retry
	}

	// It is possible for manifests to remain OutOfSync even after a sync/kubectl apply (e.g.
	// auto-sync with pruning disabled). We need to ensure that we do not keep Syncing an
	// application in an infinite loop. To detect this, we only attempt the Sync if the revision
	// and parameter overrides are different from our most recent sync operation.
	alreadyAttempted, lastAttemptedRevisions, lastAttemptedPhase := alreadyAttemptedSync(app, desiredRevisions, shouldCompareRevisions)
	ts.AddCheckpoint("already_attempted_sync_ms")
	// Change detection compares with Status.Sync.Revision, the last compared revision, which can be a commit
	// auto-sync never synced (#27875, #21692). Before trusting its "no changes", compare with the last sync.
	// Only a revision resolved after the last sync started can be newer than it; syncing an older one rolls back.
	var checkedLastSync []string
	if alreadyAttempted && !shouldCompareRevisions && app.Status.ReconciledAt != nil && !app.Status.OperationState.StartedAt.IsZero() &&
		app.Status.ReconciledAt.After(app.Status.OperationState.StartedAt.Time) {
		checkedLastSync = lastSyncedRevisions(app)
		if ctrl.changedSinceLastSync(ctx, app, checkedLastSync, desiredRevisions, logCtx) {
			alreadyAttempted = false
		} else {
			checkedLastSync = nil
		}
		ts.AddCheckpoint("changed_since_last_sync_ms")
	}
	if alreadyAttempted {
		if !lastAttemptedPhase.Successful() {
			logCtx.Warnf("Skipping auto-sync: failed previous sync attempt to %s and will not retry for %s", lastAttemptedRevisions, desiredRevisions)
			message := fmt.Sprintf("Failed last sync attempt to %s: %s", lastAttemptedRevisions, app.Status.OperationState.Message)
			return &appv1.ApplicationCondition{Type: appv1.ApplicationConditionSyncError, Message: message}, 0
		}
		if !app.Spec.SyncPolicy.Automated.GetSelfHeal() {
			logCtx.Infof("Skipping auto-sync: most recent sync already to %s", desiredRevisions)
			return nil, 0
		}
		// Self heal will trigger a new sync operation when the desired state changes and cause the application to
		// be OutOfSync when it was previously synced Successfully. This means SelfHeal should only ever be attempted
		// when the revisions have not changed, and where the previous sync to these revision was successful
		if app.Status.OperationState != nil && app.Status.OperationState.Operation.Sync != nil {
			op.Sync.SelfHealAttemptsCount = app.Status.OperationState.Operation.Sync.SelfHealAttemptsCount
		}

		if remainingTime := ctrl.selfHealRemainingBackoff(app, int(op.Sync.SelfHealAttemptsCount)); remainingTime > 0 {
			logCtx.Infof("Skipping auto-sync: already attempted sync to %s with timeout %v (retrying in %v)", lastAttemptedRevisions, ctrl.selfHealTimeout, remainingTime)
			ctrl.requestAppRefresh(app.QualifiedName(), CompareWithLatest.Pointer(), &remainingTime)
			return nil, 0
		}

		op.Sync.SelfHealAttemptsCount++
		for _, resource := range resources {
			if resource.Status != appv1.SyncStatusCodeSynced {
				op.Sync.Resources = append(op.Sync.Resources, appv1.SyncOperationResource{
					Kind:  resource.Kind,
					Group: resource.Group,
					Name:  resource.Name,
				})
			}
		}
	}
	ts.AddCheckpoint("already_attempted_check_ms")

	if app.Spec.SyncPolicy.Automated.GetPrune() && !app.Spec.SyncPolicy.Automated.GetAllowEmpty() {
		bAllNeedPrune := true
		for _, r := range resources {
			if !r.RequiresPruning {
				bAllNeedPrune = false
			}
		}
		if bAllNeedPrune {
			message := fmt.Sprintf("Skipping sync attempt to %s: auto-sync will wipe out all resources", desiredRevisions)
			logCtx.Warn(message)
			return &appv1.ApplicationCondition{Type: appv1.ApplicationConditionSyncError, Message: message}, 0
		}
	}

	appIf := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace)
	ts.AddCheckpoint("get_applications_ms")
	start := time.Now()
	var rolledBackSkip *appv1.ApplicationCondition
	updatedApp, err := argo.SetAppOperationChecked(appIf, app.Name, &op, func(fresh *appv1.Application) error {
		// A sync that finished during this refresh may already have deployed the desired revisions.
		if checkedLastSync != nil && !slices.Equal(checkedLastSync, lastSyncedRevisions(fresh)) {
			return errLastSyncMoved
		}
		if checkedRollback.equal(fresh) {
			return nil
		}
		if skip, cond := ctrl.skipRolledBackRevision(ctx, fresh, syncStatus, logCtx); skip {
			rolledBackSkip = cond
			return errSkipRolledBackRevision
		}
		return nil
	})
	ts.AddCheckpoint("set_app_operation_ms")
	setOpTime := time.Since(start)
	if err != nil {
		if stderrors.Is(err, errLastSyncMoved) {
			logCtx.Infof("Skipping auto-sync to %s: another sync finished while the application was being refreshed", desiredRevisions)
			return nil, 0
		}
		if stderrors.Is(err, errSkipRolledBackRevision) {
			logCtx.Infof("Skipping auto-sync to %s: the application was rolled back while it was being refreshed", desiredRevisions)
			return rolledBackSkip, 0
		}
		if stderrors.Is(err, argo.ErrAnotherOperationInProgress) {
			// skipping auto-sync because another operation is in progress and was not noticed due to stale data in informer
			// it is safe to skip auto-sync because it is already running
			logCtx.WithError(err).Warnf("Failed to initiate auto-sync to %s", desiredRevisions)
			return nil, 0
		}

		logCtx.WithError(err).Errorf("Failed to initiate auto-sync to %s", desiredRevisions)
		return &appv1.ApplicationCondition{Type: appv1.ApplicationConditionSyncError, Message: err.Error()}, setOpTime
	}
	ctrl.writeBackToInformer(updatedApp)
	ts.AddCheckpoint("write_back_to_informer_ms")

	message := fmt.Sprintf("Initiated automated sync to '%s'", strings.Join(desiredRevisions, ", "))
	ctrl.logAppEvent(context.TODO(), app, argo.EventInfo{Reason: argo.EventReasonOperationStarted, Type: corev1.EventTypeNormal}, message)
	logCtx.Info(message)
	return nil, setOpTime
}

var (
	errSkipRolledBackRevision = stderrors.New("skipping auto-sync of a rolled back revision")
	errLastSyncMoved          = stderrors.New("skipping auto-sync: the last sync changed")
)

// lastSyncedRevisions returns the revisions of the last sync, aligned with the application's sources. An entry is
// empty when it cannot be a base, such as an unresolved git revision. Callers rely on alreadyAttemptedSync to have
// matched the last sync's sources.
func lastSyncedRevisions(app *appv1.Application) []string {
	sources := app.Spec.GetSources()
	lastSynced := make([]string, len(sources))
	opState := app.Status.OperationState
	if opState == nil || opState.SyncResult == nil || opState.Operation.Sync == nil || opState.Operation.Sync.DryRun {
		return lastSynced
	}
	revisions := opState.SyncResult.Revisions
	if !app.Spec.HasMultipleSources() {
		revisions = []string{opState.SyncResult.Revision}
	}
	if len(revisions) != len(sources) {
		return lastSynced
	}
	for i, source := range sources {
		if git.IsCommitSHA(revisions[i]) || revisions[i] != "" && (source.IsHelm() || source.IsOCI()) {
			lastSynced[i] = revisions[i]
		}
	}
	return lastSynced
}

// A manifest cache hit returns the revision as requested, so a short or uppercase SHA can name the commit
// that the last sync recorded as a full lowercase SHA. Helm and OCI versions only match exactly: all-digit
// chart versions also look like short SHAs.
func sameRevision(source appv1.ApplicationSource, a, b string) bool {
	if a == b {
		return true
	}
	if source.IsHelm() || source.IsOCI() || !git.IsTruncatedCommitSHA(a) || !git.IsTruncatedCommitSHA(b) {
		return false
	}
	a, b = strings.ToLower(a), strings.ToLower(b)
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// changedSinceLastSync reports whether a source moved between its last sync and the desired revision. With
// manifest-generate-paths, only a git change to the application's paths counts. Errors count as no change, which
// keeps the decision change detection already made.
func (ctrl *ApplicationController) changedSinceLastSync(ctx context.Context, app *appv1.Application, lastSynced, desired []string, logCtx *log.Entry) bool {
	sources := app.Spec.GetSources()
	if len(desired) != len(sources) {
		return false
	}
	var repoClient apiclient.RepoServerServiceClient
	for i, source := range sources {
		if lastSynced[i] == "" || source.IsRef() || sameRevision(source, lastSynced[i], desired[i]) {
			continue
		}
		// HasPathChanges diffs git commits only, so a Helm or OCI version change counts as a change.
		if app.GetAnnotation(appv1.AnnotationKeyManifestGeneratePaths) == "" || source.IsHelm() || source.IsOCI() {
			return true
		}
		if !git.IsCommitSHA(desired[i]) {
			continue
		}
		repo, err := ctrl.db.GetRepository(ctx, source.RepoURL, app.Spec.Project)
		if err != nil {
			logCtx.WithError(err).Warnf("Failed to get repo %q to compare with the last synced revision", git.SanitizeRepoURL(source.RepoURL))
			continue
		}
		if repoClient == nil {
			conn, client, err := ctrl.repoClientset.NewRepoServerClient()
			if err != nil {
				logCtx.WithError(err).Warn("Failed to connect to the repo server to compare with the last synced revision")
				return false
			}
			defer utilio.Close(conn)
			repoClient = client
		}
		res, err := repoClient.HasPathChanges(ctx, &apiclient.HasPathChangesRequest{
			Repo:          repo,
			SinceRevision: lastSynced[i],
			Revision:      desired[i],
			Paths:         path.GetSourceRefreshPaths(app, source),
		})
		if err != nil {
			logCtx.WithError(err).Warnf("Failed to compare revision %s with the last synced revision %s", desired[i], lastSynced[i])
			continue
		}
		if res.GetChanged() {
			return true
		}
	}
	return false
}

type rolledBackRecord struct {
	revision  string
	revisions []string
	code      string
}

func (r rolledBackRecord) equal(app *appv1.Application) bool {
	return r.revision == app.Status.RolledBackRevision && slices.Equal(r.revisions, app.Status.RolledBackRevisions) && r.code == app.Status.AutoSyncResumeCode
}

// skipRolledBackRevision implements rollback-aware automated sync. It reports whether automated sync has to be
// skipped, along with the condition explaining why when there is one worth surfacing. Automated sync is skipped
// while the desired revision is still the revision the application was rolled back from, and also while the
// desired revision cannot be established at all. A different desired revision that leaves the application
// OutOfSync ends the pause only when autoSyncResumed says so: for a Git source that takes a commit carrying the
// code generated by the rollback. The record and the code are then cleared in place (persisted with the rest of
// the status by the caller) and automated sync proceeds. Applications without the feature enabled never consult
// the record.
func (ctrl *ApplicationController) skipRolledBackRevision(ctx context.Context, app *appv1.Application, syncStatus *appv1.SyncStatus, logCtx *log.Entry) (bool, *appv1.ApplicationCondition) {
	if app.Status.RolledBackRevision == "" && len(app.Status.RolledBackRevisions) == 0 {
		return false, nil
	}
	rollbackAwareDefault, err := ctrl.settingsMgr.GetRollbackAwareAutoSyncEnabled()
	if err != nil {
		if !app.Spec.SyncPolicy.HasExplicitRollbackAware() {
			logCtx.WithError(err).Warn("Skipping auto-sync: cannot tell whether rollback-aware automated sync is enabled, and a rolled back revision is recorded")
			return true, nil
		}
		rollbackAwareDefault = false
	}
	if !app.Spec.SyncPolicy.IsRollbackAwareAutoSync(rollbackAwareDefault) {
		return false, nil
	}

	var rolledBack, desired []string
	if app.Spec.HasMultipleSources() {
		rolledBack, desired = app.Status.RolledBackRevisions, syncStatus.Revisions
	} else {
		rolledBack, desired = []string{app.Status.RolledBackRevision}, []string{syncStatus.Revision}
	}

	// The sync status only carries the revision the manifests were generated from when the comparison itself
	// succeeded. A comparison that failed to load the target state reports Unknown and leaves the unresolved
	// target revision of the application source in syncStatus.Revision (or no revision at all in
	// syncStatus.Revisions), which is neither a match for the rolled back revision nor evidence that the source
	// moved on. Fail closed there and keep the record: clearing it would let the next healthy reconciliation
	// deploy the rolled back revision again, and syncing an unresolved revision would resolve straight back to
	// it. The comparison error is already reported as its own condition, so do not add a misleading one here.
	if syncStatus.Status == appv1.SyncStatusCodeUnknown || len(desired) == 0 || slices.Contains(desired, "") {
		logCtx.Infof("Skipping auto-sync: cannot tell whether the application source still points at rolled back revision %s (sync status %s, desired revision %q)",
			strings.Join(rolledBack, ", "), syncStatus.Status, strings.Join(desired, ", "))
		return true, nil
	}

	paused := rollbackPauseCondition(app, rolledBack)
	if slices.Equal(rolledBack, desired) {
		// The source still points at the rolled-back revision. Pause while the application is OutOfSync, and
		// otherwise leave the record alone: a comparison that reports the rolled-back revision as Synced can
		// simply predate the rollback, and clearing on it would let the next sync deploy that revision again.
		// A deliberate sync of the rolled-back revision clears the record through persistRevisionHistory.
		if syncStatus.Status != appv1.SyncStatusCodeOutOfSync {
			return false, nil
		}
		logCtx.Info(paused.Message)
		return true, paused
	}

	if syncStatus.Status == appv1.SyncStatusCodeOutOfSync {
		resumed, err := ctrl.autoSyncResumed(ctx, app, rolledBack, desired)
		if err != nil {
			logCtx.WithError(err).Warnf("Skipping auto-sync: cannot tell whether auto-sync can resume after rolled back revision %s", strings.Join(rolledBack, ", "))
			return true, paused
		}
		if !resumed {
			logCtx.Infof("%s (desired revision is now %s)", paused.Message, strings.Join(desired, ", "))
			return true, paused
		}
	}

	logCtx.Infof("Clearing rolled back revision %s: desired revision is now %s and the application is %s", strings.Join(rolledBack, ", "), strings.Join(desired, ", "), syncStatus.Status)
	app.Status.RolledBackRevision = ""
	app.Status.RolledBackRevisions = nil
	app.Status.AutoSyncResumeCode = ""
	return false, nil
}

func (ctrl *ApplicationController) autoSyncResumed(ctx context.Context, app *appv1.Application, rolledBack, desired []string) (bool, error) {
	if app.Spec.SourceHydrator != nil {
		return ctrl.hydratedPathChanged(ctx, app, rolledBack, desired)
	}
	sources := app.Spec.GetSources()
	if !resumesWithTrailer(app) || len(sources) != len(rolledBack) || len(sources) != len(desired) {
		return true, nil
	}

	var changed []int
	for i := range sources {
		if rolledBack[i] == desired[i] {
			continue
		}
		if !sources[i].HasCommitMessages() || !git.IsCommitSHA(rolledBack[i]) || !git.IsCommitSHA(desired[i]) {
			return true, nil
		}
		changed = append(changed, i)
	}

	conn, repoClient, err := ctrl.repoClientset.NewRepoServerClient()
	if err != nil {
		return false, fmt.Errorf("failed to connect to the repo server: %w", err)
	}
	defer utilio.Close(conn)

	var errs []error
	for _, i := range changed {
		repo, err := ctrl.db.GetRepository(ctx, sources[i].RepoURL, app.Spec.Project)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to get repo %q: %w", git.SanitizeRepoURL(sources[i].RepoURL), err))
			continue
		}
		res, err := repoClient.FindCommitWithTrailer(ctx, &apiclient.FindCommitWithTrailerRequest{
			Repo:          repo,
			SinceRevision: rolledBack[i],
			Revision:      desired[i],
			Key:           appv1.AutoSyncResumeTrailerKey,
			Value:         app.Status.AutoSyncResumeCode,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to search the commits of repo %q: %w", git.SanitizeRepoURL(sources[i].RepoURL), err))
			continue
		}
		if res.GetRevision() != "" {
			return true, nil
		}
	}
	return false, stderrors.Join(errs...)
}

func (ctrl *ApplicationController) hydratedPathChanged(ctx context.Context, app *appv1.Application, rolledBack, desired []string) (bool, error) {
	if len(rolledBack) != 1 || len(desired) != 1 || !git.IsCommitSHA(rolledBack[0]) || !git.IsCommitSHA(desired[0]) {
		return true, nil
	}
	source := app.Spec.SourceHydrator.GetSyncSource()
	repo, err := ctrl.db.GetRepository(ctx, source.RepoURL, app.Spec.Project)
	if err != nil {
		return false, fmt.Errorf("failed to get repo %q: %w", git.SanitizeRepoURL(source.RepoURL), err)
	}

	conn, repoClient, err := ctrl.repoClientset.NewRepoServerClient()
	if err != nil {
		return false, fmt.Errorf("failed to connect to the repo server: %w", err)
	}
	defer utilio.Close(conn)

	res, err := repoClient.HasPathChanges(ctx, &apiclient.HasPathChangesRequest{
		Repo:          repo,
		SinceRevision: rolledBack[0],
		Revision:      desired[0],
		Paths:         []string{source.Path},
	})
	if err != nil {
		return false, fmt.Errorf("failed to compare path %q of repo %q: %w", source.Path, git.SanitizeRepoURL(source.RepoURL), err)
	}
	return res.GetChanged(), nil
}

func resumesWithTrailer(app *appv1.Application) bool {
	return app.Status.AutoSyncResumeCode != "" && app.Spec.AutoSyncResumesWithTrailer()
}

func rollbackPauseCondition(app *appv1.Application, rolledBack []string) *appv1.ApplicationCondition {
	waitingFor := "a new revision"
	if app.Spec.SourceHydrator != nil {
		waitingFor = fmt.Sprintf("a new revision that changes path %q", app.Spec.SourceHydrator.SyncSource.Path)
	} else if resumesWithTrailer(app) {
		waitingFor = fmt.Sprintf("a commit with the trailer '%s: %s'", appv1.AutoSyncResumeTrailerKey, app.Status.AutoSyncResumeCode)
	}
	return &appv1.ApplicationCondition{
		Type:    appv1.ApplicationConditionAutoSyncPausedWarning,
		Message: fmt.Sprintf("Skipping auto-sync: revision %s was rolled back; waiting for %s", strings.Join(rolledBack, ", "), waitingFor),
	}
}

// alreadyAttemptedSync returns whether the most recently synced revision(s) exactly match the given desiredRevisions
// and for the same application source. If the revision(s) have changed or the Application source configuration has been updated,
// it will return false, indicating that a new sync should be attempted.
// When newRevisionHasChanges is false, due to commits not having direct changes on the application, it will not compare the revision(s), but only the sources.
// It also returns the last synced revisions if any, and the result of that last sync operation.
func alreadyAttemptedSync(app *appv1.Application, desiredRevisions []string, newRevisionHasChanges bool) (bool, []string, synccommon.OperationPhase) {
	if app.Status.OperationState == nil {
		// The operation state may be removed when new operations are triggered
		return false, []string{}, ""
	}
	if app.Status.OperationState.SyncResult == nil {
		// If the sync has completed without result, it is very likely that an error happened
		// We don't want to resync with auto-sync indefinitely. We should have retried the configured amount of time already
		// In this case, a manual action to restore the app may be required
		log.WithFields(applog.GetAppLogFields(app)).Warn("Already attempted sync: sync does not have any results")
		return app.Status.OperationState.Phase.Completed(), []string{}, app.Status.OperationState.Phase
	}

	if newRevisionHasChanges {
		log.WithFields(applog.GetAppLogFields(app)).Infof("Already attempted sync: comparing synced revisions to %s", desiredRevisions)
		if app.Spec.HasMultipleSources() {
			if !reflect.DeepEqual(app.Status.OperationState.SyncResult.Revisions, desiredRevisions) {
				return false, app.Status.OperationState.SyncResult.Revisions, app.Status.OperationState.Phase
			}
		} else {
			if len(desiredRevisions) != 1 || app.Status.OperationState.SyncResult.Revision != desiredRevisions[0] {
				return false, []string{app.Status.OperationState.SyncResult.Revision}, app.Status.OperationState.Phase
			}
		}
	} else {
		log.WithFields(applog.GetAppLogFields(app)).Debugf("Already attempted sync: revisions %s have no changes", desiredRevisions)
	}

	log.WithFields(applog.GetAppLogFields(app)).Debug("Already attempted sync: comparing sources")
	if app.Spec.HasMultipleSources() {
		return reflect.DeepEqual(app.Spec.Sources, app.Status.OperationState.SyncResult.Sources), app.Status.OperationState.SyncResult.Revisions, app.Status.OperationState.Phase
	}
	return reflect.DeepEqual(app.Spec.GetSource(), app.Status.OperationState.SyncResult.Source), []string{app.Status.OperationState.SyncResult.Revision}, app.Status.OperationState.Phase
}

func (ctrl *ApplicationController) selfHealRemainingBackoff(app *appv1.Application, selfHealAttemptsCount int) time.Duration {
	if app.Status.OperationState == nil {
		return time.Duration(0)
	}

	var timeSinceOperation *time.Duration
	if app.Status.OperationState.FinishedAt != nil {
		timeSinceOperation = new(time.Since(app.Status.OperationState.FinishedAt.Time))
	}

	var retryAfter time.Duration
	if ctrl.selfHealBackoff == nil {
		if timeSinceOperation == nil {
			retryAfter = ctrl.selfHealTimeout
		} else {
			retryAfter = ctrl.selfHealTimeout - *timeSinceOperation
		}
	} else {
		backOff := *ctrl.selfHealBackoff
		backOff.Steps = selfHealAttemptsCount
		var delay time.Duration
		steps := backOff.Steps
		for range steps {
			delay = backOff.Step()
		}
		if timeSinceOperation == nil {
			retryAfter = delay
		} else {
			retryAfter = delay - *timeSinceOperation
		}
	}
	return retryAfter
}

// isAppNamespaceAllowed returns whether the application is allowed in the
// namespace it's residing in.
func (ctrl *ApplicationController) isAppNamespaceAllowed(app *appv1.Application) bool {
	return app.Namespace == ctrl.namespace || glob.MatchStringInList(ctrl.applicationNamespaces, app.Namespace, glob.REGEXP)
}

func (ctrl *ApplicationController) canProcessApp(obj any) bool {
	canProcess, _, _ := ctrl.canProcessAppWithDestination(obj)
	return canProcess
}

// canProcessAppWithDestination is canProcessApp plus the destination server it resolved and the
// error that stopped it resolving, so the metrics collector doesn't have to resolve it again and
// can still report the failure. Callers on the informer path drop the error, which is why nothing
// logs per Application event.
func (ctrl *ApplicationController) canProcessAppWithDestination(obj any) (bool, string, error) {
	app, ok := obj.(*appv1.Application)
	if !ok {
		return false, "", nil
	}

	// Only process given app if it exists in a watched namespace, or in the
	// control plane's namespace.
	if !ctrl.isAppNamespaceAllowed(app) {
		return false, "", nil
	}

	if annotations := app.GetAnnotations(); annotations != nil {
		if skipVal, ok := annotations[common.AnnotationKeyAppSkipReconcile]; ok {
			logCtx := log.WithFields(applog.GetAppLogFields(app))
			if skipReconcile, err := strconv.ParseBool(skipVal); err == nil {
				if skipReconcile {
					logCtx.Debugf("Skipping Application reconcile based on annotation %s", common.AnnotationKeyAppSkipReconcile)
					return false, "", nil
				}
			} else {
				logCtx.WithError(err).Debugf("Unable to determine if Application should skip reconcile based on annotation %s", common.AnnotationKeyAppSkipReconcile)
			}
		}
	}

	destServer, err := argo.GetDestinationServer(context.Background(), app.Spec.Destination, ctrl.db)
	if err != nil {
		// Destination doesn't resolve to a server: both name and server set, neither set, an
		// unknown name, or an ambiguous one. GetDestinationCluster returns this same error
		// unwrapped, so the collector logs exactly what it always did.
		return ctrl.clusterSharding.IsManagedCluster(nil), "", err
	}
	if managed, known := ctrl.clusterSharding.IsManagedClusterByServer(destServer); known {
		return managed, destServer, nil
	}
	// Nothing in the sharding cache for this server, either there is no cluster secret or the cache
	// hasn't caught up with a new one. Fall back to the full lookup.
	destCluster, err := argo.GetDestinationCluster(context.Background(), app.Spec.Destination, ctrl.db)
	if err != nil {
		return ctrl.clusterSharding.IsManagedCluster(nil), "", err
	}
	return ctrl.clusterSharding.IsManagedCluster(destCluster), destCluster.Server, nil
}

func (ctrl *ApplicationController) newApplicationInformerAndLister() (cache.SharedIndexInformer, applisters.ApplicationLister) {
	watchNamespace := ctrl.namespace
	// If we have at least one additional namespace configured, we need to
	// watch on them all.
	if len(ctrl.applicationNamespaces) > 0 {
		watchNamespace = ""
	}
	refreshTimeout := ctrl.statusRefreshTimeout
	if ctrl.statusHardRefreshTimeout.Seconds() != 0 && (ctrl.statusHardRefreshTimeout < ctrl.statusRefreshTimeout) {
		refreshTimeout = ctrl.statusHardRefreshTimeout
	}
	informer := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (apiruntime.Object, error) {
				// We are only interested in apps that exist in namespaces the
				// user wants to be enabled.
				appList, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(watchNamespace).List(ctx, options)
				if err != nil {
					return nil, err
				}
				newItems := []appv1.Application{}
				for _, app := range appList.Items {
					if ctrl.isAppNamespaceAllowed(&app) {
						newItems = append(newItems, app)
					}
				}
				appList.Items = newItems
				return appList, nil
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return ctrl.applicationClientset.ArgoprojV1alpha1().Applications(watchNamespace).Watch(ctx, options)
			},
		},
		&appv1.Application{},
		refreshTimeout,
		cache.Indexers{
			cache.NamespaceIndex:       cache.MetaNamespaceIndexFunc,
			statecache.ManagedCRDIndex: statecache.ManagedCRDIndexFunc,
			hydrationDestinationIndex:  ctrl.hydrationDestinationIndexFunc,
			orphanedIndex: func(obj any) (i []string, e error) {
				app, ok := obj.(*appv1.Application)
				if !ok {
					return nil, nil
				}

				if !ctrl.isAppNamespaceAllowed(app) {
					return nil, nil
				}

				if !ctrl.projInformer.HasSynced() {
					return nil, nil
				}

				proj, err := ctrl.getAppProj(app)
				if err != nil {
					return nil, nil
				}
				if proj.Spec.OrphanedResources != nil {
					return []string{app.Spec.Destination.Namespace}, nil
				}
				return nil, nil
			},
		},
	)
	lister := applisters.NewApplicationLister(informer.GetIndexer())
	_, err := informer.AddEventHandler(ctrl.applicationEventHandlerFuncs())
	if err != nil {
		return nil, nil
	}
	return informer, lister
}

// appProjectEventHandlerFuncs returns the informer event handlers for AppProject
// objects. Adds and updates are rate-limited onto the project refresh queue, while
// deletes are enqueued immediately; in all cases the project cache is invalidated.
// DeleteFunc unwraps cache.DeletedFinalStateUnknown tombstones, and objects that do
// not implement metav1.Object are skipped for cache invalidation.
func (ctrl *ApplicationController) appProjectEventHandlerFuncs() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if key, err := cache.MetaNamespaceKeyFunc(obj); err == nil {
				ctrl.projectRefreshQueue.AddRateLimited(key)
				if projMeta, ok := obj.(metav1.Object); ok {
					ctrl.InvalidateProjectsCache(projMeta.GetName())
				}
			}
		},
		UpdateFunc: func(_, new any) {
			if key, err := cache.MetaNamespaceKeyFunc(new); err == nil {
				ctrl.projectRefreshQueue.AddRateLimited(key)
				if projMeta, ok := new.(metav1.Object); ok {
					ctrl.InvalidateProjectsCache(projMeta.GetName())
				}
			}
		},
		DeleteFunc: func(obj any) {
			// Unwrap DeletedFinalStateUnknown tombstones
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj); err == nil {
				// immediately push to queue for deletes
				ctrl.projectRefreshQueue.Add(key)
				if projMeta, ok := obj.(metav1.Object); ok {
					ctrl.InvalidateProjectsCache(projMeta.GetName())
				}
			}
		},
	}
}

// resyncAppsAfterShardChange requeues every application this controller can process after its shard
// number changed. Ownership of these apps moved without any change to the Application objects, so the
// informer handlers don't see it; another controller may have written their cached state meanwhile.
func (ctrl *ApplicationController) resyncAppsAfterShardChange() error {
	apps, err := ctrl.appLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, app := range apps {
		if !ctrl.canProcessApp(app) {
			continue
		}
		key, err := cache.MetaNamespaceKeyFunc(app)
		if err == nil {
			ctrl.invalidateAppLocalCache(app)
			ctrl.appRefreshQueue.AddRateLimited(key)
			ctrl.clusterSharding.AddApp(app)
		}
	}
	return nil
}

// invalidateAppLocalCache drops this controller's in-memory copies of the app's resource tree,
// managed resources and reconcile time. Another controller may have written them since this one last did, e.g. while
// the app's destination was a cluster managed by another shard, so the next write must not be skipped.
func (ctrl *ApplicationController) invalidateAppLocalCache(obj any) {
	if app, ok := obj.(*appv1.Application); ok {
		ctrl.cache.InvalidateAppLocalState(app.InstanceName(ctrl.namespace))
		ctrl.reconciledAtCache.InvalidateAppReconciledAtLocal(app.InstanceName(ctrl.namespace))
		ctrl.forgetReconciled(app.QualifiedName())
	}
}

// applicationEventHandlerFuncs returns the informer event handlers for Application
// objects. Events for applications this controller cannot process (per canProcessApp)
// are ignored. DeleteFunc unwraps cache.DeletedFinalStateUnknown tombstones and
// immediately enqueues a refresh, while add/update use the rate-limited queues. The
// cluster sharding cache is updated to reflect the application's lifecycle.
func (ctrl *ApplicationController) applicationEventHandlerFuncs() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if !ctrl.canProcessApp(obj) {
				return
			}
			ctrl.invalidateAppLocalCache(obj)
			key, err := cache.MetaNamespaceKeyFunc(obj)
			if err == nil {
				ctrl.appRefreshQueue.AddRateLimited(key)
			}
			newApp, newOK := obj.(*appv1.Application)
			if err == nil && newOK {
				ctrl.clusterSharding.AddApp(newApp)
			}
		},
		UpdateFunc: func(old, new any) {
			if !ctrl.canProcessApp(new) {
				// Resharded elsewhere, or reconciliation disabled: this replica will not
				// reconcile it again, so stop tracking it.
				if newApp, ok := new.(*appv1.Application); ok {
					ctrl.forgetReconciled(newApp.QualifiedName())
				}
				return
			}
			oldApp, oldOK := old.(*appv1.Application)
			newApp, newOK := new.(*appv1.Application)
			// Only the destination or skip-reconcile annotation can make old unprocessable here, so
			// skip resolving it again on every other update.
			if oldOK && newOK &&
				(oldApp.Spec.Destination != newApp.Spec.Destination || oldApp.Annotations[common.AnnotationKeyAppSkipReconcile] != newApp.Annotations[common.AnnotationKeyAppSkipReconcile]) &&
				!ctrl.canProcessApp(old) {
				// Another controller may have written the app's cached state while it handled the app.
				ctrl.invalidateAppLocalCache(new)
			}

			key, err := cache.MetaNamespaceKeyFunc(new)
			if err != nil {
				return
			}

			var compareWith *CompareWith
			var delay *time.Duration

			if oldOK && newOK {
				if automatedSyncEnabled(oldApp, newApp) {
					log.WithFields(applog.GetAppLogFields(newApp)).Info("Enabled automated sync")
					compareWith = CompareWithLatest.Pointer()
				}
				if ctrl.statusRefreshJitter != 0 && oldApp.ResourceVersion == newApp.ResourceVersion {
					// Handler is refreshing the apps, add a random jitter to spread the load and avoid spikes
					jitter := time.Duration(float64(ctrl.statusRefreshJitter) * rand.Float64())
					delay = &jitter
				}
			}
			ctrl.requestAppRefresh(newApp.QualifiedName(), compareWith, delay)
			if ctrl.hydrator != nil && newOK {
				ctrl.appHydrateQueue.AddRateLimited(newApp.QualifiedName())
			}
			if newOK && ctrl.shouldProcessOperation(newApp) {
				ctrl.appOperationQueue.AddRateLimited(key)
			}
			ctrl.clusterSharding.UpdateApp(newApp)
		},
		DeleteFunc: func(obj any) {
			// Unwrap DeletedFinalStateUnknown tombstones
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			// Before the ownership check: an app resharded away and then deleted would
			// otherwise never be forgotten.
			if delApp, ok := obj.(*appv1.Application); ok {
				ctrl.forgetReconciled(delApp.QualifiedName())
			}
			if !ctrl.canProcessApp(obj) {
				return
			}
			// IndexerInformer uses a delta queue, therefore for deletes we have to use this
			// key function.
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err == nil {
				// for deletes, we immediately add to the refresh queue
				ctrl.appRefreshQueue.Add(key)
			}
			delApp, delOK := obj.(*appv1.Application)
			if err == nil && delOK {
				ctrl.clusterSharding.DeleteApp(delApp)
			}
		},
	}
}

func (ctrl *ApplicationController) projectErrorToCondition(err error, app *appv1.Application) appv1.ApplicationCondition {
	var condition appv1.ApplicationCondition
	if apierrors.IsNotFound(err) {
		condition = appv1.ApplicationCondition{
			Type:    appv1.ApplicationConditionInvalidSpecError,
			Message: fmt.Sprintf("Application referencing project %s which does not exist", app.Spec.Project),
		}
	} else {
		condition = appv1.ApplicationCondition{Type: appv1.ApplicationConditionUnknownError, Message: err.Error()}
	}
	return condition
}

func (ctrl *ApplicationController) RegisterClusterSecretUpdater(ctx context.Context) {
	updater := NewClusterInfoUpdater(ctrl.stateCache, ctrl.db, ctrl.appLister.Applications(""), ctrl.cache, ctrl.clusterSharding.IsManagedCluster, ctrl.getAppProj, ctrl.namespace)
	go updater.Run(ctx)
}

func isOperationInProgress(app *appv1.Application) bool {
	return app.Status.OperationState != nil && !app.Status.OperationState.Phase.Completed()
}

// automatedSyncEnabled tests if an app went from auto-sync disabled to enabled.
// if it was toggled to be enabled, the informer handler will force a refresh
func automatedSyncEnabled(oldApp *appv1.Application, newApp *appv1.Application) bool {
	oldEnabled := false
	oldSelfHealEnabled := false
	if oldApp.Spec.SyncPolicy != nil && oldApp.Spec.SyncPolicy.IsAutomatedSyncEnabled() {
		oldEnabled = true
		oldSelfHealEnabled = oldApp.Spec.SyncPolicy.Automated.GetSelfHeal()
	}

	newEnabled := false
	newSelfHealEnabled := false
	if newApp.Spec.SyncPolicy != nil && newApp.Spec.SyncPolicy.IsAutomatedSyncEnabled() {
		newEnabled = true
		newSelfHealEnabled = newApp.Spec.SyncPolicy.Automated.GetSelfHeal()
	}
	if !oldEnabled && newEnabled {
		return true
	}
	if !oldSelfHealEnabled && newSelfHealEnabled {
		return true
	}
	// nothing changed
	return false
}

// toAppKey returns the application key from a given appName, that is, it will
// replace underscores with forward-slashes to become a <namespace>/<name>
// format. If the appName is an unqualified name (such as, "app"), it will use
// the controller's namespace in the key.
func (ctrl *ApplicationController) toAppKey(appName string) string {
	if !strings.Contains(appName, "_") && !strings.Contains(appName, "/") {
		return ctrl.namespace + "/" + appName
	} else if strings.Contains(appName, "/") {
		return appName
	}
	return strings.ReplaceAll(appName, "_", "/")
}

func (ctrl *ApplicationController) toAppQualifiedName(appName, appNamespace string) string {
	return fmt.Sprintf("%s/%s", appNamespace, appName)
}

func (ctrl *ApplicationController) getAppList(options metav1.ListOptions) (*appv1.ApplicationList, error) {
	watchNamespace := ctrl.namespace
	// If we have at least one additional namespace configured, we need to
	// watch on them all.
	if len(ctrl.applicationNamespaces) > 0 {
		watchNamespace = ""
	}

	appList, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(watchNamespace).List(context.TODO(), options)
	if err != nil {
		return nil, err
	}
	newItems := []appv1.Application{}
	for _, app := range appList.Items {
		if ctrl.isAppNamespaceAllowed(&app) {
			newItems = append(newItems, app)
		}
	}
	appList.Items = newItems
	return appList, nil
}

func (ctrl *ApplicationController) logAppEvent(ctx context.Context, a *appv1.Application, eventInfo argo.EventInfo, message string) {
	eventLabels := argo.GetAppEventLabels(ctx, a, applisters.NewAppProjectLister(ctrl.projInformer.GetIndexer()), ctrl.namespace, ctrl.settingsMgr, ctrl.db)
	ctrl.auditLogger.LogAppEvent(a, eventInfo, message, "", eventLabels)
}

func (ctrl *ApplicationController) applyImpersonationConfig(config *rest.Config, proj *appv1.AppProject, app *appv1.Application, destCluster *appv1.Cluster) error {
	impersonationEnabled, err := ctrl.settingsMgr.IsImpersonationEnabled()
	if err != nil {
		return fmt.Errorf("error getting impersonation setting: %w", err)
	}
	if !impersonationEnabled {
		return nil
	}
	user, err := settings_util.DeriveServiceAccountToImpersonate(proj, app, destCluster)
	if err != nil {
		return fmt.Errorf("error deriving service account to impersonate: %w", err)
	}
	config.Impersonate = rest.ImpersonationConfig{
		UserName: user,
	}
	return nil
}

type ClusterFilterFunction func(c *appv1.Cluster, distributionFunction sharding.DistributionFunction) bool
