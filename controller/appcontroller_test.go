package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	"github.com/argoproj/argo-cd/v3/common"
	statecache "github.com/argoproj/argo-cd/v3/controller/cache"
	"github.com/argoproj/argo-cd/v3/controller/metrics"
	"github.com/argoproj/argo-cd/v3/controller/sharding"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache/mocks"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/yaml"

	dbmocks "github.com/argoproj/argo-cd/v3/util/db/mocks"

	mockcommitclient "github.com/argoproj/argo-cd/v3/commitserver/apiclient/mocks"
	mockstatecache "github.com/argoproj/argo-cd/v3/controller/cache/mocks"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	mockrepoclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient/mocks"
	"github.com/argoproj/argo-cd/v3/test"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"
	appstatecache "github.com/argoproj/argo-cd/v3/util/cache/appstate"
	"github.com/argoproj/argo-cd/v3/util/settings"
	utilTest "github.com/argoproj/argo-cd/v3/util/test"
)

var testEnableEventList []string = argo.DefaultEnableEventList()

type namespacedResource struct {
	v1alpha1.ResourceNode
	AppName string
}

type fakeData struct {
	apps                   []runtime.Object
	manifestResponse       *apiclient.ManifestResponse
	manifestResponses      []*apiclient.ManifestResponse
	managedLiveObjs        map[kube.ResourceKey]*unstructured.Unstructured
	namespacedResources    map[kube.ResourceKey]namespacedResource
	configMapData          map[string]string
	metricsCacheExpiration time.Duration
	applicationNamespaces  []string
	// wrapProjectRefreshQueue, when set, replaces the controller's project refresh queue before the
	// informers start, so tests can observe enqueues without racing the informer event handlers.
	wrapProjectRefreshQueue         func(workqueue.TypedRateLimitingInterface[string]) workqueue.TypedRateLimitingInterface[string]
	updateRevisionForPathsResponse  *apiclient.UpdateRevisionForPathsResponse
	updateRevisionForPathsResponses []*apiclient.UpdateRevisionForPathsResponse
	resolveRevisionResponses        []*apiclient.ResolveRevisionResponse
	additionalObjs                  []runtime.Object
	// onGenerateManifest, if set, is invoked with the ManifestRequest each
	// time GenerateManifest is called. Useful for asserting fields that the
	// controller derives, like SourceIntegrity.
	onGenerateManifest func(req *apiclient.ManifestRequest)

	updateRevisionForPaths func(req *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error)
	hasPathChanges         func(req *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error)
	// persistResourceHealth controls whether managed resource health is stored
	// inline on the Application. When nil it defaults to true.
	persistResourceHealth *bool
	// reconciledAtHeartbeat bounds how stale the persisted status.reconciledAt may
	// become. Zero writes it on every full reconciliation.
	reconciledAtHeartbeat time.Duration
	// reconciledAtCache, when set, is passed to the controller as its separate reconciledAt cache
	// (as with --reconciled-at-redis). It must be set here rather than assigned after
	// newFakeController returns, because the app informer's event handlers read it.
	reconciledAtCache *appstatecache.Cache
	// openAPISchemaResolver is returned by the cluster cache's NewOpenAPISchemaResolver.
	openAPISchemaResolver kube.OpenAPISchemaResolver
}

type MockKubectl struct {
	kube.Kubectl

	DeletedResources []kube.ResourceKey
	CreatedResources []*unstructured.Unstructured
	// CreateError, when set, is returned by CreateResource instead of calling
	// through to the embedded Kubectl. It lets tests reproduce API server
	// responses such as AlreadyExists.
	CreateError error
	// GetResourceResult, when set, is returned by GetResource instead of calling
	// through to the embedded Kubectl. It lets tests control what the API server
	// reports for a resource that is not in the cluster cache.
	GetResourceResult *unstructured.Unstructured
	// GetResourceError, when set, is returned by GetResource. It takes precedence
	// over GetResourceResult.
	GetResourceError error
}

func (m *MockKubectl) GetResource(ctx context.Context, config *rest.Config, gvk schema.GroupVersionKind, name string, namespace string) (*unstructured.Unstructured, error) {
	if m.GetResourceError != nil {
		return nil, m.GetResourceError
	}
	if m.GetResourceResult != nil {
		return m.GetResourceResult, nil
	}
	return m.Kubectl.GetResource(ctx, config, gvk, name, namespace)
}

func (m *MockKubectl) CreateResource(ctx context.Context, config *rest.Config, gvk schema.GroupVersionKind, name string, namespace string, obj *unstructured.Unstructured, createOptions metav1.CreateOptions, subresources ...string) (*unstructured.Unstructured, error) {
	m.CreatedResources = append(m.CreatedResources, obj)
	if m.CreateError != nil {
		return nil, m.CreateError
	}
	return m.Kubectl.CreateResource(ctx, config, gvk, name, namespace, obj, createOptions, subresources...)
}

func (m *MockKubectl) DeleteResource(ctx context.Context, config *rest.Config, gvk schema.GroupVersionKind, name string, namespace string, deleteOptions metav1.DeleteOptions) error {
	m.DeletedResources = append(m.DeletedResources, kube.NewResourceKey(gvk.Group, gvk.Kind, namespace, name))
	return m.Kubectl.DeleteResource(ctx, config, gvk, name, namespace, deleteOptions)
}

// setFakeAppInstance stamps obj with appName using the same tracking settings the
// controller is configured with, so tests do not have to assume a tracking method.
func setFakeAppInstance(t *testing.T, ctrl *ApplicationController, obj *unstructured.Unstructured, appName string) error {
	t.Helper()
	appLabelKey, err := ctrl.settingsMgr.GetAppInstanceLabelKey()
	require.NoError(t, err)
	trackingMethod, err := ctrl.settingsMgr.GetTrackingMethod()
	require.NoError(t, err)
	installationID, err := ctrl.settingsMgr.GetInstallationID()
	require.NoError(t, err)
	return argo.NewResourceTracking().SetAppInstance(obj, appLabelKey, appName, test.FakeArgoCDNamespace, v1alpha1.TrackingMethod(trackingMethod), installationID)
}

// newAlreadyExistsController returns a controller with an empty cluster cache
// whose API server answers AlreadyExists when the hook in manifest is created.
func newAlreadyExistsController(t *testing.T, app *v1alpha1.Application, manifest string) *ApplicationController {
	t.Helper()
	ctrl := newFakeController(t.Context(), &fakeData{
		manifestResponses: []*apiclient.ManifestResponse{{Manifests: []string{manifest}}},
		apps:              []runtime.Object{app, &defaultProj},
		managedLiveObjs:   map[kube.ResourceKey]*unstructured.Unstructured{},
	}, nil)
	ctrl.kubectl.(*MockKubectl).CreateError = apierrors.NewAlreadyExists(schema.GroupResource{}, "hook")
	return ctrl
}

// finalizeAndCheckPatched runs finalizeApplicationDeletion and reports whether
// the application was patched, which is how a deletion finalizer is removed.
func finalizeAndCheckPatched(t *testing.T, ctrl *ApplicationController, app *v1alpha1.Application) (bool, error) {
	t.Helper()
	patched := false
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	defaultReactor := fakeAppCs.ReactionChain[0]
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		return defaultReactor.React(action)
	})
	fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		patched = true
		return true, &v1alpha1.Application{}, nil
	})
	err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
		return []*v1alpha1.Cluster{}, nil
	})
	return patched, err
}

// recordingOperationQueue embeds a real rate-limiting queue but records every
// AddAfter call so tests can assert the self-requeue (item and delay) without
// having to wait for the delaying queue's timer to fire.
type recordingOperationQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	mu    sync.Mutex
	calls []operationRequeue
}

type operationRequeue struct {
	item  string
	delay time.Duration
}

func (q *recordingOperationQueue) AddAfter(item string, d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls = append(q.calls, operationRequeue{item: item, delay: d})
}

func withAPIServerPatchErrors(cs *appclientset.Clientset) *appclientset.Clientset {
	objectReactor := cs.ReactionChain[0]
	cs.PrependReactor("*", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		handled, obj, err := objectReactor.React(action)
		var status apierrors.APIStatus
		if action.GetVerb() == "patch" && err != nil && !errors.As(err, &status) {
			err = apierrors.NewGenericServerResponse(http.StatusUnprocessableEntity, "patch", schema.GroupResource{}, "", err.Error(), 0, false)
		}
		return handled, obj, err
	})
	return cs
}

func newFakeController(ctx context.Context, data *fakeData, repoErr error) *ApplicationController {
	return newFakeControllerWithResync(ctx, data, time.Minute, repoErr, nil)
}

func newFakeControllerWithResync(ctx context.Context, data *fakeData, appResyncPeriod time.Duration, repoErr, revisionPathsErr error) *ApplicationController {
	var clust corev1.Secret
	err := yaml.Unmarshal([]byte(fakeCluster), &clust)
	if err != nil {
		panic(err)
	}

	// Mock out call to GenerateManifest
	mockRepoClient := &mockrepoclient.RepoServerServiceClient{}

	captureRun := func(_ context.Context, req *apiclient.ManifestRequest, _ ...grpc.CallOption) {
		if data.onGenerateManifest != nil {
			data.onGenerateManifest(req)
		}
	}

	if len(data.manifestResponses) > 0 {
		for _, response := range data.manifestResponses {
			if repoErr != nil {
				mockRepoClient.EXPECT().GenerateManifest(mock.Anything, mock.Anything).Run(captureRun).Return(response, repoErr).Once()
			} else {
				mockRepoClient.EXPECT().GenerateManifest(mock.Anything, mock.Anything).Run(captureRun).Return(response, nil).Once()
			}
		}
	} else {
		if repoErr != nil {
			mockRepoClient.EXPECT().GenerateManifest(mock.Anything, mock.Anything).Run(captureRun).Return(data.manifestResponse, repoErr).Once()
		} else if data.manifestResponse != nil {
			mockRepoClient.EXPECT().GenerateManifest(mock.Anything, mock.Anything).Run(captureRun).Return(data.manifestResponse, nil).Once()
		}
	}

	if data.updateRevisionForPaths != nil {
		mockRepoClient.EXPECT().UpdateRevisionForPaths(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *apiclient.UpdateRevisionForPathsRequest, _ ...grpc.CallOption) (*apiclient.UpdateRevisionForPathsResponse, error) {
			return data.updateRevisionForPaths(req)
		})
	}

	if data.hasPathChanges != nil {
		mockRepoClient.EXPECT().HasPathChanges(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *apiclient.HasPathChangesRequest, _ ...grpc.CallOption) (*apiclient.HasPathChangesResponse, error) {
			return data.hasPathChanges(req)
		})
	}

	if len(data.updateRevisionForPathsResponses) > 0 {
		for _, response := range data.updateRevisionForPathsResponses {
			if revisionPathsErr != nil {
				mockRepoClient.EXPECT().UpdateRevisionForPaths(mock.Anything, mock.Anything).Return(response, revisionPathsErr)
			} else {
				mockRepoClient.EXPECT().UpdateRevisionForPaths(mock.Anything, mock.Anything).Return(response, nil)
			}
		}
	} else {
		if revisionPathsErr != nil {
			mockRepoClient.EXPECT().UpdateRevisionForPaths(mock.Anything, mock.Anything).Return(nil, revisionPathsErr)
		} else if data.updateRevisionForPathsResponse != nil {
			mockRepoClient.EXPECT().UpdateRevisionForPaths(mock.Anything, mock.Anything).Return(data.updateRevisionForPathsResponse, nil)
		}
	}

	if len(data.resolveRevisionResponses) > 0 {
		for _, response := range data.resolveRevisionResponses {
			if repoErr != nil {
				mockRepoClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything).Return(response, repoErr)
			} else {
				mockRepoClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything).Return(response, nil)
			}
		}
	}

	mockRepoClientset := &mockrepoclient.Clientset{RepoServerServiceClient: mockRepoClient}

	mockCommitClientset := &mockcommitclient.Clientset{}

	secret := corev1.Secret{
		Name:      "argocd-secret",
		Namespace: test.FakeArgoCDNamespace,
		Data: map[string][]byte{
			"admin.password":   []byte("test"),
			"server.secretkey": []byte("test"),
		},
	}
	cm := corev1.ConfigMap{
		Name:      "argocd-cm",
		Namespace: test.FakeArgoCDNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: data.configMapData,
	}
	runtimeObjs := []runtime.Object{&clust, &secret, &cm}
	runtimeObjs = append(runtimeObjs, data.additionalObjs...)
	kubeClient := fake.NewClientset(runtimeObjs...)
	settingsMgr := settings.NewSettingsManager(ctx, kubeClient, test.FakeArgoCDNamespace)
	// Initialize the settings manager to ensure cluster cache is ready
	_ = settingsMgr.ResyncInformers()
	kubectl := &MockKubectl{Kubectl: &kubetest.MockKubectlCmd{}}
	persistResourceHealth := true
	if data.persistResourceHealth != nil {
		persistResourceHealth = *data.persistResourceHealth
	}
	ctrl, err := NewApplicationController(
		test.FakeArgoCDNamespace,
		settingsMgr,
		kubeClient,
		withAPIServerPatchErrors(appclientset.NewSimpleClientset(data.apps...)),
		mockRepoClientset,
		mockCommitClientset,
		appstatecache.NewCache(
			cacheutil.NewCache(cacheutil.NewInMemoryCache(1*time.Minute)),
			1*time.Minute,
		),
		data.reconciledAtCache,
		kubectl,
		appResyncPeriod,
		time.Hour,
		time.Second,
		data.reconciledAtHeartbeat,
		time.Minute,
		nil,
		0,
		time.Second*10,
		common.DefaultPortArgoCDMetrics,
		data.metricsCacheExpiration,
		[]string{},
		[]string{},
		false,
		[]string{},
		0,
		persistResourceHealth,
		nil,
		data.applicationNamespaces,
		nil,
		false,
		false,
		normalizers.IgnoreNormalizerOpts{},
		testEnableEventList,
		false,
		statecache.ClusterCacheConfigFromEnv(),
	)
	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()
	// Setting a default sharding algorithm for the tests where we cannot set it.
	ctrl.clusterSharding = sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm)
	if err != nil {
		panic(err)
	}
	if data.wrapProjectRefreshQueue != nil {
		ctrl.projectRefreshQueue = data.wrapProjectRefreshQueue(ctrl.projectRefreshQueue)
	}
	cancelProj := test.StartInformer(ctrl.projInformer)
	defer cancelProj()
	cancelApp := test.StartInformer(ctrl.appInformer)
	defer cancelApp()
	clusterCacheMock := &mocks.ClusterCache{}
	clusterCacheMock.EXPECT().IsNamespaced(mock.Anything).Return(true, nil)
	clusterCacheMock.EXPECT().NewOpenAPISchemaResolver().Return(data.openAPISchemaResolver)

	mockStateCache := &mockstatecache.LiveStateCache{}
	ctrl.appStateManager.(*appStateManager).liveStateCache = mockStateCache
	ctrl.stateCache = mockStateCache
	mockStateCache.EXPECT().IsNamespaced(mock.Anything, mock.Anything).Return(true, nil)
	mockStateCache.EXPECT().GetManagedLiveObjs(mock.Anything, mock.Anything, mock.Anything).Return(data.managedLiveObjs, nil)
	mockStateCache.EXPECT().GetVersionsInfo(mock.Anything).Return("v1.2.3", nil, nil)
	response := make(map[kube.ResourceKey]v1alpha1.ResourceNode)
	for k, v := range data.namespacedResources {
		response[k] = v.ResourceNode
	}
	mockStateCache.EXPECT().GetNamespaceTopLevelResources(mock.Anything, mock.Anything).Return(response, nil)
	mockStateCache.EXPECT().GetClusterCache(mock.Anything).Return(clusterCacheMock, nil)
	mockStateCache.EXPECT().IterateHierarchyV2(mock.Anything, mock.Anything, mock.Anything).Run(func(_ *v1alpha1.Cluster, keys []kube.ResourceKey, action func(_ v1alpha1.ResourceNode, _ string) bool) {
		for _, key := range keys {
			appName := ""
			if res, ok := data.namespacedResources[key]; ok {
				appName = res.AppName
			}
			_ = action(v1alpha1.ResourceNode{Kind: key.Kind, Group: key.Group, Namespace: key.Namespace, Name: key.Name}, appName)
		}
	}).Return(nil)
	return ctrl
}

var fakeCluster = `
apiVersion: v1
data:
  # {"bearerToken":"fake","tlsClientConfig":{"insecure":true},"awsAuthConfig":null}
  config: eyJiZWFyZXJUb2tlbiI6ImZha2UiLCJ0bHNDbGllbnRDb25maWciOnsiaW5zZWN1cmUiOnRydWV9LCJhd3NBdXRoQ29uZmlnIjpudWxsfQ==
  # minikube
  name: bWluaWt1YmU=
  # https://localhost:6443
  server: aHR0cHM6Ly9sb2NhbGhvc3Q6NjQ0Mw==
kind: Secret
metadata:
  labels:
    argocd.argoproj.io/secret-type: cluster
  name: some-secret
  namespace: ` + test.FakeArgoCDNamespace + `
type: Opaque
`

var fakeApp = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  uid: "123"
  name: my-app
  namespace: ` + test.FakeArgoCDNamespace + `
spec:
  destination:
    namespace: ` + test.FakeDestNamespace + `
    server: https://localhost:6443
  project: default
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
  syncPolicy:
    automated: {}
status:
  operationState:
    finishedAt: 2018-09-21T23:50:29Z
    message: successfully synced
    operation:
      sync:
        revision: HEAD
    phase: Succeeded
    startedAt: 2018-09-21T23:50:25Z
    syncResult:
      resources:
      - kind: RoleBinding
        message: |-
          rolebinding.rbac.authorization.k8s.io/always-outofsync reconciled
          rolebinding.rbac.authorization.k8s.io/always-outofsync configured
        name: always-outofsync
        namespace: default
        status: Synced
      revision: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
      source:
        path: some/path
        repoURL: https://github.com/argoproj/argocd-example-apps.git
`

var fakeMultiSourceApp = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  uid: "123"
  name: my-app
  namespace: ` + test.FakeArgoCDNamespace + `
spec:
  destination:
    namespace: ` + test.FakeDestNamespace + `
    server: https://localhost:6443
  project: default
  sources:
  - path: some/path
    helm:
      valueFiles:
      - $values_test/values.yaml
    repoURL: https://github.com/argoproj/argocd-example-apps.git
  - path: some/other/path
    repoURL: https://github.com/argoproj/argocd-example-apps-fake.git
  - ref: values_test
    repoURL: https://github.com/argoproj/argocd-example-apps-fake-ref.git
  syncPolicy:
    automated: {}
status:
  operationState:
    finishedAt: 2018-09-21T23:50:29Z
    message: successfully synced
    operation:
      sync:
        revisions:
        - HEAD
        - HEAD
        - HEAD
    phase: Succeeded
    startedAt: 2018-09-21T23:50:25Z
    syncResult:
      resources:
      - kind: RoleBinding
        message: |-
          rolebinding.rbac.authorization.k8s.io/always-outofsync reconciled
          rolebinding.rbac.authorization.k8s.io/always-outofsync configured
        name: always-outofsync
        namespace: default
        status: Synced
      revisions:
      - aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
      - bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
      - cccccccccccccccccccccccccccccccccccccccc
      sources:
      - path: some/path
        helm:
          valueFiles:
          - $values_test/values.yaml
        repoURL: https://github.com/argoproj/argocd-example-apps.git
      - path: some/other/path
        repoURL: https://github.com/argoproj/argocd-example-apps-fake.git
      - ref: values_test
        repoURL: https://github.com/argoproj/argocd-example-apps-fake-ref.git
`

var fakeAppWithDestName = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  uid: "123"
  name: my-app
  namespace: ` + test.FakeArgoCDNamespace + `
spec:
  destination:
    namespace: ` + test.FakeDestNamespace + `
    name: minikube
  project: default
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
  syncPolicy:
    automated: {}
`

var fakeAppWithDestMismatch = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  uid: "123"
  name: my-app
  namespace: ` + test.FakeArgoCDNamespace + `
spec:
  destination:
    namespace: ` + test.FakeDestNamespace + `
    name: another-cluster
    server: https://localhost:6443
  project: default
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
  syncPolicy:
    automated: {}
`

var fakeStrayResource = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-cm
  namespace: invalid
  labels:
    app.kubernetes.io/instance: my-app
data:
`

var fakePreDeleteHook = `
{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {
    "name": "pre-delete-hook",
    "namespace": "default",
    "labels": {
      "app.kubernetes.io/instance": "my-app"
    },
    "annotations": {
      "argocd.argoproj.io/hook": "PreDelete"
    }
  },
  "spec": {
    "containers": [
      {
        "name": "pre-delete-hook",
        "image": "busybox",
        "restartPolicy": "Never",
        "command": [
          "/bin/sh",
          "-c",
          "sleep 5 && echo hello from the pre-delete-hook pod"
        ]
      }
    ]
  }
}
`

var fakePostDeleteHook = `
{
  "apiVersion": "batch/v1",
  "kind": "Job",
  "metadata": {
    "name": "post-delete-hook",
    "namespace": "default",
    "labels": {
      "app.kubernetes.io/instance": "my-app"
    },
    "annotations": {
      "argocd.argoproj.io/hook": "PostDelete",
      "argocd.argoproj.io/hook-delete-policy": "HookSucceeded"
    }
  },
  "spec": {
    "template": {
      "metadata": {
        "name": "post-delete-hook"
      },
      "spec": {
        "containers": [
          {
            "name": "post-delete-hook",
            "image": "busybox",
            "command": [
              "/bin/sh",
              "-c",
              "sleep 5 && echo hello from the post-delete-hook job"
            ]
          }
        ],
        "restartPolicy": "Never"
      }
    }
  }
}
`

var fakeServiceAccount = `
{
  "apiVersion": "v1",
  "kind": "ServiceAccount",
  "metadata": {
    "name": "hook-serviceaccount",
    "namespace": "default",
    "annotations": {
      "argocd.argoproj.io/hook": "PostDelete",
      "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation,HookSucceeded"
    }
  }
}
`

var fakeRole = `
{
  "apiVersion": "rbac.authorization.k8s.io/v1",
  "kind": "Role",
  "metadata": {
    "name": "hook-role",
    "namespace": "default",
    "annotations": {
      "argocd.argoproj.io/hook": "PostDelete",
      "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation,HookSucceeded"
    }
  },
  "rules": [
    {
      "apiGroups": [""],
      "resources": ["secrets"],
      "verbs": ["get", "delete", "list"]
    }
  ]
}
`

var fakeRoleBinding = `
{
  "apiVersion": "rbac.authorization.k8s.io/v1",
  "kind": "RoleBinding",
  "metadata": {
    "name": "hook-rolebinding",
    "namespace": "default",
    "annotations": {
      "argocd.argoproj.io/hook": "PostDelete",
      "argocd.argoproj.io/hook-delete-policy": "BeforeHookCreation,HookSucceeded"
    }
  },
  "roleRef": {
    "apiGroup": "rbac.authorization.k8s.io",
    "kind": "Role",
    "name": "hook-role"
  },
  "subjects": [
    {
      "kind": "ServiceAccount",
      "name": "hook-serviceaccount",
      "namespace": "default"
    }
  ]
}
`

// fakePreDeleteHookForbiddenNamespace is a PreDelete hook whose manifest pins an
// explicit metadata.namespace (kube-system) that the AppProject does not permit.
// It is used to verify that the delete-hook creation path enforces AppProject
// destination restrictions instead of blindly creating the resource.
var fakePreDeleteHookForbiddenNamespace = `
{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {
    "name": "pre-delete-hook",
    "namespace": "kube-system",
    "annotations": {
      "argocd.argoproj.io/hook": "PreDelete"
    }
  },
  "spec": {
    "containers": [
      {
        "name": "pre-delete-hook",
        "image": "busybox",
        "command": ["/bin/sh", "-c", "echo pwned"]
      }
    ]
  }
}
`

// fakePostDeleteHookForbiddenNamespace is the PostDelete counterpart of
// fakePreDeleteHookForbiddenNamespace.
var fakePostDeleteHookForbiddenNamespace = `
{
  "apiVersion": "batch/v1",
  "kind": "Job",
  "metadata": {
    "name": "post-delete-hook",
    "namespace": "kube-system",
    "annotations": {
      "argocd.argoproj.io/hook": "PostDelete"
    }
  },
  "spec": {
    "template": {
      "metadata": {"name": "post-delete-hook"},
      "spec": {
        "containers": [
          {
            "name": "post-delete-hook",
            "image": "busybox",
            "command": ["/bin/sh", "-c", "echo pwned"]
          }
        ],
        "restartPolicy": "Never"
      }
    }
  }
}
`

// fakePreDeleteHookForbiddenKind is a PreDelete hook that lands in the app's own
// (permitted) destination namespace but whose group/kind (Pod) is not in the
// AppProject's namespace resource whitelist. It verifies that the delete-hook
// path enforces group/kind restrictions, not just namespace restrictions.
var fakePreDeleteHookForbiddenKind = `
{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {
    "name": "pre-delete-hook",
    "namespace": "` + test.FakeDestNamespace + `",
    "annotations": {
      "argocd.argoproj.io/hook": "PreDelete"
    }
  },
  "spec": {
    "containers": [
      {
        "name": "pre-delete-hook",
        "image": "busybox",
        "command": ["/bin/sh", "-c", "echo hi"]
      }
    ]
  }
}
`

// fakePreDeleteHookPermitted is a PreDelete hook that lands in the app's own
// (permitted) destination namespace with a permitted kind. It is the control
// case ensuring the enforcement does not over-block legitimate hooks.
var fakePreDeleteHookPermitted = `
{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {
    "name": "pre-delete-hook",
    "namespace": "` + test.FakeDestNamespace + `",
    "annotations": {
      "argocd.argoproj.io/hook": "PreDelete"
    }
  },
  "spec": {
    "containers": [
      {
        "name": "pre-delete-hook",
        "image": "busybox",
        "command": ["/bin/sh", "-c", "echo hi"]
      }
    ]
  }
}
`

func newFakeApp() *v1alpha1.Application {
	return createFakeApp(fakeApp)
}

func newFakeAppWithHealthAndTime(status health.HealthStatusCode, timestamp metav1.Time) *v1alpha1.Application {
	return createFakeAppWithHealthAndTime(fakeApp, status, timestamp)
}

func newFakeMultiSourceApp() *v1alpha1.Application {
	return createFakeApp(fakeMultiSourceApp)
}

func createFakeAppWithHealthAndTime(testApp string, status health.HealthStatusCode, timestamp metav1.Time) *v1alpha1.Application {
	app := createFakeApp(testApp)
	app.Status.Health = v1alpha1.AppHealthStatus{
		Status:             status,
		LastTransitionTime: &timestamp,
	}
	return app
}

func newFakeAppWithDestMismatch() *v1alpha1.Application {
	return createFakeApp(fakeAppWithDestMismatch)
}

func newFakeAppWithDestName() *v1alpha1.Application {
	return createFakeApp(fakeAppWithDestName)
}

func createFakeApp(testApp string) *v1alpha1.Application {
	var app v1alpha1.Application
	err := yaml.Unmarshal([]byte(testApp), &app)
	if err != nil {
		panic(err)
	}
	return &app
}

func newFakeCM() map[string]any {
	var cm map[string]any
	err := yaml.Unmarshal([]byte(fakeStrayResource), &cm)
	if err != nil {
		panic(err)
	}
	return cm
}

func newFakePreDeleteHook() map[string]any {
	var cm map[string]any
	err := yaml.Unmarshal([]byte(fakePreDeleteHook), &cm)
	if err != nil {
		panic(err)
	}
	return cm
}

func newFakePostDeleteHook() map[string]any {
	var hook map[string]any
	err := yaml.Unmarshal([]byte(fakePostDeleteHook), &hook)
	if err != nil {
		panic(err)
	}
	return hook
}

func newFakeRoleBinding() map[string]any {
	var roleBinding map[string]any
	err := yaml.Unmarshal([]byte(fakeRoleBinding), &roleBinding)
	if err != nil {
		panic(err)
	}
	return roleBinding
}

func newFakeRole() map[string]any {
	var role map[string]any
	err := yaml.Unmarshal([]byte(fakeRole), &role)
	if err != nil {
		panic(err)
	}
	return role
}

func newFakeServiceAccount() map[string]any {
	var serviceAccount map[string]any
	err := yaml.Unmarshal([]byte(fakeServiceAccount), &serviceAccount)
	if err != nil {
		panic(err)
	}
	return serviceAccount
}

func TestAutoSync(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	syncStatus := v1alpha1.SyncStatus{
		Status:   v1alpha1.SyncStatusCodeOutOfSync,
		Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
	assert.Nil(t, cond)
	app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, app.Operation)
	assert.NotNil(t, app.Operation.Sync)
	assert.False(t, app.Operation.Sync.Prune)
}

func TestAutoSyncRetryLimit(t *testing.T) {
	tests := []struct {
		name          string
		configMapData map[string]string
		appRetry      *v1alpha1.RetryStrategy
		limit         int64
	}{
		{name: "Default", limit: 5},
		{name: "Configured in argocd-cm", configMapData: map[string]string{"application.sync.retry.limit": "10"}, limit: 10},
		{name: "No retries configured in argocd-cm", configMapData: map[string]string{"application.sync.retry.limit": "0"}, limit: 0},
		{
			name:          "Application retry strategy takes precedence",
			configMapData: map[string]string{"application.sync.retry.limit": "10"},
			appRetry:      &v1alpha1.RetryStrategy{Limit: 2},
			limit:         2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newFakeApp()
			app.Spec.SyncPolicy.Retry = tt.appRetry
			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: tt.configMapData}, nil)
			syncStatus := v1alpha1.SyncStatus{
				Status:   v1alpha1.SyncStatusCodeOutOfSync,
				Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			}
			cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
			assert.Nil(t, cond)
			app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, app.Operation)
			assert.Equal(t, tt.limit, app.Operation.Retry.Limit)
		})
	}
}

func TestAutoSyncEnabledSetToTrue(t *testing.T) {
	app := newFakeApp()
	app.Spec.SyncPolicy.Automated = &v1alpha1.SyncPolicyAutomated{Enabled: new(true)}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	syncStatus := v1alpha1.SyncStatus{
		Status:   v1alpha1.SyncStatusCodeOutOfSync,
		Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
	assert.Nil(t, cond)
	app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, app.Operation)
	assert.NotNil(t, app.Operation.Sync)
	assert.False(t, app.Operation.Sync.Prune)
}

func TestAutoSyncMultiSourceWithoutSelfHeal(t *testing.T) {
	// Simulate OutOfSync caused by object change in cluster
	// So our Sync Revisions and SyncStatus Revisions should deep equal
	t.Run("ClusterObjectChangeShouldNotTriggerAutoSync", func(t *testing.T) {
		app := newFakeMultiSourceApp()
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
		app.Status.OperationState.SyncResult.Revisions = []string{"z", "x", "v"}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:    v1alpha1.SyncStatusCodeOutOfSync,
			Revisions: []string{"z", "x", "v"},
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook-1", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})
	t.Run("NewRevisionChangeShouldTriggerAutoSync", func(t *testing.T) {
		app := newFakeMultiSourceApp()
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
		app.Status.OperationState.SyncResult.Revisions = []string{"z", "x", "v"}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:    v1alpha1.SyncStatusCodeOutOfSync,
			Revisions: []string{"a", "b", "c"},
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook-1", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, app.Operation)
	})
	t.Run("ClusterObjectChangeWithDifferingOpRevisionAndNoNewCommitsShouldNotTriggerAutoSync", func(t *testing.T) {
		app := newFakeMultiSourceApp()
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
		app.Status.OperationState.SyncResult.Revisions = []string{"z", "x", "v"}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:    v1alpha1.SyncStatusCodeOutOfSync,
			Revisions: []string{"a", "b", "c"},
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook-1", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, false)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})
}

func TestAutoSyncChangeDetectionAgainstLastSync(t *testing.T) {
	revA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	revB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	revC := "cccccccccccccccccccccccccccccccccccccccc"

	// storeComparison records a comparison resolved after the last sync started, as a refresh would.
	storeComparison := func(app *v1alpha1.Application, sync v1alpha1.SyncStatus) {
		app.Status.Sync = sync
		app.Status.ReconciledAt = new(metav1.NewTime(app.Status.OperationState.StartedAt.Add(time.Second)))
	}

	autoSyncAfterCompare := func(t *testing.T, app *v1alpha1.Application, data *fakeData, revisions ...string) *v1alpha1.Application {
		t.Helper()
		data.apps = []runtime.Object{app}
		for range revisions {
			data.manifestResponses = append(data.manifestResponses, &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revB})
		}
		ctrl := newFakeController(t.Context(), data, nil)

		_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, app.Spec.GetSources(), "", revisions, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
		require.NoError(t, err)
		cond, _ := ctrl.autoSync(t.Context(), app, &app.Status.Sync, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, revisionsMayHaveChanges)
		require.Nil(t, cond)

		app, err = ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return app
	}

	compareThenAutoSync := func(t *testing.T, app *v1alpha1.Application, revision string, data *fakeData) *v1alpha1.Application {
		t.Helper()
		require.Equal(t, revA, app.Status.OperationState.SyncResult.Revision)
		storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revB})
		return autoSyncAfterCompare(t, app, data, revision)
	}

	requireFullSyncTo := func(t *testing.T, app *v1alpha1.Application, revision string) {
		t.Helper()
		require.NotNil(t, app.Operation)
		require.NotNil(t, app.Operation.Sync)
		assert.Equal(t, revision, app.Operation.Sync.Revision)
		assert.Empty(t, app.Operation.Sync.Resources)
	}

	for _, selfHeal := range []bool{false, true} {
		t.Run(fmt.Sprintf("CompareWithRecent after a blocked sync, selfHeal=%v", selfHeal), func(t *testing.T) {
			// #21692: a deny window blocked the sync to revB. Once it opens, a CompareWithRecent
			// refresh compares revB, which is also the last compared revision.
			app := newFakeApp()
			app.Spec.SyncPolicy.Automated.SelfHeal = new(selfHeal)

			app = compareThenAutoSync(t, app, revB, &fakeData{})
			requireFullSyncTo(t, app, revB)
		})
	}

	changedPaths := func() *fakeData {
		return &fakeData{
			updateRevisionForPaths: func(req *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error) {
				return &apiclient.UpdateRevisionForPathsResponse{Revision: revB, Changes: req.SyncedRevision == revA}, nil
			},
			hasPathChanges: func(req *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
				return &apiclient.HasPathChangesResponse{Changed: req.SinceRevision == revA && req.Revision == revB}, nil
			},
		}
	}
	noChangedPaths := func() *fakeData {
		return &fakeData{
			updateRevisionForPaths: func(_ *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error) {
				return &apiclient.UpdateRevisionForPathsResponse{Revision: revB}, nil
			},
			hasPathChanges: func(_ *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
				return &apiclient.HasPathChangesResponse{}, nil
			},
		}
	}

	// pathsSent records the paths of each HasPathChanges request data's repo server receives. Like the real one,
	// it rejects a request without paths.
	pathsSent := func(data *fakeData) *[][]string {
		sent := &[][]string{}
		hasPathChanges := data.hasPathChanges
		data.hasPathChanges = func(req *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
			*sent = append(*sent, req.Paths)
			if len(req.Paths) == 0 {
				return nil, errors.New("must pass at least one path")
			}
			return hasPathChanges(req)
		}
		return sent
	}

	// newComparedWhileSyncRan returns an app tracking HEAD whose last sync deployed revA, and whose comparison,
	// resolved after that sync started, found revB OutOfSync.
	newComparedWhileSyncRan := func(manifestGeneratePaths string) *v1alpha1.Application {
		app := newFakeApp()
		app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: manifestGeneratePaths})
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
		storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revB})
		return app
	}

	t.Run("manifest-generate-paths, commit compared while a sync ran", func(t *testing.T) {
		// #27875
		// Relative to the source path some/path, except the absolute entry.
		app := newComparedWhileSyncRan(".;../shared;/charts/common")
		data := changedPaths()
		sent := pathsSent(data)

		app = autoSyncAfterCompare(t, app, data, "HEAD")
		requireFullSyncTo(t, app, revB)
		assert.Equal(t, [][]string{{"some/path", "some/shared", "charts/common"}}, *sent)
	})

	// The comparison with the last sync costs a repo server call, so it only runs when auto-sync could start a sync.
	for _, tc := range []struct {
		name   string
		modify func(app *v1alpha1.Application)
	}{
		{name: "auto-sync disabled", modify: func(app *v1alpha1.Application) { app.Spec.SyncPolicy.Automated.Enabled = new(false) }},
		{name: "already Synced", modify: func(app *v1alpha1.Application) { app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced }},
		{name: "operation in progress", modify: func(app *v1alpha1.Application) {
			app.Operation = &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{Revision: revC}}
		}},
	} {
		t.Run("manifest-generate-paths, commit compared while a sync ran, "+tc.name, func(t *testing.T) {
			app := newComparedWhileSyncRan(".")
			tc.modify(app)
			operation := app.Operation
			data := changedPaths()
			sent := pathsSent(data)

			app = autoSyncAfterCompare(t, app, data, "HEAD")
			assert.Equal(t, operation, app.Operation)
			assert.Empty(t, *sent)
		})
	}

	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("manifest-generate-paths, refresh of a commit compared while a sync ran, sync window denies=%v", denied), func(t *testing.T) {
			app := newComparedWhileSyncRan(".")
			app.Status.Sync.ComparedTo = v1alpha1.ComparedTo{Source: app.Spec.GetSource(), Destination: app.Spec.Destination}
			proj := defaultProj.DeepCopy()
			if denied {
				proj.Spec.SyncWindows = v1alpha1.SyncWindows{{Kind: "deny", Schedule: "* * * * *", Duration: "1h", Applications: []string{"*"}}}
			}
			data := changedPaths()
			sent := pathsSent(data)
			data.apps = []runtime.Object{app, proj}
			data.manifestResponse = &apiclient.ManifestResponse{Manifests: []string{toJSON(t, test.NewDeployment())}, Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revB}
			data.managedLiveObjs = map[kube.ResourceKey]*unstructured.Unstructured{}
			ctrl := newFakeController(t.Context(), data, nil)

			key, _ := cache.MetaNamespaceKeyFunc(app)
			ctrl.requestAppRefresh(app.QualifiedName(), CompareWithRecent.Pointer(), nil)
			ctrl.appRefreshQueue.AddRateLimited(key)
			ctrl.processAppRefreshQueueItem()

			app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if denied {
				assert.Nil(t, app.Operation)
				assert.Empty(t, *sent)
			} else {
				requireFullSyncTo(t, app, revB)
				assert.Equal(t, [][]string{{"some/path"}}, *sent)
			}
		})
	}

	for _, tc := range []struct {
		name       string
		level      CompareWith
		expectSync bool
	}{
		// Resolves revB again, after the sync to revA started.
		{name: "CompareWithLatest", level: CompareWithLatest, expectSync: true},
		// Reuses revB as resolved before the sync to revA started, which may be older than revA.
		{name: "CompareWithRecent", level: CompareWithRecent, expectSync: false},
	} {
		t.Run("manifest-generate-paths, "+tc.name+" of a commit compared before the last sync started", func(t *testing.T) {
			app := newFakeApp()
			app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
			app.Spec.Source.TargetRevision = "HEAD"
			app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
			app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
			app.Status.OperationState.StartedAt = metav1.NewTime(time.Now().Add(-10 * time.Second))
			app.Status.OperationState.FinishedAt = new(metav1.NewTime(time.Now().Add(-5 * time.Second)))
			app.Status.ReconciledAt = new(metav1.NewTime(time.Now().Add(-20 * time.Second)))
			app.Status.Sync = v1alpha1.SyncStatus{
				Status:     v1alpha1.SyncStatusCodeOutOfSync,
				Revision:   revB,
				ComparedTo: v1alpha1.ComparedTo{Source: app.Spec.GetSource(), Destination: app.Spec.Destination},
			}
			data := changedPaths()
			sent := pathsSent(data)
			data.apps = []runtime.Object{app, defaultProj.DeepCopy()}
			data.manifestResponse = &apiclient.ManifestResponse{Manifests: []string{toJSON(t, test.NewDeployment())}, Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revB}
			data.managedLiveObjs = map[kube.ResourceKey]*unstructured.Unstructured{}
			ctrl := newFakeController(t.Context(), data, nil)

			key, _ := cache.MetaNamespaceKeyFunc(app)
			ctrl.requestAppRefresh(app.QualifiedName(), tc.level.Pointer(), nil)
			ctrl.appRefreshQueue.AddRateLimited(key)
			ctrl.processAppRefreshQueueItem()

			app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if tc.expectSync {
				requireFullSyncTo(t, app, revB)
				assert.Equal(t, [][]string{{"some/path"}}, *sent)
			} else {
				assert.Nil(t, app.Operation)
				assert.Empty(t, *sent)
			}
		})
	}

	// newMultiSourceApp returns an app with these sources whose last sync deployed lastSynced and whose last
	// comparison, resolved after that sync started, found it OutOfSync at compared.
	newMultiSourceApp := func(sources v1alpha1.ApplicationSources, lastSynced, compared []string) *v1alpha1.Application {
		app := newFakeApp()
		app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
		app.Spec.Source = nil
		app.Spec.Sources = sources
		app.Status.OperationState.SyncResult.Source = v1alpha1.ApplicationSource{}
		app.Status.OperationState.SyncResult.Sources = sources
		app.Status.OperationState.SyncResult.Revision = ""
		app.Status.OperationState.SyncResult.Revisions = lastSynced
		storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: compared})
		return app
	}
	requireFullSyncToRevisions := func(t *testing.T, app *v1alpha1.Application, revisions ...string) {
		t.Helper()
		require.NotNil(t, app.Operation)
		require.NotNil(t, app.Operation.Sync)
		assert.Equal(t, revisions, app.Operation.Sync.Revisions)
		assert.Empty(t, app.Operation.Sync.Resources)
	}

	t.Run("manifest-generate-paths, a single source under sources, commit compared while a sync ran", func(t *testing.T) {
		// One of the reports in #28908 lists a single source under spec.sources.
		source := v1alpha1.ApplicationSource{RepoURL: "https://github.com/argoproj/argocd-example-apps.git", Path: "some/path", TargetRevision: "HEAD"}
		app := newMultiSourceApp(v1alpha1.ApplicationSources{source}, []string{revA}, []string{revB})
		data := changedPaths()
		sent := pathsSent(data)

		app = autoSyncAfterCompare(t, app, data, "HEAD")
		requireFullSyncToRevisions(t, app, revB)
		assert.Equal(t, [][]string{{"some/path"}}, *sent)
	})

	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("manifest-generate-paths, two sources and only the second moved, paths changed=%v", changed), func(t *testing.T) {
			app := newMultiSourceApp(v1alpha1.ApplicationSources{
				{RepoURL: "https://github.com/argoproj/argocd-example-apps.git", Path: "some/path", TargetRevision: "HEAD"},
				{RepoURL: "https://github.com/argoproj/argocd-example-apps-fake.git", Path: "some/other/path", TargetRevision: "HEAD"},
			}, []string{revA, revB}, []string{revA, revC})
			data := &fakeData{hasPathChanges: func(req *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
				return &apiclient.HasPathChangesResponse{Changed: changed && req.SinceRevision == revB && req.Revision == revC}, nil
			}}
			sent := pathsSent(data)

			app = autoSyncAfterCompare(t, app, data, revA, revC)
			if changed {
				requireFullSyncToRevisions(t, app, revA, revC)
			} else {
				assert.Nil(t, app.Operation)
			}
			assert.Equal(t, [][]string{{"some/other/path"}}, *sent)
		})
	}

	t.Run("manifest-generate-paths, path check fails for the first source and a later one has changed", func(t *testing.T) {
		app := newMultiSourceApp(v1alpha1.ApplicationSources{
			{RepoURL: "https://github.com/argoproj/argocd-example-apps.git", Path: "some/path", TargetRevision: "HEAD"},
			{RepoURL: "https://github.com/argoproj/argocd-example-apps-fake.git", Path: "some/other/path", TargetRevision: "HEAD"},
		}, []string{revA, revB}, []string{revB, revC})
		data := &fakeData{hasPathChanges: func(req *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
			if req.SinceRevision == revA {
				return nil, fmt.Errorf("unable to fetch synced revision %s", req.SinceRevision)
			}
			return &apiclient.HasPathChangesResponse{Changed: req.SinceRevision == revB && req.Revision == revC}, nil
		}}
		sent := pathsSent(data)

		app = autoSyncAfterCompare(t, app, data, revB, revC)
		requireFullSyncToRevisions(t, app, revB, revC)
		assert.Equal(t, [][]string{{"some/path"}, {"some/other/path"}}, *sent)
	})

	for _, annotated := range []bool{false, true} {
		t.Run(fmt.Sprintf("only a ref source moved, manifest-generate-paths=%v", annotated), func(t *testing.T) {
			// Without the annotation, change detection cannot rule out a change for a source that reads a ref, so
			// the revisions are compared. With it, the comparison with the last sync skips the ref source (#31895).
			app := newMultiSourceApp(v1alpha1.ApplicationSources{
				{RepoURL: "https://github.com/argoproj/argocd-example-apps.git", TargetRevision: "HEAD", Ref: "values"},
				{RepoURL: "https://charts.example.com", Chart: "my-chart", TargetRevision: "1.2.3", Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/values.yaml"}}},
			}, []string{revA, "1.2.3"}, []string{revB, "1.2.3"})
			if !annotated {
				app.SetAnnotations(nil)
			}
			data := &fakeData{
				updateRevisionForPaths: func(req *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error) {
					return &apiclient.UpdateRevisionForPathsResponse{Revision: req.Revision, Changes: req.SyncedRefSources["$values"].TargetRevision == revA}, nil
				},
				hasPathChanges: func(_ *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
					return &apiclient.HasPathChangesResponse{Changed: true}, nil
				},
			}
			sent := pathsSent(data)

			app = autoSyncAfterCompare(t, app, data, "HEAD", "1.2.3")
			if annotated {
				assert.Nil(t, app.Operation)
			} else {
				requireFullSyncToRevisions(t, app, revB, "1.2.3")
			}
			assert.Empty(t, *sent)
		})
	}

	t.Run("manifest-generate-paths, repo server unreachable for a git source before a Helm source with a new version", func(t *testing.T) {
		app := newMultiSourceApp(v1alpha1.ApplicationSources{
			{RepoURL: "https://github.com/argoproj/argocd-example-apps.git", Path: "some/path", TargetRevision: "HEAD"},
			{RepoURL: "https://charts.example.com", Chart: "my-chart", TargetRevision: "*"},
		}, []string{revA, "1.2.3"}, []string{revB, "1.2.4"})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		ctrl.repoClientset = &mockrepoclient.FailingRepoClientset{Err: errors.New("connection refused")}

		cond, _ := ctrl.autoSync(t.Context(), app, &app.Status.Sync, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, false)
		require.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		requireFullSyncToRevisions(t, app, revB, "1.2.4")
	})

	t.Run("manifest-generate-paths, CompareWithRecent after a failed comparison", func(t *testing.T) {
		// A failed comparison stores the unresolved target revision.
		app := newFakeApp()
		app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
		storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeUnknown, Revision: "HEAD"})
		data := changedPaths()
		sent := pathsSent(data)
		data.apps = []runtime.Object{app}
		data.manifestResponse = &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revB}
		ctrl := newFakeController(t.Context(), data, nil)

		_, manifests, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, "", []string{app.Status.Sync.Revision}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
		require.NoError(t, err)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: manifests[0].Revision}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, revisionsMayHaveChanges)
		require.Nil(t, cond)

		app, err = ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		requireFullSyncTo(t, app, revB)
		assert.Equal(t, [][]string{{"some/path"}}, *sent)
	})

	t.Run("manifest-generate-paths, drift without relevant commits since the last sync", func(t *testing.T) {
		app := newFakeApp()
		app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)

		data := noChangedPaths()
		sent := pathsSent(data)

		app = compareThenAutoSync(t, app, "HEAD", data)
		assert.Nil(t, app.Operation)
		assert.Equal(t, [][]string{{"some/path"}}, *sent)
	})

	t.Run("manifest-generate-paths, drift after a dry run to an older revision", func(t *testing.T) {
		app := newFakeApp()
		app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
		app.Status.OperationState.Operation.Sync = &v1alpha1.SyncOperation{Revision: revA, DryRun: true}

		app = compareThenAutoSync(t, app, "HEAD", changedPaths())
		assert.Nil(t, app.Operation)
	})

	t.Run("manifest-generate-paths, drift after the last synced commit was force-pushed away", func(t *testing.T) {
		app := newFakeApp()
		app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)

		data := noChangedPaths()
		data.hasPathChanges = func(req *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
			return nil, fmt.Errorf("unable to fetch synced revision %s", req.SinceRevision)
		}
		sent := pathsSent(data)
		app = compareThenAutoSync(t, app, "HEAD", data)
		assert.Nil(t, app.Operation)
		assert.Equal(t, [][]string{{"some/path"}}, *sent)
	})

	for _, pin := range []string{revA[:7], strings.ToUpper(revA)} {
		t.Run("drift with the target revision pinned to "+pin, func(t *testing.T) {
			// A manifest cache hit returns the pinned spelling; the last sync recorded the full lowercase SHA.
			app := newFakeApp()
			app.Spec.Source.TargetRevision = pin
			app.Status.OperationState.SyncResult.Source.TargetRevision = pin
			app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
			storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: pin})
			ctrl := newFakeController(t.Context(), &fakeData{
				apps:             []runtime.Object{app},
				manifestResponse: &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: pin},
			}, nil)

			_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, "", []string{pin}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
			require.NoError(t, err)
			cond, _ := ctrl.autoSync(t.Context(), app, &app.Status.Sync, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, revisionsMayHaveChanges)
			require.Nil(t, cond)

			app, err = ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Nil(t, app.Operation)
		})
	}

	t.Run("last sync recorded an unresolved revision", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
		// A sync that failed before resolving its revision records the target revision.
		app.Status.OperationState.SyncResult.Revision = "HEAD"
		storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revB})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		cond, _ := ctrl.autoSync(t.Context(), app, &app.Status.Sync, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, false)
		require.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	t.Run("manifest-generate-paths, a sync to the compared commit finished during the refresh", func(t *testing.T) {
		app := newFakeApp()
		app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
		app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
		storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revB})

		// The refresh works from this snapshot, while the stored app already records the finished sync to revB.
		synced := app.DeepCopy()
		synced.Status.OperationState.SyncResult.Revision = revB
		synced.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
		data := changedPaths()
		sent := pathsSent(data)
		data.apps = []runtime.Object{synced}
		data.manifestResponse = &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revB}
		ctrl := newFakeController(t.Context(), data, nil)

		_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, "", []string{"HEAD"}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
		require.NoError(t, err)
		cond, _ := ctrl.autoSync(t.Context(), app, &app.Status.Sync, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, revisionsMayHaveChanges)
		require.Nil(t, cond)

		stored, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, stored.Operation)
		assert.Equal(t, [][]string{{"some/path"}}, *sent)
	})

	for _, annotated := range []bool{false, true} {
		t.Run(fmt.Sprintf("CompareWithRecent of a commit resolved before a newer manual sync, manifest-generate-paths=%v", annotated), func(t *testing.T) {
			// The manual sync deployed revC, and the refresh after it failed, so the stored comparison is still revB.
			app := newFakeApp()
			data := &fakeData{}
			hasPathChangesCalls := 0
			if annotated {
				app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
				data.hasPathChanges = func(req *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
					hasPathChangesCalls++
					return &apiclient.HasPathChangesResponse{Changed: req.SinceRevision != req.Revision}, nil
				}
			}
			app.Spec.Source.TargetRevision = "HEAD"
			app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
			app.Status.OperationState.Operation.InitiatedBy = v1alpha1.OperationInitiator{Username: "admin"}
			app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
			app.Status.OperationState.SyncResult.Revision = revC
			app.Status.ReconciledAt = new(metav1.NewTime(app.Status.OperationState.StartedAt.Add(-time.Minute)))
			app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revB}

			app = autoSyncAfterCompare(t, app, data, revB)
			assert.Nil(t, app.Operation)
			assert.Zero(t, hasPathChangesCalls)
		})
	}

	for _, tc := range []struct {
		name                 string
		annotated            bool
		lastSynced, compared string
		oci                  bool
		expectSync           bool
	}{
		// All-digit chart versions also look like short SHAs; one being a prefix of the other must not make them equal.
		{name: "prefixed all-digit version", lastSynced: "1234567", compared: "12345678", expectSync: true},
		{name: "prefixed all-digit version, manifest-generate-paths", annotated: true, lastSynced: "1234567", compared: "12345678", expectSync: true},
		{name: "new version, manifest-generate-paths", annotated: true, lastSynced: "1.2.3", compared: "1.2.4", expectSync: true},
		{name: "same version, manifest-generate-paths", annotated: true, lastSynced: "1.2.3", compared: "1.2.3", expectSync: false},
		{name: "new digest, manifest-generate-paths", oci: true, annotated: true, lastSynced: "sha256:" + strings.Repeat("a", 64), compared: "sha256:" + strings.Repeat("b", 64), expectSync: true},
	} {
		source := v1alpha1.ApplicationSource{RepoURL: "https://charts.example.com", Chart: "my-chart", TargetRevision: "*"}
		kind := "Helm"
		if tc.oci {
			source = v1alpha1.ApplicationSource{RepoURL: "oci://registry.example.com/manifests", Path: ".", TargetRevision: "latest"}
			kind = "OCI"
		}
		t.Run(kind+" "+tc.name, func(t *testing.T) {
			app := newFakeApp()
			if tc.annotated {
				app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
			}
			app.Spec.Source = &source
			app.Spec.SyncPolicy.Automated.SelfHeal = new(false)
			app.Status.OperationState.SyncResult.Source = source
			app.Status.OperationState.SyncResult.Revision = tc.lastSynced
			storeComparison(app, v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: tc.compared})
			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

			cond, _ := ctrl.autoSync(t.Context(), app, &app.Status.Sync, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, false)
			require.Nil(t, cond)
			app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if tc.expectSync {
				requireFullSyncTo(t, app, tc.compared)
			} else {
				assert.Nil(t, app.Operation)
			}
		})
	}
}

func TestAutoSyncNotAllowEmpty(t *testing.T) {
	app := newFakeApp()
	app.Spec.SyncPolicy.Automated.Prune = new(true)
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	syncStatus := v1alpha1.SyncStatus{
		Status:   v1alpha1.SyncStatusCodeOutOfSync,
		Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{}, true)
	assert.NotNil(t, cond)
}

func TestAutoSyncAllowEmpty(t *testing.T) {
	app := newFakeApp()
	app.Spec.SyncPolicy.Automated.Prune = new(true)
	app.Spec.SyncPolicy.Automated.AllowEmpty = new(true)
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	syncStatus := v1alpha1.SyncStatus{
		Status:   v1alpha1.SyncStatusCodeOutOfSync,
		Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{}, true)
	assert.Nil(t, cond)
}

func TestSkipAutoSync(t *testing.T) {
	// Verify we skip when we previously synced to it in our most recent history
	// Set current to 'aaaaa', desired to 'aaaa' and mark system OutOfSync
	t.Run("PreviouslySyncedToRevision", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	// Verify we skip when we are already Synced (even if revision is different)
	t.Run("AlreadyInSyncedState", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeSynced,
			Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	// Verify we skip when auto-sync is disabled
	t.Run("AutoSyncIsDisabled", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.SyncPolicy = nil
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	// Verify we skip when auto-sync is disabled
	t.Run("AutoSyncEnableFieldIsSetFalse", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.SyncPolicy.Automated = &v1alpha1.SyncPolicyAutomated{Enabled: new(false)}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	// Verify we skip when application is marked for deletion
	t.Run("ApplicationIsMarkedForDeletion", func(t *testing.T) {
		app := newFakeApp()
		now := metav1.Now()
		app.DeletionTimestamp = &now
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	// Verify we skip when previous sync attempt failed and return error condition
	// Set current to 'aaaaa', desired to 'bbbbb' and add 'bbbbb' to failure history
	t.Run("PreviousSyncAttemptFailed", func(t *testing.T) {
		app := newFakeApp()
		app.Status.OperationState = &v1alpha1.OperationState{
			Operation: v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{},
			},
			Phase: synccommon.OperationFailed,
			SyncResult: &v1alpha1.SyncOperationResult{
				Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				Source:   *app.Spec.Source.DeepCopy(),
			},
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
		assert.NotNil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	t.Run("PreviousSyncAttemptError", func(t *testing.T) {
		app := newFakeApp()
		app.Status.OperationState = &v1alpha1.OperationState{
			Operation: v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{},
			},
			Phase: synccommon.OperationError,
			SyncResult: &v1alpha1.SyncOperationResult{
				Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				Source:   *app.Spec.Source.DeepCopy(),
			},
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
		assert.NotNil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})

	t.Run("NeedsToPruneResourcesOnlyButAutomatedPruneDisabled", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{
			{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync, RequiresPruning: true},
		}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Nil(t, app.Operation)
	})
}

// TestAutoSyncIndicateError verifies we skip auto-sync and return error condition if previous sync failed
func TestAutoSyncIndicateError(t *testing.T) {
	app := newFakeApp()
	app.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{
		Parameters: []v1alpha1.HelmParameter{
			{
				Name:  "a",
				Value: "1",
			},
		},
	}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	syncStatus := v1alpha1.SyncStatus{
		Status:   v1alpha1.SyncStatusCodeOutOfSync,
		Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	app.Status.OperationState = &v1alpha1.OperationState{
		Operation: v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{
				Source: app.Spec.Source.DeepCopy(),
			},
		},
		Phase: synccommon.OperationFailed,
		SyncResult: &v1alpha1.SyncOperationResult{
			Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Source:   *app.Spec.Source.DeepCopy(),
		},
	}
	cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
	assert.NotNil(t, cond)
	app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Nil(t, app.Operation)
}

func TestAutoSyncRollbackAware(t *testing.T) {
	const badRevision = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const fixedRevision = "cccccccccccccccccccccccccccccccccccccccc"
	outOfSyncResources := []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}
	globalOn := map[string]string{"application.rollbackAwareAutoSyncEnabled": "true"}

	getApp := func(t *testing.T, ctrl *ApplicationController) *v1alpha1.Application {
		t.Helper()
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		return app
	}

	t.Run("pauses auto-sync while the desired revision is the rolled-back one", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Contains(t, cond.Message, badRevision)
		assert.Nil(t, getApp(t, ctrl).Operation)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision, "record must survive while the revision is still desired")
	})

	t.Run("clears the record and syncs once the desired revision moves on", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: fixedRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevision, "stale record is cleared in place so the caller persists it")
		persisted := getApp(t, ctrl)
		require.NotNil(t, persisted.Operation)
		assert.Equal(t, fixedRevision, persisted.Operation.Sync.Revision)
	})

	t.Run("clears the record when a revert leaves the application Synced", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revision: fixedRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevision, "a Synced application must not keep a stale record")
		assert.Nil(t, getApp(t, ctrl).Operation, "a Synced application is never synced")
	})

	t.Run("keeps the record when the rolled-back revision still reports Synced", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond, "nothing to pause while the application is Synced")
		assert.Equal(t, badRevision, app.Status.RolledBackRevision, "a Synced comparison must not drop the record")
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("keeps pausing after a stale Synced comparison", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)

		stale := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revision: badRevision}
		_, _ = ctrl.autoSync(t.Context(), app, &stale, outOfSyncResources, true)

		fresh := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}
		cond, _ := ctrl.autoSync(t.Context(), app, &fresh, outOfSyncResources, true)

		require.NotNil(t, cond, "auto-sync must still pause on the rolled-back revision")
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Nil(t, getApp(t, ctrl).Operation, "the rolled-back revision must not be deployed again")
	})

	t.Run("keeps the record when the comparison reported no revision at all", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeUnknown}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision, "a failed comparison must not drop the record")
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("keeps the record when the comparison left the target revision unresolved", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Source.TargetRevision = "HEAD"
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeUnknown, Revision: "HEAD"}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision, "an unresolved revision is not a new revision")
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("keeps the record when the instance-wide setting cannot be read", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		broken := map[string]string{"application.rollbackAwareAutoSyncEnabled": "not-a-bool"}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: broken}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision)
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("an explicit per-app opt-out still wins when the setting cannot be read", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		app.Spec.SyncPolicy.Automated.RollbackAware = new(false)
		broken := map[string]string{"application.rollbackAwareAutoSyncEnabled": "not-a-bool"}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: broken}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.NotNil(t, getApp(t, ctrl).Operation)
	})

	t.Run("does not sync an OutOfSync application with an unknown desired revision", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision)
		assert.Nil(t, getApp(t, ctrl).Operation, "an empty revision resolves back to the rolled-back revision")
	})

	t.Run("multi-source keeps the record when the comparison reported no revisions", func(t *testing.T) {
		app := newFakeMultiSourceApp()
		app.Status.RolledBackRevisions = []string{"b1", "b2", "b3"}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeUnknown}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Equal(t, []string{"b1", "b2", "b3"}, app.Status.RolledBackRevisions, "a failed comparison must not drop the record")
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("ignores the record when the feature is disabled", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.NotNil(t, getApp(t, ctrl).Operation)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision, "a disabled feature never touches the record")
	})

	t.Run("per-application opt-in works without the instance-wide setting", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.SyncPolicy.Automated.RollbackAware = new(true)
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("per-application opt-out overrides the instance-wide setting", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.SyncPolicy.Automated.RollbackAware = new(false)
		app.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.NotNil(t, getApp(t, ctrl).Operation)
	})

	t.Run("does nothing when no revision was rolled back", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.NotNil(t, getApp(t, ctrl).Operation)
	})

	t.Run("pauses when the rollback lands after the application was read", func(t *testing.T) {
		stale := newFakeApp()
		persisted := stale.DeepCopy()
		persisted.Status.RolledBackRevision = badRevision
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{persisted}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), stale, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Nil(t, getApp(t, ctrl).Operation, "a rollback recorded after the refresh started must still pause auto-sync")
	})

	t.Run("syncs when a rollback recorded after the application was read no longer matches the desired revision", func(t *testing.T) {
		stale := newFakeApp()
		persisted := stale.DeepCopy()
		persisted.Status.RolledBackRevision = "older-revision"
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{persisted}, configMapData: globalOn}, nil)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), stale, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.NotNil(t, getApp(t, ctrl).Operation)
	})

	t.Run("multi-source pauses only while every desired revision matches", func(t *testing.T) {
		app := newFakeMultiSourceApp()
		app.Status.RolledBackRevisions = []string{"b1", "b2", "b3"}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)

		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{"b1", "b2", "b3"}}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)
		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Nil(t, getApp(t, ctrl).Operation)

		syncStatus = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{"b1", "c2", "b3"}}
		cond, _ = ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)
		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevisions)
		assert.NotNil(t, getApp(t, ctrl).Operation)
	})
}

func TestAutoSyncRollbackAwareResumeCode(t *testing.T) {
	const badRevision = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const newRevision = "cccccccccccccccccccccccccccccccccccccccc"
	const resumeCode = "k3v9x2m7q4t8w1zp"
	const trailer = "Argocd-Resume: " + resumeCode
	outOfSyncResources := []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}
	globalOn := map[string]string{"application.rollbackAwareAutoSyncEnabled": "true"}

	getApp := func(t *testing.T, ctrl *ApplicationController) *v1alpha1.Application {
		t.Helper()
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		return app
	}
	newPausedApp := func() *v1alpha1.Application {
		app := newFakeApp()
		app.Status.RolledBackRevision = badRevision
		app.Status.AutoSyncResumeCode = resumeCode
		return app
	}
	newController := func(t *testing.T, app *v1alpha1.Application) (*ApplicationController, *mockrepoclient.RepoServerServiceClient) {
		t.Helper()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, configMapData: globalOn}, nil)
		repoClient := ctrl.repoClientset.(*mockrepoclient.Clientset).RepoServerServiceClient.(*mockrepoclient.RepoServerServiceClient)
		return ctrl, repoClient
	}
	searches := func(since, revision string) any {
		return mock.MatchedBy(func(req *apiclient.FindCommitWithTrailerRequest) bool {
			return req.SinceRevision == since && req.Revision == revision && req.Key == "Argocd-Resume" && req.Value == resumeCode
		})
	}

	t.Run("the pause names the trailer while the desired revision is the rolled back one", func(t *testing.T) {
		app := newPausedApp()
		ctrl, _ := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: badRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Contains(t, cond.Message, trailer)
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("stays paused on a new revision when no commit carries the code", func(t *testing.T) {
		app := newPausedApp()
		ctrl, repoClient := newController(t, app)
		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(badRevision, newRevision)).
			Return(&apiclient.FindCommitWithTrailerResponse{}, nil).Once()
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Contains(t, cond.Message, badRevision)
		assert.Contains(t, cond.Message, trailer)
		assert.Nil(t, getApp(t, ctrl).Operation)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision)
		assert.Equal(t, resumeCode, app.Status.AutoSyncResumeCode)
		repoClient.AssertExpectations(t)
	})

	t.Run("resumes once a commit carries the code", func(t *testing.T) {
		app := newPausedApp()
		ctrl, repoClient := newController(t, app)
		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(badRevision, newRevision)).
			Return(&apiclient.FindCommitWithTrailerResponse{Revision: newRevision}, nil).Once()
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevision)
		assert.Empty(t, app.Status.AutoSyncResumeCode)
		persisted := getApp(t, ctrl)
		require.NotNil(t, persisted.Operation)
		assert.Equal(t, newRevision, persisted.Operation.Sync.Revision)
	})

	t.Run("stays paused when the commits cannot be searched", func(t *testing.T) {
		app := newPausedApp()
		ctrl, repoClient := newController(t, app)
		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, mock.Anything).Return(nil, errors.New("revision not found")).Once()
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Nil(t, getApp(t, ctrl).Operation)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision)
		assert.Equal(t, resumeCode, app.Status.AutoSyncResumeCode)
	})

	t.Run("a new revision that is Synced clears the record without the code", func(t *testing.T) {
		app := newPausedApp()
		ctrl, _ := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, nil, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevision)
		assert.Empty(t, app.Status.AutoSyncResumeCode)
		assert.Nil(t, getApp(t, ctrl).Operation)
	})

	t.Run("a Helm chart source resumes on any new revision", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Source.Path = ""
		app.Spec.Source.Chart = "guestbook"
		app.Status.RolledBackRevision = "1.0.1"
		app.Status.AutoSyncResumeCode = resumeCode
		ctrl, _ := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: "1.0.1"}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)
		require.NotNil(t, cond)
		assert.Contains(t, cond.Message, "waiting for a new revision")
		assert.NotContains(t, cond.Message, resumeCode)

		syncStatus = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: "1.0.2"}
		cond, _ = ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)
		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevision)
		assert.Empty(t, app.Status.AutoSyncResumeCode)
		assert.NotNil(t, getApp(t, ctrl).Operation)
	})

	newPausedHydratorApp := func() *v1alpha1.Application {
		app := newPausedApp()
		app.Status.AutoSyncResumeCode = ""
		app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
			DrySource:  v1alpha1.DrySource{RepoURL: app.Spec.Source.RepoURL, TargetRevision: "HEAD", Path: "some/path"},
			SyncSource: v1alpha1.SyncSource{TargetBranch: "env/test", Path: "some/path"},
		}
		app.Spec.Source = nil
		return app
	}
	comparesSyncPath := func(since, revision string) any {
		return mock.MatchedBy(func(req *apiclient.HasPathChangesRequest) bool {
			return req.SinceRevision == since && req.Revision == revision && slices.Equal(req.Paths, []string{"some/path"})
		})
	}

	t.Run("a source hydrator application stays paused when the new revision leaves its sync path unchanged", func(t *testing.T) {
		app := newPausedHydratorApp()
		ctrl, repoClient := newController(t, app)
		repoClient.EXPECT().HasPathChanges(mock.Anything, comparesSyncPath(badRevision, newRevision)).
			Return(&apiclient.HasPathChangesResponse{}, nil).Once()
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Contains(t, cond.Message, `a new revision that changes path "some/path"`)
		assert.Nil(t, getApp(t, ctrl).Operation)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision)
		repoClient.AssertExpectations(t)
		repoClient.AssertNotCalled(t, "FindCommitWithTrailer", mock.Anything, mock.Anything)
	})

	t.Run("a source hydrator application resumes when the new revision changes its sync path", func(t *testing.T) {
		app := newPausedHydratorApp()
		ctrl, repoClient := newController(t, app)
		repoClient.EXPECT().HasPathChanges(mock.Anything, comparesSyncPath(badRevision, newRevision)).
			Return(&apiclient.HasPathChangesResponse{Changed: true}, nil).Once()
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevision)
		persisted := getApp(t, ctrl)
		require.NotNil(t, persisted.Operation)
		assert.Equal(t, newRevision, persisted.Operation.Sync.Revision)
		repoClient.AssertExpectations(t)
	})

	t.Run("a source hydrator application stays paused when the revisions cannot be compared", func(t *testing.T) {
		app := newPausedHydratorApp()
		ctrl, repoClient := newController(t, app)
		repoClient.EXPECT().HasPathChanges(mock.Anything, mock.Anything).Return(nil, errors.New("revision not found")).Once()
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Nil(t, getApp(t, ctrl).Operation)
		assert.Equal(t, badRevision, app.Status.RolledBackRevision)
		repoClient.AssertExpectations(t)
	})

	t.Run("a source hydrator application resumes without comparing when the rollback was recorded for multiple sources", func(t *testing.T) {
		app := newPausedHydratorApp()
		app.Status.RolledBackRevision = ""
		app.Status.RolledBackRevisions = []string{badRevision, "2222222222222222222222222222222222222222"}
		ctrl, repoClient := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newRevision}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevisions)
		assert.NotNil(t, getApp(t, ctrl).Operation)
		repoClient.AssertNotCalled(t, "HasPathChanges", mock.Anything, mock.Anything)
	})

	t.Run("multi-source searches every changed source and resumes on the first match", func(t *testing.T) {
		const bad2 = "2222222222222222222222222222222222222222"
		const bad3 = "3333333333333333333333333333333333333333"
		const new2 = "4444444444444444444444444444444444444444"
		const new3 = "5555555555555555555555555555555555555555"
		app := newFakeMultiSourceApp()
		app.Status.RolledBackRevisions = []string{badRevision, bad2, bad3}
		app.Status.AutoSyncResumeCode = resumeCode
		ctrl, repoClient := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{badRevision, new2, new3}}

		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(bad2, new2)).Return(&apiclient.FindCommitWithTrailerResponse{}, nil).Once()
		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(bad3, new3)).Return(&apiclient.FindCommitWithTrailerResponse{}, nil).Once()
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)
		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionAutoSyncPausedWarning, cond.Type)
		assert.Equal(t, []string{badRevision, bad2, bad3}, app.Status.RolledBackRevisions)
		assert.Nil(t, getApp(t, ctrl).Operation)

		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(bad2, new2)).Return(&apiclient.FindCommitWithTrailerResponse{}, nil).Once()
		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(bad3, new3)).Return(&apiclient.FindCommitWithTrailerResponse{Revision: new3}, nil).Once()
		cond, _ = ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)
		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevisions)
		assert.Empty(t, app.Status.AutoSyncResumeCode)
		assert.NotNil(t, getApp(t, ctrl).Operation)
		repoClient.AssertExpectations(t)
	})

	t.Run("multi-source resumes without the code when only a Helm chart source moves", func(t *testing.T) {
		const bad3 = "3333333333333333333333333333333333333333"
		app := newFakeMultiSourceApp()
		app.Spec.Sources[1].Path = ""
		app.Spec.Sources[1].Chart = "guestbook"
		app.Status.RolledBackRevisions = []string{badRevision, "1.0.1", bad3}
		app.Status.AutoSyncResumeCode = resumeCode
		ctrl, repoClient := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{badRevision, "1.0.2", bad3}}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevisions)
		assert.Empty(t, app.Status.AutoSyncResumeCode)
		assert.NotNil(t, getApp(t, ctrl).Operation)
		repoClient.AssertNotCalled(t, "FindCommitWithTrailer", mock.Anything, mock.Anything)
	})

	t.Run("multi-source resumes when one source matches although another cannot be searched", func(t *testing.T) {
		const bad2 = "2222222222222222222222222222222222222222"
		const bad3 = "3333333333333333333333333333333333333333"
		const new2 = "4444444444444444444444444444444444444444"
		const new3 = "5555555555555555555555555555555555555555"
		app := newFakeMultiSourceApp()
		app.Status.RolledBackRevisions = []string{badRevision, bad2, bad3}
		app.Status.AutoSyncResumeCode = resumeCode
		ctrl, repoClient := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{badRevision, new2, new3}}

		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(bad2, new2)).Return(nil, errors.New("revision not found")).Once()
		repoClient.EXPECT().FindCommitWithTrailer(mock.Anything, searches(bad3, new3)).Return(&apiclient.FindCommitWithTrailerResponse{Revision: new3}, nil).Once()
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevisions)
		assert.Empty(t, app.Status.AutoSyncResumeCode)
		assert.NotNil(t, getApp(t, ctrl).Operation)
		repoClient.AssertExpectations(t)
	})

	t.Run("multi-source resumes without the code when the number of sources changed after the rollback", func(t *testing.T) {
		const bad2 = "2222222222222222222222222222222222222222"
		const new2 = "4444444444444444444444444444444444444444"
		const new3 = "5555555555555555555555555555555555555555"
		app := newFakeMultiSourceApp()
		app.Status.RolledBackRevisions = []string{badRevision, bad2}
		app.Status.AutoSyncResumeCode = resumeCode
		ctrl, repoClient := newController(t, app)
		syncStatus := v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{badRevision, new2, new3}}

		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, outOfSyncResources, true)

		assert.Nil(t, cond)
		assert.Empty(t, app.Status.RolledBackRevisions)
		assert.Empty(t, app.Status.AutoSyncResumeCode)
		assert.NotNil(t, getApp(t, ctrl).Operation)
		repoClient.AssertNotCalled(t, "FindCommitWithTrailer", mock.Anything, mock.Anything)
	})
}

// TestAutoSyncParameterOverrides verifies we auto-sync if revision is same but parameter overrides are different
func TestAutoSyncParameterOverrides(t *testing.T) {
	t.Run("Single source", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{
			Parameters: []v1alpha1.HelmParameter{
				{
					Name:  "a",
					Value: "1",
				},
			},
		}
		app.Status.OperationState = &v1alpha1.OperationState{
			Operation: v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Source: &v1alpha1.ApplicationSource{
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:  "a",
									Value: "2", // this value changed
								},
							},
						},
					},
				},
			},
			Phase: synccommon.OperationFailed,
			SyncResult: &v1alpha1.SyncOperationResult{
				Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
		}
		syncStatus := v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeOutOfSync,
			Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, app.Operation)
	})

	t.Run("Multi sources", func(t *testing.T) {
		app := newFakeMultiSourceApp()
		app.Spec.Sources[0].Helm = &v1alpha1.ApplicationSourceHelm{
			Parameters: []v1alpha1.HelmParameter{
				{
					Name:  "a",
					Value: "1",
				},
			},
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		app.Status.OperationState.SyncResult.Revisions = []string{"z", "x", "v"}
		app.Status.OperationState.SyncResult.Sources[0].Helm = &v1alpha1.ApplicationSourceHelm{
			Parameters: []v1alpha1.HelmParameter{
				{
					Name:  "a",
					Value: "2", // this value changed
				},
			},
		}
		syncStatus := v1alpha1.SyncStatus{
			Status:    v1alpha1.SyncStatusCodeOutOfSync,
			Revisions: []string{"z", "x", "v"},
		}
		cond, _ := ctrl.autoSync(t.Context(), app, &syncStatus, []v1alpha1.ResourceStatus{{Name: "guestbook", Kind: kube.DeploymentKind, Status: v1alpha1.SyncStatusCodeOutOfSync}}, true)
		assert.Nil(t, cond)
		app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(test.FakeArgoCDNamespace).Get(t.Context(), "my-app", metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, app.Operation)
	})
}

// TestFinalizeAppDeletion verifies application deletion
func TestFinalizeAppDeletion(t *testing.T) {
	now := metav1.Now()
	defaultProj := v1alpha1.AppProject{
		Name:      "default",
		Namespace: test.FakeArgoCDNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos: []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{
				{
					Server:    "*",
					Namespace: "*",
				},
			},
		},
	}

	// Ensure app can be deleted cascading
	t.Run("CascadingDelete", func(t *testing.T) {
		app := newFakeApp()
		app.SetCascadedDeletion(v1alpha1.ResourcesFinalizerName)
		app.DeletionTimestamp = &now
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}, managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{}}, nil)
		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		assert.True(t, patched)
	})

	// Ensure any stray resources irregularly labeled with instance label of app are not deleted upon deleting,
	// when app project restriction is in place
	t.Run("ProjectRestrictionEnforced", func(t *testing.T) {
		restrictedProj := v1alpha1.AppProject{
			Name:      "restricted",
			Namespace: test.FakeArgoCDNamespace,
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Server:    "*",
						Namespace: "my-app",
					},
				},
			},
		}
		app := newFakeApp()
		app.SetCascadedDeletion(v1alpha1.ResourcesFinalizerName)
		app.DeletionTimestamp = &now
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		app.Spec.Project = "restricted"
		appObj := kube.MustToUnstructured(&app)
		cm := newFakeCM()
		strayObj := kube.MustToUnstructured(&cm)
		ctrl := newFakeController(t.Context(), &fakeData{
			apps: []runtime.Object{app, &defaultProj, &restrictedProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
				kube.GetResourceKey(appObj):   appObj,
				kube.GetResourceKey(strayObj): strayObj,
			},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		assert.True(t, patched)
		objsMap, err := ctrl.stateCache.GetManagedLiveObjs(&v1alpha1.Cluster{Server: "test", Name: "test"}, app, []*unstructured.Unstructured{})
		if err != nil {
			require.NoError(t, err)
		}
		// Managed objects must be empty
		assert.Empty(t, objsMap)

		// Loop through all deleted objects, ensure that test-cm is none of them
		for _, o := range ctrl.kubectl.(*MockKubectl).DeletedResources {
			assert.NotEqual(t, "test-cm", o.Name)
		}
	})

	t.Run("DeleteWithDestinationClusterName", func(t *testing.T) {
		app := newFakeAppWithDestName()
		app.SetCascadedDeletion(v1alpha1.ResourcesFinalizerName)
		app.DeletionTimestamp = &now
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}, managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{}}, nil)
		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		assert.True(t, patched)
	})

	// Create an Application with a cluster that doesn't exist
	// Ensure it can be deleted.
	t.Run("DeleteWithInvalidClusterName", func(t *testing.T) {
		appTemplate := newFakeAppWithDestName()

		testShouldDelete := func(app *v1alpha1.Application) {
			appObj := kube.MustToUnstructured(&app)
			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}, managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
				kube.GetResourceKey(appObj): appObj,
			}}, nil)

			fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
			// The embedded testing.Fake's RWMutex protects ReactionChain. Wrap the swap so it
			// does not race with informer-driven Patches reading the chain via Invokes: this
			// subtest's invalid Destination (name + server) makes the namespace indexer in
			// newApplicationInformerAndLister invoke setAppCondition → Patch concurrently.
			fakeAppCs.Lock()
			defaultReactor := fakeAppCs.ReactionChain[0]
			fakeAppCs.ReactionChain = nil
			fakeAppCs.Unlock()
			fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
				return defaultReactor.React(action)
			})
			err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
				return []*v1alpha1.Cluster{}, nil
			})
			require.NoError(t, err)
		}

		app1 := appTemplate.DeepCopy()
		app1.Spec.Destination.Server = "https://invalid"
		testShouldDelete(app1)

		app2 := appTemplate.DeepCopy()
		app2.Spec.Destination.Name = "invalid"
		testShouldDelete(app2)

		app3 := appTemplate.DeepCopy()
		app3.Spec.Destination.Name = "invalid"
		app3.Spec.Destination.Server = "https://invalid"
		testShouldDelete(app3)
	})

	t.Run("PreDelete_HookIsCreated", func(t *testing.T) {
		app := newFakeApp()
		app.SetPreDeleteFinalizer()
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{fakePreDeleteHook},
			}},
			apps:            []runtime.Object{app, &defaultProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		// finalizer is not deleted
		assert.False(t, patched)
		// pre-delete hook is created
		require.Len(t, ctrl.kubectl.(*MockKubectl).CreatedResources, 1)
		require.Equal(t, "pre-delete-hook", ctrl.kubectl.(*MockKubectl).CreatedResources[0].GetName())
	})

	t.Run("PreDelete_HookIsCreatedForLongAppName", func(t *testing.T) {
		// Regression test for https://github.com/argoproj/argo-cd/issues/27527.
		// When the app name (or instance name) exceeds Kubernetes' 63-character
		// label limit, the pre-delete hook must still be created with a
		// truncated app instance label so the API server doesn't reject it.
		app := newFakeApp()
		// 70-character name (7 over the 63-char label limit)
		app.Name = "this-application-name-is-deliberately-seventy-characters-long-12345678"
		app.SetPreDeleteFinalizer()
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{fakePreDeleteHook},
			}},
			apps:            []runtime.Object{app, &defaultProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{},
			// Force the tracking method that writes the app instance label so
			// we can assert truncation actually ran (the default tracking method
			// is annotation-only, which would skip the label entirely).
			configMapData: map[string]string{
				"application.resourceTrackingMethod": "annotation+label",
			},
		}, nil)

		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		// pre-delete hook is created and its instance label is truncated to
		// the 63-character limit
		require.Len(t, ctrl.kubectl.(*MockKubectl).CreatedResources, 1)
		createdHook := ctrl.kubectl.(*MockKubectl).CreatedResources[0]
		require.Equal(t, "pre-delete-hook", createdHook.GetName())
		labelVal := createdHook.GetLabels()[common.LabelKeyAppInstance]
		assert.LessOrEqual(t, len(labelVal), 63, "instance label must fit within Kubernetes' 63-character limit")
		assert.NotEmpty(t, labelVal)
		// The label value must be the truncated form of the app name (not the
		// untouched 70-char name), proving the truncation actually ran.
		assert.NotEqual(t, app.Name, labelVal)
		assert.True(t, strings.HasPrefix(app.Name, labelVal),
			"truncated label must be a prefix of the original app name, got %q", labelVal)
	})

	t.Run("PostDelete_HookIsCreated", func(t *testing.T) {
		app := newFakeApp()
		app.SetPostDeleteFinalizer()
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{fakePostDeleteHook},
			}},
			apps:            []runtime.Object{app, &defaultProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		// finalizer is not deleted
		assert.False(t, patched)
		// post-delete hook is created
		require.Len(t, ctrl.kubectl.(*MockKubectl).CreatedResources, 1)
		require.Equal(t, "post-delete-hook", ctrl.kubectl.(*MockKubectl).CreatedResources[0].GetName())
	})

	// The cases below reproduce a hook that an earlier finalization pass created
	// but the cluster cache has not observed (or never will): creating it again
	// returns AlreadyExists, and the controller has to read it back.
	deleteHookPhases := []struct {
		hookType     HookType
		manifest     string
		newHook      func() map[string]any
		running      func(*unstructured.Unstructured)
		succeeded    func(*unstructured.Unstructured)
		failed       func(*unstructured.Unstructured)
		setFinalizer func(*v1alpha1.Application)
	}{
		{
			hookType: PreDeleteHookType,
			manifest: fakePreDeleteHook,
			newHook:  newFakePreDeleteHook,
			running: func(u *unstructured.Unstructured) { // just created, not scheduled yet
				require.NoError(t, unstructured.SetNestedField(u.Object, "Pending", "status", "phase"))
			},
			succeeded: func(u *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(u.Object, "Succeeded", "status", "phase"))
			},
			failed: func(u *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(u.Object, "Failed", "status", "phase"))
			},
			setFinalizer: func(a *v1alpha1.Application) { a.SetPreDeleteFinalizer() },
		},
		{
			hookType: PostDeleteHookType,
			manifest: fakePostDeleteHook,
			newHook:  newFakePostDeleteHook,
			running:  func(*unstructured.Unstructured) {}, // a Job without conditions is progressing
			succeeded: func(u *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(u.Object, []any{map[string]any{"type": "Complete", "status": "True"}}, "status", "conditions"))
			},
			failed: func(u *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(u.Object, []any{map[string]any{"type": "Failed", "status": "True"}}, "status", "conditions"))
			},
			setFinalizer: func(a *v1alpha1.Application) { a.SetPostDeleteFinalizer() },
		},
	}

	for _, phase := range deleteHookPhases {
		newApp := func() *v1alpha1.Application {
			app := newFakeApp()
			phase.setFinalizer(app)
			app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
			return app
		}

		t.Run(string(phase.hookType)+"_HookAlreadyExistsIsJudgedByItsLiveState", func(t *testing.T) {
			tests := []struct {
				name        string
				state       func(*unstructured.Unstructured)
				expectPatch bool
				expectErr   string
			}{
				// Still running: the finalizer stays, so cascade deletion does not
				// remove the hook before it finishes. Before the fix the phase was
				// reported complete here.
				{name: "running", state: phase.running},
				// Finished: deletion proceeds even though the cache never saw it.
				{name: "succeeded", state: phase.succeeded, expectPatch: true},
				// Failed: deleted for a retry, like a failed hook from the cache.
				{name: "failed", state: phase.failed, expectErr: string(phase.hookType) + " hook(s) failed"},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					app := newApp()
					ctrl := newAlreadyExistsController(t, app, phase.manifest)
					existing := &unstructured.Unstructured{Object: phase.newHook()}
					require.NoError(t, setFakeAppInstance(t, ctrl, existing, app.InstanceName(test.FakeArgoCDNamespace)))
					tt.state(existing)
					ctrl.kubectl.(*MockKubectl).GetResourceResult = existing

					patched, err := finalizeAndCheckPatched(t, ctrl, app)
					if tt.expectErr != "" {
						require.ErrorContains(t, err, tt.expectErr)
						assert.Contains(t, ctrl.kubectl.(*MockKubectl).DeletedResources, kube.GetResourceKey(existing))
					} else {
						require.NoError(t, err)
					}
					assert.Equal(t, tt.expectPatch, patched)
				})
			}
		})

		t.Run(string(phase.hookType)+"_HookNameTakenBySomethingElseDoesNotBlockDeletion", func(t *testing.T) {
			// None of these will ever run as this application's hook, and none
			// show up in its cluster cache, so waiting would block deletion
			// forever. They are skipped and deletion proceeds.
			otherPhase := PostDeleteHookType
			if phase.hookType == PostDeleteHookType {
				otherPhase = PreDeleteHookType
			}
			tests := []struct {
				name     string
				existing func(t *testing.T, ctrl *ApplicationController, app *v1alpha1.Application) *unstructured.Unstructured
			}{
				{
					name: "another application's resource",
					existing: func(t *testing.T, ctrl *ApplicationController, _ *v1alpha1.Application) *unstructured.Unstructured {
						t.Helper()
						u := &unstructured.Unstructured{Object: phase.newHook()}
						require.NoError(t, setFakeAppInstance(t, ctrl, u, "some-other-app"))
						return u
					},
				},
				{
					name: "untracked resource",
					existing: func(*testing.T, *ApplicationController, *v1alpha1.Application) *unstructured.Unstructured {
						u := &unstructured.Unstructured{Object: phase.newHook()}
						u.SetLabels(nil)
						return u
					},
				},
				{
					// e.g. a resource turned into a hook in Git whose old object
					// was never pruned.
					name: "this application's resource, but not a hook of this phase",
					existing: func(t *testing.T, ctrl *ApplicationController, app *v1alpha1.Application) *unstructured.Unstructured {
						t.Helper()
						u := &unstructured.Unstructured{Object: phase.newHook()}
						require.NoError(t, setFakeAppInstance(t, ctrl, u, app.InstanceName(test.FakeArgoCDNamespace)))
						annotations := u.GetAnnotations() // keep the tracking annotation, if any
						annotations["argocd.argoproj.io/hook"] = string(otherPhase)
						u.SetAnnotations(annotations)
						return u
					},
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					app := newApp()
					ctrl := newAlreadyExistsController(t, app, phase.manifest)
					ctrl.kubectl.(*MockKubectl).GetResourceResult = tt.existing(t, ctrl, app)

					patched, err := finalizeAndCheckPatched(t, ctrl, app)
					require.NoError(t, err)
					assert.True(t, patched, "deletion must not wait on a resource that is not this application's hook")
				})
			}
		})

		t.Run(string(phase.hookType)+"_HookAlreadyExistsLookupWithoutAnObject", func(t *testing.T) {
			tests := []struct {
				name      string
				getErr    error
				expectErr string
			}{
				// Deleted between the create attempt and the lookup: the hook has
				// not run, so keep waiting and recreate it on the next pass.
				{name: "not found", getErr: apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "jobs"}, "hook")},
				// Nothing to inspect: no evidence the hook ran, keep waiting.
				{name: "no object returned"},
				// The state is unknown: fail the phase rather than guess.
				{name: "lookup fails", getErr: errors.New("connection refused"), expectErr: "failed to get existing " + string(phase.hookType) + " hook"},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					app := newApp()
					ctrl := newAlreadyExistsController(t, app, phase.manifest)
					ctrl.kubectl.(*MockKubectl).GetResourceError = tt.getErr

					patched, err := finalizeAndCheckPatched(t, ctrl, app)
					if tt.expectErr != "" {
						require.ErrorContains(t, err, tt.expectErr)
					} else {
						require.NoError(t, err)
					}
					assert.False(t, patched, "finalizer must stay while there is no evidence the hook ran")
				})
			}
		})
	}

	t.Run("PostDelete_HookIsCreatedForLongAppName", func(t *testing.T) {
		// Post-delete counterpart of PreDelete_HookIsCreatedForLongAppName; see
		// that test for the rationale.
		app := newFakeApp()
		app.Name = "this-application-name-is-deliberately-seventy-characters-long-12345678"
		app.SetPostDeleteFinalizer()
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{fakePostDeleteHook},
			}},
			apps:            []runtime.Object{app, &defaultProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{},
			configMapData: map[string]string{
				"application.resourceTrackingMethod": "annotation+label",
			},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		assert.False(t, patched, "finalizer must not be removed while hook is still pending")
		require.Len(t, ctrl.kubectl.(*MockKubectl).CreatedResources, 1)
		createdHook := ctrl.kubectl.(*MockKubectl).CreatedResources[0]
		require.Equal(t, "post-delete-hook", createdHook.GetName())
		labelVal := createdHook.GetLabels()[common.LabelKeyAppInstance]
		assert.LessOrEqual(t, len(labelVal), 63, "instance label must fit within Kubernetes' 63-character limit")
		assert.NotEmpty(t, labelVal)
		assert.NotEqual(t, app.Name, labelVal)
		assert.True(t, strings.HasPrefix(app.Name, labelVal),
			"truncated label must be a prefix of the original app name, got %q", labelVal)
	})

	t.Run("PreDelete_HookIsExecuted", func(t *testing.T) {
		app := newFakeApp()
		app.SetPreDeleteFinalizer()
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		liveHook := &unstructured.Unstructured{Object: newFakePreDeleteHook()}
		require.NoError(t, unstructured.SetNestedField(liveHook.Object, "Succeeded", "status", "phase"))
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{fakePreDeleteHook},
			}},
			apps: []runtime.Object{app, &defaultProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
				kube.GetResourceKey(liveHook): liveHook,
			},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		// finalizer is removed
		assert.True(t, patched)
	})

	t.Run("PostDelete_HookIsExecuted", func(t *testing.T) {
		app := newFakeApp()
		app.SetPostDeleteFinalizer()
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		liveHook := &unstructured.Unstructured{Object: newFakePostDeleteHook()}
		conditions := []any{
			map[string]any{
				"type":   "Complete",
				"status": "True",
			},
		}
		require.NoError(t, unstructured.SetNestedField(liveHook.Object, conditions, "status", "conditions"))
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{fakePostDeleteHook},
			}},
			apps: []runtime.Object{app, &defaultProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
				kube.GetResourceKey(liveHook): liveHook,
			},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		// finalizer is removed
		assert.True(t, patched)
	})

	t.Run("PostDelete_HookIsDeleted", func(t *testing.T) {
		app := newFakeApp()
		app.SetPostDeleteFinalizer("cleanup")
		app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
		liveRoleBinding := &unstructured.Unstructured{Object: newFakeRoleBinding()}
		liveRole := &unstructured.Unstructured{Object: newFakeRole()}
		liveServiceAccount := &unstructured.Unstructured{Object: newFakeServiceAccount()}
		liveHook := &unstructured.Unstructured{Object: newFakePostDeleteHook()}
		conditions := []any{
			map[string]any{
				"type":   "Complete",
				"status": "True",
			},
		}
		require.NoError(t, unstructured.SetNestedField(liveHook.Object, conditions, "status", "conditions"))
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{fakeRoleBinding, fakeRole, fakeServiceAccount, fakePostDeleteHook},
			}},
			apps: []runtime.Object{app, &defaultProj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
				kube.GetResourceKey(liveRoleBinding):    liveRoleBinding,
				kube.GetResourceKey(liveRole):           liveRole,
				kube.GetResourceKey(liveServiceAccount): liveServiceAccount,
				kube.GetResourceKey(liveHook):           liveHook,
			},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)
		// post-delete hooks are deleted
		require.Len(t, ctrl.kubectl.(*MockKubectl).DeletedResources, 4)
		deletedResources := []string{}
		for _, res := range ctrl.kubectl.(*MockKubectl).DeletedResources {
			deletedResources = append(deletedResources, res.Name)
		}
		expectedNames := []string{"hook-rolebinding", "hook-role", "hook-serviceaccount", "post-delete-hook"}
		require.ElementsMatch(t, expectedNames, deletedResources, "Deleted resources should match expected names")
		// finalizer is not removed
		assert.False(t, patched)
	})

	// Ensure cache is cleared using correct key (InstanceName) for apps in different namespace
	t.Run("MultiNamespaceCacheClear", func(t *testing.T) {
		// Create a project that allows apps from other-ns namespace
		multiNsProj := v1alpha1.AppProject{
			Name:      "default",
			Namespace: test.FakeArgoCDNamespace,
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Server:    "*",
						Namespace: "*",
					},
				},
				SourceNamespaces: []string{"other-ns"},
			},
		}
		app := newFakeApp()
		// Set app to a different namespace than controller namespace
		app.Namespace = "other-ns"
		app.DeletionTimestamp = &now
		ctrl := newFakeController(t.Context(), &fakeData{
			apps:                  []runtime.Object{app, &multiNsProj},
			managedLiveObjs:       map[kube.ResourceKey]*unstructured.Unstructured{},
			applicationNamespaces: []string{"other-ns"},
		}, nil)

		// Pre-populate cache with InstanceName key (simulating normal operation)
		instanceName := app.InstanceName(ctrl.namespace)
		assert.Equal(t, "other-ns_my-app", instanceName, "InstanceName should include namespace prefix")

		err := ctrl.cache.SetAppManagedResources(instanceName, []*v1alpha1.ResourceDiff{{Name: "test"}})
		require.NoError(t, err)
		err = ctrl.cache.SetAppResourcesTree(instanceName, &v1alpha1.ApplicationTree{Nodes: []v1alpha1.ResourceNode{{Name: "test"}}})
		require.NoError(t, err)

		// Verify cache is populated
		var managedResources []*v1alpha1.ResourceDiff
		err = ctrl.cache.GetAppManagedResources(instanceName, &managedResources)
		require.NoError(t, err)
		assert.Len(t, managedResources, 1)

		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return true, &v1alpha1.Application{}, nil
		})

		// Execute deletion
		err = ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		require.NoError(t, err)

		// Verify cache is cleared using InstanceName key
		err = ctrl.cache.GetAppManagedResources(instanceName, &managedResources)
		assert.ErrorIs(t, err, appstatecache.ErrCacheMiss, "Cache should be cleared for InstanceName key")
	})
}

// TestFinalizeAppDeletion_DeleteHookProjectRestriction verifies that PreDelete and
// PostDelete hooks are subject to the same AppProject destination and resource
// restrictions as the normal sync path. A tenant with Git write access must not be
// able to escape their AppProject boundary by defining a delete hook that targets a
// forbidden namespace or a disallowed group/kind.
func TestFinalizeAppDeletion_DeleteHookProjectRestriction(t *testing.T) {
	now := metav1.Now()

	// restrictedProj permits only the app's own destination namespace.
	newRestrictedProj := func() *v1alpha1.AppProject {
		return &v1alpha1.AppProject{
			Name:      "restricted",
			Namespace: test.FakeArgoCDNamespace,
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{Server: "*", Namespace: test.FakeDestNamespace},
				},
			},
		}
	}

	newRestrictedApp := func() *v1alpha1.Application {
		app := newFakeApp()
		app.Spec.Project = "restricted"
		app.Spec.Destination.Namespace = test.FakeDestNamespace
		app.DeletionTimestamp = &now
		return app
	}

	// runDeletion wires up a controller for the given hook manifest and returns the
	// resources the controller attempted to create, whether the finalizer was removed
	// (patched), and the error from finalizeApplicationDeletion.
	runDeletion := func(t *testing.T, app *v1alpha1.Application, proj *v1alpha1.AppProject, hookManifest string) ([]*unstructured.Unstructured, bool, error) {
		t.Helper()
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{hookManifest},
			}},
			apps:            []runtime.Object{app, proj},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{},
		}, nil)

		patched := false
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		defaultReactor := fakeAppCs.ReactionChain[0]
		fakeAppCs.ReactionChain = nil
		fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return defaultReactor.React(action)
		})
		fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			return true, &v1alpha1.Application{}, nil
		})
		err := ctrl.finalizeApplicationDeletion(t.Context(), app, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})
		return ctrl.kubectl.(*MockKubectl).CreatedResources, patched, err
	}

	t.Run("PreDelete_ForbiddenNamespace_Rejected", func(t *testing.T) {
		app := newRestrictedApp()
		app.SetPreDeleteFinalizer()
		created, patched, err := runDeletion(t, app, newRestrictedProj(), fakePreDeleteHookForbiddenNamespace)
		require.Error(t, err, "deletion must fail hard when a PreDelete hook targets a forbidden namespace")
		assert.Empty(t, created, "forbidden PreDelete hook must not be created")
		assert.False(t, patched, "finalizer must not be removed when hook creation is rejected")
	})

	t.Run("PostDelete_ForbiddenNamespace_Rejected", func(t *testing.T) {
		app := newRestrictedApp()
		app.SetPostDeleteFinalizer()
		created, patched, err := runDeletion(t, app, newRestrictedProj(), fakePostDeleteHookForbiddenNamespace)
		require.Error(t, err, "deletion must fail hard when a PostDelete hook targets a forbidden namespace")
		assert.Empty(t, created, "forbidden PostDelete hook must not be created")
		assert.False(t, patched, "finalizer must not be removed when hook creation is rejected")
	})

	t.Run("PreDelete_ForbiddenGroupKind_Rejected", func(t *testing.T) {
		proj := newRestrictedProj()
		// Permit only ConfigMap; a Pod hook must be rejected on group/kind grounds
		// even though it lands in the permitted destination namespace.
		proj.Spec.NamespaceResourceWhitelist = []metav1.GroupKind{{Group: "", Kind: "ConfigMap"}}
		app := newRestrictedApp()
		app.SetPreDeleteFinalizer()
		created, patched, err := runDeletion(t, app, proj, fakePreDeleteHookForbiddenKind)
		require.Error(t, err, "deletion must fail hard when a PreDelete hook uses a disallowed group/kind")
		assert.Empty(t, created, "forbidden-kind PreDelete hook must not be created")
		assert.False(t, patched, "finalizer must not be removed when hook creation is rejected")
	})

	t.Run("PreDelete_Permitted_StillCreated", func(t *testing.T) {
		app := newRestrictedApp()
		app.SetPreDeleteFinalizer()
		created, patched, err := runDeletion(t, app, newRestrictedProj(), fakePreDeleteHookPermitted)
		require.NoError(t, err, "a permitted PreDelete hook must not be blocked")
		require.Len(t, created, 1, "permitted PreDelete hook must be created")
		assert.Equal(t, "pre-delete-hook", created[0].GetName())
		// hook is still progressing, so the finalizer must remain
		assert.False(t, patched)
	})
}

func TestFinalizeAppDeletionWithImpersonation(t *testing.T) {
	type fixture struct {
		application *v1alpha1.Application
		controller  *ApplicationController
	}

	setup := func(destinationNamespace, serviceAccountName string) *fixture {
		app := newFakeApp()
		app.Status.OperationState = nil
		app.Status.History = nil
		now := metav1.Now()
		app.DeletionTimestamp = &now

		project := &v1alpha1.AppProject{
			Namespace: test.FakeArgoCDNamespace,
			Name:      "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Server:    "*",
						Namespace: "*",
					},
				},
				DestinationServiceAccounts: []v1alpha1.ApplicationDestinationServiceAccount{
					{
						Server:                "https://localhost:6443",
						Namespace:             destinationNamespace,
						DefaultServiceAccount: serviceAccountName,
					},
				},
			},
		}

		additionalObjs := []runtime.Object{}
		if serviceAccountName != "" {
			syncServiceAccount := &corev1.ServiceAccount{
				Name:      serviceAccountName,
				Namespace: test.FakeDestNamespace,
			}
			additionalObjs = append(additionalObjs, syncServiceAccount)
		}

		data := fakeData{
			apps: []runtime.Object{app, project},
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    "https://localhost:6443",
				Revision:  "abc123",
			},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{},
			configMapData: map[string]string{
				"application.sync.impersonation.enabled": strconv.FormatBool(true),
			},
			additionalObjs: additionalObjs,
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		return &fixture{
			application: app,
			controller:  ctrl,
		}
	}

	t.Run("no matching impersonation service account is configured", func(t *testing.T) {
		// given impersonation is enabled but no matching service account exists
		f := setup(test.FakeDestNamespace, "")

		// when
		err := f.controller.finalizeApplicationDeletion(t.Context(), f.application, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})

		// then deletion should fail due to impersonation error
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error deriving service account to impersonate")
	})

	t.Run("valid impersonation service account is configured", func(t *testing.T) {
		// given impersonation is enabled with valid service account
		f := setup(test.FakeDestNamespace, "test-sa")

		// when
		err := f.controller.finalizeApplicationDeletion(t.Context(), f.application, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})

		// then deletion should succeed
		require.NoError(t, err)
	})

	t.Run("invalid application destination cluster", func(t *testing.T) {
		// given impersonation is enabled but destination cluster does not exist
		f := setup(test.FakeDestNamespace, "test-sa")
		f.application.Spec.Destination.Server = "https://invalid-cluster:6443"
		f.application.Spec.Destination.Name = "invalid"

		// when
		err := f.controller.finalizeApplicationDeletion(t.Context(), f.application, func(_ string) ([]*v1alpha1.Cluster, error) {
			return []*v1alpha1.Cluster{}, nil
		})

		// then deletion should still succeed by removing finalizers
		require.NoError(t, err)
	})
}

// TestNormalizeApplication verifies we normalize an application during reconciliation
func TestNormalizeApplication(t *testing.T) {
	defaultProj := v1alpha1.AppProject{
		Name:      "default",
		Namespace: test.FakeArgoCDNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos: []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{
				{
					Server:    "*",
					Namespace: "*",
				},
			},
		},
	}
	app := newFakeApp()
	app.Spec.Project = ""
	app.Spec.Source.Kustomize = &v1alpha1.ApplicationSourceKustomize{NamePrefix: "foo-"}
	data := fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}

	{
		// Verify we normalize the app because project is missing
		ctrl := newFakeController(t.Context(), &data, nil)
		key, _ := cache.MetaNamespaceKeyFunc(app)
		ctrl.appRefreshQueue.AddRateLimited(key)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.ReactionChain = nil
		normalized := false
		fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			if patchAction, ok := action.(kubetesting.PatchAction); ok {
				if string(patchAction.GetPatch()) == `{"spec":{"project":"default"}}` {
					normalized = true
				}
			}
			return true, &v1alpha1.Application{}, nil
		})
		ctrl.processAppRefreshQueueItem()
		assert.True(t, normalized)
	}

	{
		// Verify we don't unnecessarily normalize app when project is set
		app.Spec.Project = "default"
		data.apps[0] = app
		ctrl := newFakeController(t.Context(), &data, nil)
		key, _ := cache.MetaNamespaceKeyFunc(app)
		ctrl.appRefreshQueue.AddRateLimited(key)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.ReactionChain = nil
		normalized := false
		fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			if patchAction, ok := action.(kubetesting.PatchAction); ok {
				if string(patchAction.GetPatch()) == `{"spec":{"project":"default"},"status":{"sync":{"comparedTo":{"destination":{},"source":{"repoURL":""}}}}}` {
					normalized = true
				}
			}
			return true, &v1alpha1.Application{}, nil
		})
		ctrl.processAppRefreshQueueItem()
		assert.False(t, normalized)
	}
}

// TestNormalizeApplicationPatchesSpecOnly covers a spec that normalizes and one that is already
// normalized, on an application carrying a large status.
func TestNormalizeApplicationPatchesSpecOnly(t *testing.T) {
	testCases := []struct {
		name          string
		project       string
		expectedPatch string
	}{
		{
			name:          "missing project is normalized",
			project:       "",
			expectedPatch: `{"spec":{"project":"default"}}`,
		},
		{
			name:    "normalized spec is not patched",
			project: "default",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			app := newSyncedFakeApp(500)
			app.Spec.Project = tc.project
			proj := defaultProj.DeepCopy()
			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, proj}}, nil)

			var patches []string
			fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
			fakeAppCs.ReactionChain = nil
			fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
				patches = append(patches, string(action.(kubetesting.PatchAction).GetPatch()))
				return true, &v1alpha1.Application{}, nil
			})

			ctrl.normalizeApplication(app)

			if tc.expectedPatch == "" {
				assert.Empty(t, patches)
				return
			}
			assert.Equal(t, []string{tc.expectedPatch}, patches)
		})
	}
}

func TestHandleAppUpdated(t *testing.T) {
	app := newFakeApp()
	app.Spec.Destination.Namespace = test.FakeArgoCDNamespace
	app.Spec.Destination.Server = v1alpha1.KubernetesInternalAPIServerAddr
	proj := defaultProj.DeepCopy()
	proj.Spec.SourceNamespaces = []string{test.FakeArgoCDNamespace}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, proj}}, nil)

	ctrl.handleObjectUpdated(map[string]bool{app.InstanceName(ctrl.namespace): true}, kube.GetObjectRef(kube.MustToUnstructured(app)))
	isRequested, level := ctrl.isRefreshRequested(app.QualifiedName())
	assert.False(t, isRequested)
	assert.Equal(t, ComparisonWithNothing, level)

	ctrl.handleObjectUpdated(map[string]bool{app.InstanceName(ctrl.namespace): true}, corev1.ObjectReference{UID: "test", Kind: kube.DeploymentKind, Name: "test", Namespace: "default"})
	isRequested, level = ctrl.isRefreshRequested(app.QualifiedName())
	assert.True(t, isRequested)
	assert.Equal(t, CompareWithRecent, level)
}

func TestHandleManagedCRDUpdated(t *testing.T) {
	app := newFakeApp()
	app.Spec.Destination.Server = v1alpha1.KubernetesInternalAPIServerAddr
	app.Status.Resources = []v1alpha1.ResourceStatus{{Group: "apiextensions.k8s.io", Version: "v1", Kind: kube.CustomResourceDefinitionKind, Name: "dummies.argoproj.io"}}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}}, nil)

	objs, err := ctrl.appInformer.GetIndexer().ByIndex(statecache.ManagedCRDIndex, "dummies.argoproj.io")
	require.NoError(t, err)
	require.Len(t, objs, 1)

	ctrl.handleObjectUpdated(map[string]bool{app.QualifiedName(): true}, corev1.ObjectReference{APIVersion: "apiextensions.k8s.io/v1", Kind: kube.CustomResourceDefinitionKind, Name: "dummies.argoproj.io"})
	isRequested, level := ctrl.isRefreshRequested(app.QualifiedName())
	assert.True(t, isRequested)
	assert.Equal(t, CompareWithRecent, level)
}

func TestHandleOrphanedResourceUpdated(t *testing.T) {
	app1 := newFakeApp()
	app1.Name = "app1"
	app1.Spec.Destination.Namespace = test.FakeArgoCDNamespace
	app1.Spec.Destination.Server = v1alpha1.KubernetesInternalAPIServerAddr

	app2 := newFakeApp()
	app2.Name = "app2"
	app2.Spec.Destination.Namespace = test.FakeArgoCDNamespace
	app2.Spec.Destination.Server = v1alpha1.KubernetesInternalAPIServerAddr

	proj := defaultProj.DeepCopy()
	proj.Spec.OrphanedResources = &v1alpha1.OrphanedResourcesMonitorSettings{}

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app1, app2, proj}}, nil)

	ctrl.handleObjectUpdated(map[string]bool{}, corev1.ObjectReference{UID: "test", Kind: kube.DeploymentKind, Name: "test", Namespace: test.FakeArgoCDNamespace})

	isRequested, level := ctrl.isRefreshRequested(app1.QualifiedName())
	assert.True(t, isRequested)
	assert.Equal(t, CompareWithRecent, level)

	isRequested, level = ctrl.isRefreshRequested(app2.QualifiedName())
	assert.True(t, isRequested)
	assert.Equal(t, CompareWithRecent, level)
}

func TestGetResourceTree_HasOrphanedResources(t *testing.T) {
	app := newFakeApp()
	proj := defaultProj.DeepCopy()
	proj.Spec.OrphanedResources = &v1alpha1.OrphanedResourcesMonitorSettings{}

	managedDeploy := v1alpha1.ResourceNode{
		Group: "apps", Kind: "Deployment", Namespace: "default", Name: "nginx-deployment", Version: "v1",
		Health: &v1alpha1.HealthStatus{
			Status: health.HealthStatusMissing,
		},
	}
	orphanedDeploy1 := v1alpha1.ResourceNode{
		Group: "apps", Kind: "Deployment", Namespace: "default", Name: "deploy1",
	}
	orphanedDeploy2 := v1alpha1.ResourceNode{
		Group: "apps", Kind: "Deployment", Namespace: "default", Name: "deploy2",
	}

	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, proj},
		namespacedResources: map[kube.ResourceKey]namespacedResource{
			kube.NewResourceKey("apps", "Deployment", "default", "nginx-deployment"): {ResourceNode: managedDeploy},
			kube.NewResourceKey("apps", "Deployment", "default", "deploy1"):          {ResourceNode: orphanedDeploy1},
			kube.NewResourceKey("apps", "Deployment", "default", "deploy2"):          {ResourceNode: orphanedDeploy2},
		},
	}, nil)
	tree, err := ctrl.getResourceTree(&v1alpha1.Cluster{Server: "https://localhost:6443", Name: "fake-cluster"}, app, []*v1alpha1.ResourceDiff{{
		Namespace:   "default",
		Name:        "nginx-deployment",
		Kind:        "Deployment",
		Group:       "apps",
		LiveState:   "null",
		TargetState: test.DeploymentManifest,
	}})

	require.NoError(t, err)
	assert.Equal(t, []v1alpha1.ResourceNode{managedDeploy}, tree.Nodes)
	assert.Equal(t, []v1alpha1.ResourceNode{orphanedDeploy1, orphanedDeploy2}, tree.OrphanedNodes)
}

func TestSetOperationStateOnDeletedApp(t *testing.T) {
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	patched := false
	fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		patched = true
		return true, &v1alpha1.Application{}, apierrors.NewNotFound(schema.GroupResource{}, "my-app")
	})
	ctrl.setOperationState(t.Context(), newFakeApp(), &v1alpha1.OperationState{Phase: synccommon.OperationSucceeded})
	assert.True(t, patched)
}

func TestSetOperationStateLogRetries(t *testing.T) {
	hook := utilTest.LogHook{}
	logrus.AddHook(&hook)
	t.Cleanup(hook.CleanupHook)

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	patched := false
	fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		if !patched {
			patched = true
			return true, &v1alpha1.Application{}, errors.New("fake error")
		}
		return true, &v1alpha1.Application{}, nil
	})
	ctrl.setOperationState(t.Context(), newFakeApp(), &v1alpha1.OperationState{Phase: synccommon.OperationSucceeded})
	assert.True(t, patched)
	require.GreaterOrEqual(t, len(hook.Entries), 1)
	entry := hook.Entries[0]
	require.Contains(t, entry.Data, "error")
	errorVal, ok := entry.Data["error"].(error)
	require.True(t, ok, "error field should be of type error")
	assert.Contains(t, errorVal.Error(), "fake error")
}

func TestNeedRefreshAppStatus(t *testing.T) {
	testCases := []struct {
		name string
		app  *v1alpha1.Application
	}{
		{
			name: "single-source app",
			app:  newFakeApp(),
		},
		{
			name: "multi-source app",
			app:  newFakeMultiSourceApp(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			app := tc.app
			now := metav1.Now()
			app.Status.ReconciledAt = &now

			app.Status.Sync = v1alpha1.SyncStatus{
				Status: v1alpha1.SyncStatusCodeSynced,
				ComparedTo: v1alpha1.ComparedTo{
					Destination:       app.Spec.Destination,
					IgnoreDifferences: app.Spec.IgnoreDifferences,
				},
			}

			if app.Spec.HasMultipleSources() {
				app.Status.Sync.ComparedTo.Sources = app.Spec.Sources
			} else {
				app.Status.Sync.ComparedTo.Source = app.Spec.GetSource()
			}

			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)

			t.Run("no need to refresh just reconciled application", func(t *testing.T) {
				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)
			})

			t.Run("requested refresh is respected", func(t *testing.T) {
				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)

				// use a one-off controller so other tests don't have a manual refresh request
				ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)

				// refresh app using the 'deepest' requested comparison level
				ctrl.requestAppRefresh(app.Name, CompareWithRecent.Pointer(), nil)
				ctrl.requestAppRefresh(app.Name, ComparisonWithNothing.Pointer(), nil)

				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
				assert.Equal(t, CompareWithRecent, compareWith)
			})

			t.Run("requesting refresh with delay gives correct compression level", func(t *testing.T) {
				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)

				// use a one-off controller so other tests don't have a manual refresh request
				ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)

				// refresh app with a non-nil delay
				// use zero-second delay to test the add later logic without waiting in the test
				delay := time.Duration(0)
				ctrl.requestAppRefresh(app.Name, CompareWithRecent.Pointer(), &delay)

				ctrl.processAppComparisonTypeQueueItem()
				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
				assert.Equal(t, CompareWithRecent, compareWith)
			})

			t.Run("refresh application which status is not reconciled using latest commit", func(t *testing.T) {
				app := app.DeepCopy()
				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)
				app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeUnknown}

				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
				assert.Equal(t, CompareWithLatestForceResolve, compareWith)
			})

			t.Run("refresh app using the 'latest' level if comparison expired", func(t *testing.T) {
				app := app.DeepCopy()

				// use a one-off controller so other tests don't have a manual refresh request
				ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)

				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)

				ctrl.requestAppRefresh(app.Name, CompareWithRecent.Pointer(), nil)
				reconciledAt := metav1.NewTime(time.Now().UTC().Add(-1 * time.Hour))
				app.Status.ReconciledAt = &reconciledAt
				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 1*time.Minute, 2*time.Hour)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
				assert.Equal(t, CompareWithLatest, compareWith)
			})

			t.Run("refresh app using the 'latest' level if comparison expired for hard refresh", func(t *testing.T) {
				app := app.DeepCopy()
				app.Status.Sync = v1alpha1.SyncStatus{
					Status: v1alpha1.SyncStatusCodeSynced,
					ComparedTo: v1alpha1.ComparedTo{
						Destination:       app.Spec.Destination,
						IgnoreDifferences: app.Spec.IgnoreDifferences,
					},
				}
				if app.Spec.HasMultipleSources() {
					app.Status.Sync.ComparedTo.Sources = app.Spec.Sources
				} else {
					app.Status.Sync.ComparedTo.Source = app.Spec.GetSource()
				}

				// use a one-off controller so other tests don't have a manual refresh request
				ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)

				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)
				ctrl.requestAppRefresh(app.Name, CompareWithRecent.Pointer(), nil)
				reconciledAt := metav1.NewTime(time.Now().UTC().Add(-1 * time.Hour))
				app.Status.ReconciledAt = &reconciledAt
				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 2*time.Hour, 1*time.Minute)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeHard, refreshType)
				assert.Equal(t, CompareWithLatest, compareWith)
			})

			t.Run("execute hard refresh if app has refresh annotation", func(t *testing.T) {
				app := app.DeepCopy()
				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)
				reconciledAt := metav1.NewTime(time.Now().UTC().Add(-1 * time.Hour))
				app.Status.ReconciledAt = &reconciledAt
				app.Annotations = map[string]string{
					v1alpha1.AnnotationKeyRefresh: string(v1alpha1.RefreshTypeHard),
				}
				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeHard, refreshType)
				assert.Equal(t, CompareWithLatestForceResolve, compareWith)
			})

			t.Run("ensure that CompareWithLatest level is used if application source has changed", func(t *testing.T) {
				app := app.DeepCopy()
				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)
				// sample app source change
				if app.Spec.HasMultipleSources() {
					app.Spec.Sources[0].Helm = &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{{
							Name:  "foo",
							Value: "bar",
						}},
					}
				} else {
					app.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{{
							Name:  "foo",
							Value: "bar",
						}},
					}
				}

				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
				assert.Equal(t, CompareWithLatestForceResolve, compareWith)
			})

			t.Run("ensure that CompareWithLatest level is used if ignored differences change", func(t *testing.T) {
				app := app.DeepCopy()
				needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.False(t, needRefresh)

				app.Spec.IgnoreDifferences = []v1alpha1.ResourceIgnoreDifferences{
					{
						Group: "apps",
						Kind:  "Deployment",
						JSONPointers: []string{
							"/spec/template/spec/containers/0/image",
						},
					},
				}

				needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 1*time.Hour, 2*time.Hour)
				assert.True(t, needRefresh)
				assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
				assert.Equal(t, CompareWithLatest, compareWith)
			})
		})
	}
}

func TestUpdatedManagedNamespaceMetadata(t *testing.T) {
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)
	app := newFakeApp()
	app.Spec.SyncPolicy.ManagedNamespaceMetadata = &v1alpha1.ManagedNamespaceMetadata{
		Labels: map[string]string{
			"foo": "bar",
		},
		Annotations: map[string]string{
			"foo": "bar",
		},
	}
	app.Status.Sync.ComparedTo.Source = app.Spec.GetSource()
	app.Status.Sync.ComparedTo.Destination = app.Spec.Destination

	// Ensure that hard/soft refresh isn't triggered due to reconciledAt being expired
	reconciledAt := metav1.NewTime(time.Now().UTC().Add(15 * time.Minute))
	app.Status.ReconciledAt = &reconciledAt
	needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 30*time.Minute, 2*time.Hour)

	assert.True(t, needRefresh)
	assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
	assert.Equal(t, CompareWithLatest, compareWith)
}

func TestUnchangedManagedNamespaceMetadata(t *testing.T) {
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)
	app := newFakeApp()
	app.Spec.SyncPolicy.ManagedNamespaceMetadata = &v1alpha1.ManagedNamespaceMetadata{
		Labels: map[string]string{
			"foo": "bar",
		},
		Annotations: map[string]string{
			"foo": "bar",
		},
	}
	app.Status.Sync.ComparedTo.Source = app.Spec.GetSource()
	app.Status.Sync.ComparedTo.Destination = app.Spec.Destination
	app.Status.OperationState.SyncResult.ManagedNamespaceMetadata = app.Spec.SyncPolicy.ManagedNamespaceMetadata

	// Ensure that hard/soft refresh isn't triggered due to reconciledAt being expired
	reconciledAt := metav1.NewTime(time.Now().UTC().Add(15 * time.Minute))
	app.Status.ReconciledAt = &reconciledAt
	needRefresh, refreshType, compareWith := ctrl.needRefreshAppStatus(app, 30*time.Minute, 2*time.Hour)

	assert.False(t, needRefresh)
	assert.Equal(t, v1alpha1.RefreshTypeNormal, refreshType)
	assert.Equal(t, CompareWithLatest, compareWith)
}

func TestComparisonExpiry(t *testing.T) {
	t.Run("soft expired", func(t *testing.T) {
		app := newFakeApp()
		past := metav1.NewTime(time.Now().UTC().Add(-2 * time.Hour))
		app.Status.ReconciledAt = &past
		softExpired, hardExpired := comparisonExpiry(app.Status, time.Hour, 0)
		assert.True(t, softExpired)
		assert.False(t, hardExpired)
	})

	t.Run("hard expired when hard timeout configured and shorter than soft window", func(t *testing.T) {
		app := newFakeApp()
		past := metav1.NewTime(time.Now().UTC().Add(-10 * time.Minute))
		app.Status.ReconciledAt = &past
		softExpired, hardExpired := comparisonExpiry(app.Status, 2*time.Hour, time.Minute)
		assert.False(t, softExpired)
		assert.True(t, hardExpired)
	})

	t.Run("neither soft nor hard expired", func(t *testing.T) {
		app := newFakeApp()
		recent := metav1.NewTime(time.Now().UTC().Add(-30 * time.Second))
		app.Status.ReconciledAt = &recent
		softExpired, hardExpired := comparisonExpiry(app.Status, 2*time.Hour, time.Minute)
		assert.False(t, softExpired)
		assert.False(t, hardExpired)
	})

	t.Run("soft timeout zero disables expiry check", func(t *testing.T) {
		app := newFakeApp()
		past := metav1.NewTime(time.Now().UTC().Add(-2 * time.Hour))
		app.Status.ReconciledAt = &past
		softExpired, hardExpired := comparisonExpiry(app.Status, 0, 0)
		assert.False(t, softExpired)
		assert.False(t, hardExpired)
	})

	t.Run("nil ReconciledAt is expired when timeout configured", func(t *testing.T) {
		app := newFakeApp()
		app.Status.ReconciledAt = nil
		softExpired, hardExpired := comparisonExpiry(app.Status, time.Hour, time.Minute)
		assert.True(t, softExpired)
		assert.True(t, hardExpired)
	})

	t.Run("nil ReconciledAt soft-expires even when soft timeout is zero", func(t *testing.T) {
		app := newFakeApp()
		app.Status.ReconciledAt = nil
		softExpired, hardExpired := comparisonExpiry(app.Status, 0, 0)
		assert.True(t, softExpired)
		assert.False(t, hardExpired)
	})

	t.Run("nil ReconciledAt hard-expires only when hard timeout is configured", func(t *testing.T) {
		app := newFakeApp()
		app.Status.ReconciledAt = nil
		softExpired, hardExpired := comparisonExpiry(app.Status, 0, time.Hour)
		assert.True(t, softExpired)
		assert.True(t, hardExpired)
	})
}

func TestNeedRefreshAppStatusZeroTimeout(t *testing.T) {
	app := newFakeApp()
	app.Status.Sync = v1alpha1.SyncStatus{
		Status: v1alpha1.SyncStatusCodeSynced,
		ComparedTo: v1alpha1.ComparedTo{
			Destination:       app.Spec.Destination,
			IgnoreDifferences: app.Spec.IgnoreDifferences,
			Source:            app.Spec.GetSource(),
		},
	}
	past := metav1.NewTime(time.Now().UTC().Add(-2 * time.Hour))
	app.Status.ReconciledAt = &past

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 0, 0)
	assert.False(t, needRefresh, "timeout 0 should disable automatic expiry-based refresh")
}

// TestNeedRefreshAppStatusDoesNotModifyApp covers the refresh decision across an app that is up to
// date, one whose comparison expired, and one with the refresh annotation. processAppRefreshQueueItem
// hands the informer's application to needRefreshAppStatus, so none of them may be modified.
func TestNeedRefreshAppStatusDoesNotModifyApp(t *testing.T) {
	syncedApp := newFakeApp()
	syncedApp.Status.Sync = v1alpha1.SyncStatus{
		Status: v1alpha1.SyncStatusCodeSynced,
		ComparedTo: v1alpha1.ComparedTo{
			Destination:       syncedApp.Spec.Destination,
			IgnoreDifferences: syncedApp.Spec.IgnoreDifferences,
			Source:            syncedApp.Spec.GetSource(),
		},
	}
	now := metav1.Now()
	syncedApp.Status.ReconciledAt = &now

	expiredApp := syncedApp.DeepCopy()
	past := metav1.NewTime(time.Now().UTC().Add(-2 * time.Hour))
	expiredApp.Status.ReconciledAt = &past

	annotatedApp := syncedApp.DeepCopy()
	annotatedApp.Annotations = map[string]string{v1alpha1.AnnotationKeyRefresh: string(v1alpha1.RefreshTypeNormal)}

	testCases := []struct {
		name          string
		app           *v1alpha1.Application
		expectRefresh bool
	}{
		{
			name:          "up to date app",
			app:           syncedApp,
			expectRefresh: false,
		},
		{
			name:          "expired comparison",
			app:           expiredApp,
			expectRefresh: true,
		},
		{
			name:          "refresh annotation",
			app:           annotatedApp,
			expectRefresh: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{}}, nil)
			before := tc.app.DeepCopy()

			needRefresh, _, _ := ctrl.needRefreshAppStatus(tc.app, 1*time.Hour, 2*time.Hour)

			assert.Equal(t, tc.expectRefresh, needRefresh)
			assert.Equal(t, before, tc.app)
		})
	}
}

func TestRefreshAppConditions(t *testing.T) {
	defaultProj := v1alpha1.AppProject{
		Name:      "default",
		Namespace: test.FakeArgoCDNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos: []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{
				{
					Server:    "*",
					Namespace: "*",
				},
			},
		},
	}

	t.Run("NoErrorConditions", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}}, nil)

		_, hasErrors := ctrl.refreshAppConditions(t.Context(), app)
		assert.False(t, hasErrors)
		assert.Empty(t, app.Status.Conditions)
	})

	t.Run("PreserveExistingWarningCondition", func(t *testing.T) {
		app := newFakeApp()
		app.Status.SetConditions([]v1alpha1.ApplicationCondition{{Type: v1alpha1.ApplicationConditionExcludedResourceWarning}}, nil)

		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}}, nil)

		_, hasErrors := ctrl.refreshAppConditions(t.Context(), app)
		assert.False(t, hasErrors)
		assert.Len(t, app.Status.Conditions, 1)
		assert.Equal(t, v1alpha1.ApplicationConditionExcludedResourceWarning, app.Status.Conditions[0].Type)
	})

	t.Run("ReplacesSpecErrorCondition", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Project = "wrong project"
		app.Status.SetConditions([]v1alpha1.ApplicationCondition{{Type: v1alpha1.ApplicationConditionInvalidSpecError, Message: "old message"}}, nil)

		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}}, nil)

		_, hasErrors := ctrl.refreshAppConditions(t.Context(), app)
		assert.True(t, hasErrors)
		assert.Len(t, app.Status.Conditions, 1)
		assert.Equal(t, v1alpha1.ApplicationConditionInvalidSpecError, app.Status.Conditions[0].Type)
		assert.Equal(t, "Application referencing project wrong project which does not exist", app.Status.Conditions[0].Message)
	})

	t.Run("InvalidDestinationCluster", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Destination.Server = "https://does-not-exist:6443"

		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}}, nil)

		_, hasErrors := ctrl.refreshAppConditions(t.Context(), app)
		assert.True(t, hasErrors)
		require.Len(t, app.Status.Conditions, 1)
		assert.Equal(t, v1alpha1.ApplicationConditionInvalidSpecError, app.Status.Conditions[0].Type)
		assert.Contains(t, app.Status.Conditions[0].Message, "does-not-exist")
	})
}

func TestUpdateReconciledAt(t *testing.T) {
	app := newFakeApp()
	reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Second))
	app.Status = v1alpha1.ApplicationStatus{ReconciledAt: &reconciledAt}
	app.Status.Sync = v1alpha1.SyncStatus{ComparedTo: v1alpha1.ComparedTo{Source: app.Spec.GetSource(), Destination: app.Spec.Destination, IgnoreDifferences: app.Spec.IgnoreDifferences}}
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}, nil)
	key, _ := cache.MetaNamespaceKeyFunc(app)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	receivedPatch := map[string]any{}
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		if patchAction, ok := action.(kubetesting.PatchAction); ok {
			require.NoError(t, json.Unmarshal(patchAction.GetPatch(), &receivedPatch))
		}
		return true, &v1alpha1.Application{}, nil
	})

	t.Run("UpdatedOnFullReconciliation", func(t *testing.T) {
		receivedPatch = map[string]any{}
		ctrl.requestAppRefresh(app.Name, CompareWithLatest.Pointer(), nil)
		ctrl.appRefreshQueue.AddRateLimited(key)

		ctrl.processAppRefreshQueueItem()

		_, updated, err := unstructured.NestedString(receivedPatch, "status", "reconciledAt")
		require.NoError(t, err)
		assert.True(t, updated)

		_, updated, err = unstructured.NestedString(receivedPatch, "status", "observedAt")
		require.NoError(t, err)
		assert.False(t, updated)
	})

	t.Run("NotUpdatedOnPartialReconciliation", func(t *testing.T) {
		receivedPatch = map[string]any{}
		ctrl.appRefreshQueue.AddRateLimited(key)
		ctrl.requestAppRefresh(app.Name, CompareWithRecent.Pointer(), nil)

		ctrl.processAppRefreshQueueItem()

		_, updated, err := unstructured.NestedString(receivedPatch, "status", "reconciledAt")
		require.NoError(t, err)
		assert.False(t, updated)

		_, updated, err = unstructured.NestedString(receivedPatch, "status", "observedAt")
		require.NoError(t, err)
		assert.False(t, updated)
	})
}

// Expiry must be judged on what the controller did, not on what it last wrote
// down, or a skipped write leaves the app looking perpetually expired.
// After a restart the persisted reconciledAt can be up to a heartbeat old;
// first-pass expiry must be spread over the resync period, not hit the whole
// fleet at once.
func TestStatusWithEffectiveReconciledAtJitteredFirstPass(t *testing.T) {
	const resync = 3 * time.Minute
	persisted := metav1.NewTime(time.Now().Add(-20 * time.Minute))
	newCtrl := func(startedAt time.Time) *ApplicationController {
		return &ApplicationController{
			lastReconciledAt:      map[string]time.Time{},
			reconciledAtCache:     appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute),
			reconciledAtHeartbeat: 30 * time.Minute,
			statusRefreshTimeout:  resync,
			startedAt:             startedAt,
		}
	}

	t.Run("seeds within the resync period before start, stable across calls", func(t *testing.T) {
		ctrl := newCtrl(time.Now())
		expired := 0
		for i := range 200 {
			app := &v1alpha1.Application{}
			app.Name, app.Namespace = fmt.Sprintf("app-%d", i), "argocd"
			app.Status.ReconciledAt = &persisted

			got := ctrl.statusWithEffectiveReconciledAt(app)
			require.NotNil(t, got.ReconciledAt)
			assert.False(t, got.ReconciledAt.Before(&metav1.Time{Time: ctrl.startedAt.Add(-resync)}))
			assert.False(t, got.ReconciledAt.After(ctrl.startedAt))
			again := ctrl.statusWithEffectiveReconciledAt(app)
			assert.Equal(t, got.ReconciledAt.Time, again.ReconciledAt.Time, "seed must not be redrawn per check")

			if soft, _ := comparisonExpiry(got, resync, 0); soft {
				expired++
			}
		}
		assert.Less(t, expired, 200, "the fleet must not all expire at once on startup")
	})

	t.Run("never-reconciled app is not seeded", func(t *testing.T) {
		ctrl := newCtrl(time.Now())
		app := &v1alpha1.Application{}
		app.Name, app.Namespace = "new", "argocd"
		assert.Nil(t, ctrl.statusWithEffectiveReconciledAt(app).ReconciledAt)
	})

	t.Run("no seeding once the first resync period has passed", func(t *testing.T) {
		ctrl := newCtrl(time.Now().Add(-2 * resync))
		app := &v1alpha1.Application{}
		app.Name, app.Namespace = "app", "argocd"
		app.Status.ReconciledAt = &persisted
		got := ctrl.statusWithEffectiveReconciledAt(app)
		assert.Equal(t, persisted.Time, got.ReconciledAt.Time)
		assert.Contains(t, ctrl.lastReconciledAt, app.QualifiedName(), "a miss is recorded so the cache isn't asked on every check")
	})

	t.Run("cached value wins over seeding, also after the first resync period", func(t *testing.T) {
		for _, startedAt := range []time.Time{time.Now(), time.Now().Add(-2 * resync)} {
			ctrl := newCtrl(startedAt)
			app := &v1alpha1.Application{}
			app.Name, app.Namespace = "app", "argocd"
			app.Status.ReconciledAt = &persisted
			cached := time.Now().Add(-time.Minute).Truncate(time.Second)
			require.NoError(t, ctrl.reconciledAtCache.SetAppReconciledAt(app.InstanceName(ctrl.namespace), &cached))

			got := ctrl.statusWithEffectiveReconciledAt(app)
			assert.True(t, cached.Equal(got.ReconciledAt.Time))
		}
	})

	t.Run("cached value from before the first resync period is still jittered", func(t *testing.T) {
		ctrl := newCtrl(time.Now())
		app := &v1alpha1.Application{}
		app.Name, app.Namespace = "app", "argocd"
		app.Status.ReconciledAt = &persisted
		cached := time.Now().Add(-10 * time.Minute)
		require.NoError(t, ctrl.reconciledAtCache.SetAppReconciledAt(app.InstanceName(ctrl.namespace), &cached))

		got := ctrl.statusWithEffectiveReconciledAt(app)
		assert.False(t, got.ReconciledAt.Before(&metav1.Time{Time: ctrl.startedAt.Add(-resync)}))
	})

	t.Run("reshard back reads the value another replica cached", func(t *testing.T) {
		shared := cacheutil.NewInMemoryCache(time.Hour)
		replica := func() *ApplicationController {
			ctrl := newCtrl(time.Now().Add(-2 * resync))
			ctrl.reconciledAtCache = appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewTwoLevelClient(shared, time.Hour)), time.Hour)
			ctrl.cache = ctrl.reconciledAtCache
			return ctrl
		}
		a, b := replica(), replica()
		app := &v1alpha1.Application{}
		app.Name, app.Namespace = "app", "argocd"
		app.Status.ReconciledAt = &persisted
		t1 := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
		t2 := time.Now().Add(-time.Minute).Truncate(time.Second)

		require.NoError(t, a.reconciledAtCache.SetAppReconciledAt(app.InstanceName(a.namespace), &t1))
		a.noteReconciled(app.QualifiedName(), t1)
		a.invalidateAppLocalCache(app)
		require.NoError(t, b.reconciledAtCache.SetAppReconciledAt(app.InstanceName(b.namespace), &t2))

		got := a.statusWithEffectiveReconciledAt(app)
		assert.True(t, t2.Equal(got.ReconciledAt.Time), "got %v", got.ReconciledAt.Time)
	})
}

func TestStatusWithEffectiveReconciledAt(t *testing.T) {
	now := time.Now().UTC()
	app := &v1alpha1.Application{}
	app.Name, app.Namespace = "app", "argocd"

	t.Run("no in-memory record leaves status untouched", func(t *testing.T) {
		ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}, reconciledAtCache: appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute), reconciledAtHeartbeat: 10 * time.Minute}
		persisted := metav1.NewTime(now.Add(-time.Hour))
		app.Status.ReconciledAt = &persisted
		got := ctrl.statusWithEffectiveReconciledAt(app)
		require.NotNil(t, got.ReconciledAt)
		assert.Equal(t, persisted.Time, got.ReconciledAt.Time)
	})

	t.Run("in-memory record wins when newer than persisted", func(t *testing.T) {
		ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}, reconciledAtCache: appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute), reconciledAtHeartbeat: 10 * time.Minute}
		persisted := metav1.NewTime(now.Add(-time.Hour))
		app.Status.ReconciledAt = &persisted
		ctrl.noteReconciled(app.QualifiedName(), now)

		got := ctrl.statusWithEffectiveReconciledAt(app)
		require.NotNil(t, got.ReconciledAt)
		assert.Equal(t, now.Unix(), got.ReconciledAt.Unix(),
			"expiry must be judged against the in-memory reconcile time")

		// The app object itself must not be mutated as a side effect.
		assert.Equal(t, persisted.Time, app.Status.ReconciledAt.Time)

		// With a 2m refresh timeout it must no longer look expired.
		soft, _ := comparisonExpiry(got, 2*time.Minute, 0)
		assert.False(t, soft, "app reconciled just now must not be soft-expired")
	})

	t.Run("stale in-memory record does not mask a newer persisted value", func(t *testing.T) {
		ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}, reconciledAtCache: appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute), reconciledAtHeartbeat: 10 * time.Minute}
		persisted := metav1.NewTime(now)
		app.Status.ReconciledAt = &persisted
		ctrl.noteReconciled(app.QualifiedName(), now.Add(-time.Hour))
		got := ctrl.statusWithEffectiveReconciledAt(app)
		assert.Equal(t, now.Unix(), got.ReconciledAt.Unix())
	})

	t.Run("forgetReconciled drops the entry", func(t *testing.T) {
		ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}, reconciledAtCache: appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute), reconciledAtHeartbeat: 10 * time.Minute}
		ctrl.noteReconciled("argocd/app", now)
		ctrl.forgetReconciled("argocd/app")
		assert.Empty(t, ctrl.lastReconciledAt)
	})

	// With the heartbeat off, a failed status write must still soft-expire on the
	// next resync, so the in-memory record must not be kept or consulted.
	t.Run("heartbeat disabled ignores the in-memory record entirely", func(t *testing.T) {
		ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}}
		persisted := metav1.NewTime(now.Add(-time.Hour))
		app.Status.ReconciledAt = &persisted
		ctrl.noteReconciled(app.QualifiedName(), now)

		assert.Empty(t, ctrl.lastReconciledAt, "nothing reads the map when the heartbeat is off")
		got := ctrl.statusWithEffectiveReconciledAt(app)
		require.NotNil(t, got.ReconciledAt)
		assert.Equal(t, persisted.Time, got.ReconciledAt.Time)
		soft, _ := comparisonExpiry(got, 2*time.Minute, 0)
		assert.True(t, soft, "an app whose persisted reconciledAt is an hour old must still soft-expire")
	})
}

func TestShouldPersistReconciledAt(t *testing.T) {
	now := time.Now().UTC()

	finished := func(at time.Time) *v1alpha1.OperationState {
		return &v1alpha1.OperationState{Phase: synccommon.OperationSucceeded, FinishedAt: ptrTime(at)}
	}

	testCases := map[string]struct {
		heartbeat time.Duration
		persisted *metav1.Time
		opState   *v1alpha1.OperationState
		expected  bool
	}{
		"never reconciled is always persisted": {
			heartbeat: 10 * time.Minute, persisted: nil, expected: true,
		},
		"fresh value is not rewritten": {
			heartbeat: 10 * time.Minute,
			persisted: ptrTime(now.Add(-1 * time.Minute)),
			expected:  false,
		},
		"value older than the heartbeat is refreshed": {
			heartbeat: 10 * time.Minute,
			persisted: ptrTime(now.Add(-11 * time.Minute)),
			expected:  true,
		},
		"heartbeat disabled preserves historical always-write behaviour": {
			heartbeat: 0,
			persisted: ptrTime(now.Add(-1 * time.Second)),
			expected:  true,
		},
		// `argocd app wait`, notifications and progressive sync read
		// "reconciledAt after finishedAt" as "the post-sync reconcile ran".
		"value trailing the last operation is refreshed": {
			heartbeat: 10 * time.Minute,
			persisted: ptrTime(now.Add(-1 * time.Minute)),
			opState:   finished(now.Add(-2 * time.Second)),
			expected:  true,
		},
		"value already past the last operation is not rewritten": {
			heartbeat: 10 * time.Minute,
			persisted: ptrTime(now.Add(-1 * time.Minute)),
			opState:   finished(now.Add(-5 * time.Minute)),
			expected:  false,
		},
		"a running operation does not force a write": {
			heartbeat: 10 * time.Minute,
			persisted: ptrTime(now.Add(-1 * time.Minute)),
			opState:   &v1alpha1.OperationState{Phase: synccommon.OperationRunning},
			expected:  false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctrl := &ApplicationController{reconciledAtHeartbeat: tc.heartbeat}
			status := v1alpha1.ApplicationStatus{ReconciledAt: tc.persisted, OperationState: tc.opState}
			assert.Equal(t, tc.expected, ctrl.shouldPersistReconciledAt(status, now))
		})
	}
}

func ptrTime(t time.Time) *metav1.Time {
	mt := metav1.NewTime(t)
	return &mt
}

// The point of the change: with a heartbeat configured, a full reconciliation
// that changes nothing else must not write status at all.
func TestReconciledAtHeartbeatSuppressesNoOpWrite(t *testing.T) {
	app := newFakeApp()
	reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Second))
	healthAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	// Seed the state a completed reconciliation leaves behind, so this pass has
	// nothing to report. Anything missing here shows up in the patch below.
	app.Status = v1alpha1.ApplicationStatus{
		ReconciledAt:        &reconciledAt,
		ControllerNamespace: test.FakeArgoCDNamespace,
		Health: v1alpha1.AppHealthStatus{
			Status:             health.HealthStatusHealthy,
			LastTransitionTime: &healthAt,
		},
		Sync: v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeSynced,
			Revision: "abc123",
			ComparedTo: v1alpha1.ComparedTo{
				Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
				IgnoreDifferences: app.Spec.IgnoreDifferences,
			},
		},
	}

	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
		// Opt in: reconciledAt need only be refreshed every 10 minutes.
		reconciledAtHeartbeat: 10 * time.Minute,
	}, nil)

	key, _ := cache.MetaNamespaceKeyFunc(app)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	receivedPatch := map[string]any{}
	patched := false
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		if patchAction, ok := action.(kubetesting.PatchAction); ok {
			patched = true
			require.NoError(t, json.Unmarshal(patchAction.GetPatch(), &receivedPatch))
		}
		return true, &v1alpha1.Application{}, nil
	})

	ctrl.requestAppRefresh(app.Name, CompareWithLatest.Pointer(), nil)
	ctrl.appRefreshQueue.AddRateLimited(key)
	ctrl.processAppRefreshQueueItem()

	_, present, err := unstructured.NestedString(receivedPatch, "status", "reconciledAt")
	require.NoError(t, err)
	assert.False(t, present, "reconciledAt must not be rewritten while within the heartbeat window")
	assert.False(t, patched, "a no-op reconciliation must not patch the Application at all, got: %v", receivedPatch)

	// The reconcile must still be recorded, or the app looks perpetually expired.
	ctrl.lastReconciledAtMutex.RLock()
	_, noted := ctrl.lastReconciledAt[app.QualifiedName()]
	ctrl.lastReconciledAtMutex.RUnlock()
	assert.True(t, noted, "reconcile time must be tracked in memory")
}

// The counterweight: however fresh the persisted value is, it must be rewritten
// while it trails finishedAt, or `argocd app wait`, notifications and
// progressive sync stall for a whole heartbeat window after every sync.
func TestReconciledAtPersistedAfterOperation(t *testing.T) {
	app := newFakeApp()
	// The post-sync reconcile runs seconds after the sync, so on staleness grounds
	// alone this write would be skipped.
	reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	finishedAt := metav1.NewTime(time.Now().Add(-2 * time.Second))
	healthAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	app.Status = v1alpha1.ApplicationStatus{
		ReconciledAt:        &reconciledAt,
		ControllerNamespace: test.FakeArgoCDNamespace,
		OperationState: &v1alpha1.OperationState{
			Phase:      synccommon.OperationSucceeded,
			FinishedAt: &finishedAt,
		},
		Health: v1alpha1.AppHealthStatus{
			Status:             health.HealthStatusHealthy,
			LastTransitionTime: &healthAt,
		},
		Sync: v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeSynced,
			Revision: "abc123",
			ComparedTo: v1alpha1.ComparedTo{
				Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
				IgnoreDifferences: app.Spec.IgnoreDifferences,
			},
		},
	}

	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs:       make(map[kube.ResourceKey]*unstructured.Unstructured),
		reconciledAtHeartbeat: 10 * time.Minute,
	}, nil)

	key, _ := cache.MetaNamespaceKeyFunc(app)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	receivedPatch := map[string]any{}
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		if patchAction, ok := action.(kubetesting.PatchAction); ok {
			require.NoError(t, json.Unmarshal(patchAction.GetPatch(), &receivedPatch))
		}
		return true, &v1alpha1.Application{}, nil
	})

	ctrl.requestAppRefresh(app.Name, CompareWithLatest.Pointer(), nil)
	ctrl.appRefreshQueue.AddRateLimited(key)
	ctrl.processAppRefreshQueueItem()

	patchedReconciledAt, present, err := unstructured.NestedString(receivedPatch, "status", "reconciledAt")
	require.NoError(t, err)
	require.True(t, present, "reconciledAt must be written while it trails finishedAt, got patch: %v", receivedPatch)
	parsed, err := time.Parse(time.RFC3339, patchedReconciledAt)
	require.NoError(t, err)
	assert.True(t, parsed.After(finishedAt.Time),
		"persisted reconciledAt %v must overtake finishedAt %v", parsed, finishedAt.Time)
}

// Progressive sync annotates apps for refresh and waits for reconciledAt to pass
// the step transition, so a requested refresh must write it despite the heartbeat.
func TestReconciledAtPersistedOnRequestedRefresh(t *testing.T) {
	app := newFakeApp()
	reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	healthAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	app.Status = v1alpha1.ApplicationStatus{
		ReconciledAt:        &reconciledAt,
		ControllerNamespace: test.FakeArgoCDNamespace,
		Health: v1alpha1.AppHealthStatus{
			Status:             health.HealthStatusHealthy,
			LastTransitionTime: &healthAt,
		},
		Sync: v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeSynced,
			Revision: "abc123",
			ComparedTo: v1alpha1.ComparedTo{
				Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
				IgnoreDifferences: app.Spec.IgnoreDifferences,
			},
		},
	}
	app.Annotations = map[string]string{v1alpha1.AnnotationKeyRefresh: string(v1alpha1.RefreshTypeNormal)}
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs:       make(map[kube.ResourceKey]*unstructured.Unstructured),
		reconciledAtHeartbeat: 10 * time.Minute,
	}, nil)

	key, _ := cache.MetaNamespaceKeyFunc(app)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	var reconciledAtWritten bool
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		if patchAction, ok := action.(kubetesting.PatchAction); ok && patchAction.GetPatchType() == "application/merge-patch+json" {
			receivedPatch := map[string]any{}
			require.NoError(t, json.Unmarshal(patchAction.GetPatch(), &receivedPatch))
			_, present, err := unstructured.NestedString(receivedPatch, "status", "reconciledAt")
			require.NoError(t, err)
			reconciledAtWritten = reconciledAtWritten || present
		}
		return true, &v1alpha1.Application{}, nil
	})

	ctrl.appRefreshQueue.AddRateLimited(key)
	ctrl.processAppRefreshQueueItem()

	assert.True(t, reconciledAtWritten, "a requested refresh must persist reconciledAt")
}

// A failed status write must not be masked by the in-memory time, or it is not
// retried until the next resync period.
func TestFailedStatusWriteForgetsReconciled(t *testing.T) {
	for _, patchErr := range []error{errors.New("api unavailable"), apierrors.NewNotFound(schema.GroupResource{}, "my-app")} {
		t.Run(patchErr.Error(), func(t *testing.T) {
			app := newFakeApp()
			reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Minute))
			healthAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			app.Status = v1alpha1.ApplicationStatus{
				ReconciledAt:        &reconciledAt,
				ControllerNamespace: test.FakeArgoCDNamespace,
				Health: v1alpha1.AppHealthStatus{
					Status:             health.HealthStatusHealthy,
					LastTransitionTime: &healthAt,
				},
				Sync: v1alpha1.SyncStatus{
					Status:   v1alpha1.SyncStatusCodeSynced,
					Revision: "abc123",
					ComparedTo: v1alpha1.ComparedTo{
						Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
						IgnoreDifferences: app.Spec.IgnoreDifferences,
					},
				},
			}
			// Force a non-empty status patch.
			app.Status.Health.Status = health.HealthStatusProgressing
			ctrl := newFakeController(t.Context(), &fakeData{
				apps: []runtime.Object{app, &defaultProj},
				manifestResponse: &apiclient.ManifestResponse{
					Manifests: []string{},
					Namespace: test.FakeDestNamespace,
					Server:    test.FakeClusterURL,
					Revision:  "abc123",
				},
				managedLiveObjs:       make(map[kube.ResourceKey]*unstructured.Unstructured),
				reconciledAtHeartbeat: 10 * time.Minute,
			}, nil)

			key, _ := cache.MetaNamespaceKeyFunc(app)
			fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
			fakeAppCs.ReactionChain = nil
			fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
				return true, nil, patchErr
			})

			ctrl.requestAppRefresh(app.Name, CompareWithLatest.Pointer(), nil)
			ctrl.appRefreshQueue.AddRateLimited(key)
			ctrl.processAppRefreshQueueItem()

			ctrl.lastReconciledAtMutex.RLock()
			noted, ok := ctrl.lastReconciledAt[app.QualifiedName()]
			ctrl.lastReconciledAtMutex.RUnlock()
			if apierrors.IsNotFound(patchErr) {
				// Nothing would remove a deleted app's entry.
				assert.False(t, ok)
				return
			}
			assert.True(t, reconciledAt.Time.Equal(noted), "a failed status write must fall back to the persisted reconcile time")
			var cached time.Time
			require.ErrorIs(t, ctrl.reconciledAtCache.GetAppReconciledAt(app.InstanceName(ctrl.namespace), &cached), appstatecache.ErrCacheMiss, "and must not be cached")
		})
	}
}

// A write that happens anyway must carry reconciledAt: holding it back saves nothing.
func TestReconciledAtStampedWhenStatusPatchedAnyway(t *testing.T) {
	app := newFakeApp()
	reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	healthAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	app.Status = v1alpha1.ApplicationStatus{
		ReconciledAt:        &reconciledAt,
		ControllerNamespace: test.FakeArgoCDNamespace,
		Health: v1alpha1.AppHealthStatus{
			Status:             health.HealthStatusHealthy,
			LastTransitionTime: &healthAt,
		},
		Sync: v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeSynced,
			Revision: "abc123",
			ComparedTo: v1alpha1.ComparedTo{
				Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
				IgnoreDifferences: app.Spec.IgnoreDifferences,
			},
		},
	}
	// Force a non-empty status patch.
	app.Status.Health.Status = health.HealthStatusProgressing
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs:       make(map[kube.ResourceKey]*unstructured.Unstructured),
		reconciledAtHeartbeat: 10 * time.Minute,
		// As with --reconciled-at-redis.
		reconciledAtCache: appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute),
	}, nil)

	key, _ := cache.MetaNamespaceKeyFunc(app)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	receivedPatch := map[string]any{}
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		if patchAction, ok := action.(kubetesting.PatchAction); ok {
			require.NoError(t, json.Unmarshal(patchAction.GetPatch(), &receivedPatch))
		}
		return true, &v1alpha1.Application{}, nil
	})

	ctrl.requestAppRefresh(app.Name, CompareWithLatest.Pointer(), nil)
	ctrl.appRefreshQueue.AddRateLimited(key)
	ctrl.processAppRefreshQueueItem()

	_, healthPatched, err := unstructured.NestedString(receivedPatch, "status", "health", "status")
	require.NoError(t, err)
	require.True(t, healthPatched, "the health change must be written, got: %v", receivedPatch)
	_, present, err := unstructured.NestedString(receivedPatch, "status", "reconciledAt")
	require.NoError(t, err)
	assert.True(t, present, "reconciledAt must ride along on a write that happens anyway")
	assert.Eventually(t, func() bool {
		var cached time.Time
		return ctrl.reconciledAtCache.GetAppReconciledAt(app.InstanceName(ctrl.namespace), &cached) == nil
	}, 5*time.Second, 10*time.Millisecond, "a successful write must cache reconciledAt")
	var cached time.Time
	require.ErrorIs(t, ctrl.cache.GetAppReconciledAt(app.InstanceName(ctrl.namespace), &cached), appstatecache.ErrCacheMiss, "and only in the reconciledAt cache")
}

// The hydrator shares persistAppStatus; its failed writes say nothing about the
// last reconcile and must not drop the in-memory time.
func TestFailedHydrationStatusWriteKeepsReconciled(t *testing.T) {
	app := newFakeApp()
	reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Minute))
	healthAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	app.Status = v1alpha1.ApplicationStatus{
		ReconciledAt:        &reconciledAt,
		ControllerNamespace: test.FakeArgoCDNamespace,
		Health: v1alpha1.AppHealthStatus{
			Status:             health.HealthStatusHealthy,
			LastTransitionTime: &healthAt,
		},
		Sync: v1alpha1.SyncStatus{
			Status:   v1alpha1.SyncStatusCodeSynced,
			Revision: "abc123",
			ComparedTo: v1alpha1.ComparedTo{
				Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
				IgnoreDifferences: app.Spec.IgnoreDifferences,
			},
		},
	}
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs:       make(map[kube.ResourceKey]*unstructured.Unstructured),
		reconciledAtHeartbeat: 10 * time.Minute,
	}, nil)

	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("api unavailable")
	})
	ctrl.noteReconciled(app.QualifiedName(), time.Now())

	ctrl.PersistHydrationStatus(app, &v1alpha1.SourceHydratorStatus{CurrentOperation: &v1alpha1.HydrateOperation{Message: "hydrating"}})

	ctrl.lastReconciledAtMutex.RLock()
	_, noted := ctrl.lastReconciledAt[app.QualifiedName()]
	ctrl.lastReconciledAtMutex.RUnlock()
	assert.True(t, noted, "a failed hydrator write must keep the in-memory reconcile time")
}

// Resource-event reconciles must keep using the diff cache while only the
// persisted reconciledAt is stale.
func TestDiffCacheUsesEffectiveReconciledAt(t *testing.T) {
	prevLevel := logrus.GetLevel()
	logrus.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() { logrus.SetLevel(prevLevel) })

	for _, tc := range []struct {
		name        string
		inMemory    bool
		wantExpired bool
	}{
		{name: "fresh in-memory time keeps the diff cache", inMemory: true, wantExpired: false},
		{name: "no in-memory time falls back to the persisted value", inMemory: false, wantExpired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook := logtest.NewGlobal()
			defer hook.Reset()
			app := newFakeApp()
			reconciledAt := metav1.NewTime(time.Now().Add(-1 * time.Minute))
			healthAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			app.Status = v1alpha1.ApplicationStatus{
				ReconciledAt:        &reconciledAt,
				ControllerNamespace: test.FakeArgoCDNamespace,
				Health: v1alpha1.AppHealthStatus{
					Status:             health.HealthStatusHealthy,
					LastTransitionTime: &healthAt,
				},
				Sync: v1alpha1.SyncStatus{
					Status:   v1alpha1.SyncStatusCodeSynced,
					Revision: "abc123",
					ComparedTo: v1alpha1.ComparedTo{
						Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
						IgnoreDifferences: app.Spec.IgnoreDifferences,
					},
				},
			}
			// Past the soft resync, short of the hard one (which would bypass the cache anyway).
			stale := metav1.NewTime(time.Now().Add(-30 * time.Minute))
			app.Status.ReconciledAt = &stale
			ctrl := newFakeController(t.Context(), &fakeData{
				apps: []runtime.Object{app, &defaultProj},
				manifestResponse: &apiclient.ManifestResponse{
					Manifests: []string{},
					Namespace: test.FakeDestNamespace,
					Server:    test.FakeClusterURL,
					Revision:  "abc123",
				},
				managedLiveObjs:       make(map[kube.ResourceKey]*unstructured.Unstructured),
				reconciledAtHeartbeat: 10 * time.Minute,
			}, nil)
			// Past the first resync period, so no first-pass seeding.
			ctrl.startedAt = time.Now().Add(-1 * time.Hour)
			if tc.inMemory {
				ctrl.noteReconciled(app.QualifiedName(), time.Now())
			}

			key, _ := cache.MetaNamespaceKeyFunc(app)
			ctrl.requestAppRefresh(app.QualifiedName(), CompareWithRecent.Pointer(), nil)
			ctrl.appRefreshQueue.AddRateLimited(key)
			ctrl.processAppRefreshQueueItem()

			expired := false
			for _, entry := range hook.AllEntries() {
				if entry.Message == "app.status.expired" {
					expired = true
				}
			}
			assert.Equal(t, tc.wantExpired, expired)
		})
	}
}

func TestNeedRefreshAppStatusFreshInMemoryStalePersisted(t *testing.T) {
	app := newFakeApp()
	persisted := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	app.Status.ReconciledAt = &persisted
	app.Status.Sync = v1alpha1.SyncStatus{ComparedTo: v1alpha1.ComparedTo{
		Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
		IgnoreDifferences: app.Spec.IgnoreDifferences,
	}}
	ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}, reconciledAtCache: appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute), reconciledAtHeartbeat: time.Hour, refreshRequestedApps: map[string]CompareWith{}, refreshRequestedAppsMutex: &sync.Mutex{}}
	ctrl.noteReconciled(app.QualifiedName(), time.Now())

	needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 10*time.Minute, time.Hour)
	assert.False(t, needRefresh, "a fresh in-memory reconcile must not be overridden by a stale persisted value")
}

// The log must report the time the decision was made against, plus the value in
// the CR when the heartbeat has let the two drift apart.
func TestNeedRefreshAppStatusLogsEffectiveReconciledAt(t *testing.T) {
	newApp := func() *v1alpha1.Application {
		app := newFakeApp()
		persisted := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		app.Status.ReconciledAt = &persisted
		app.Status.Sync = v1alpha1.SyncStatus{ComparedTo: v1alpha1.ComparedTo{
			Source: app.Spec.GetSource(), Destination: app.Spec.Destination,
			IgnoreDifferences: app.Spec.IgnoreDifferences,
		}}
		return app
	}
	inMemory := time.Now().Add(-30 * time.Minute)
	findRefreshMessage := func(hook *logtest.Hook) string {
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "Refreshing app status") {
				return entry.Message
			}
		}
		return ""
	}

	t.Run("heartbeat configured reports both times", func(t *testing.T) {
		hook := logtest.NewGlobal()
		defer hook.Reset()
		app := newApp()
		ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}, reconciledAtCache: appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute), reconciledAtHeartbeat: 10 * time.Minute}
		ctrl.noteReconciled(app.QualifiedName(), inMemory)

		needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 10*time.Minute, time.Hour)
		require.True(t, needRefresh)

		msg := findRefreshMessage(hook)
		require.NotEmpty(t, msg)
		effective := metav1.NewTime(inMemory)
		assert.Contains(t, msg, effective.String(),
			"the log must show the time the expiry decision was made against")
		assert.Contains(t, msg, "persisted: "+app.Status.ReconciledAt.String(),
			"the lagging persisted value must be shown alongside it")
	})

	t.Run("heartbeat disabled reports the persisted time alone", func(t *testing.T) {
		hook := logtest.NewGlobal()
		defer hook.Reset()
		app := newApp()
		ctrl := &ApplicationController{lastReconciledAt: map[string]time.Time{}}

		needRefresh, _, _ := ctrl.needRefreshAppStatus(app, 10*time.Minute, time.Hour)
		require.True(t, needRefresh)

		msg := findRefreshMessage(hook)
		require.NotEmpty(t, msg)
		assert.Contains(t, msg, app.Status.ReconciledAt.String())
		assert.NotContains(t, msg, "persisted:", "there is nothing to disambiguate")
	})
}

// An app can be resharded away or have reconciliation disabled without a delete
// event, so every path must drop its in-memory reconcile time.
func TestForgetReconciledWhenAppLeavesThisReplica(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{
		apps:                  []runtime.Object{app, &defaultProj},
		managedLiveObjs:       map[kube.ResourceKey]*unstructured.Unstructured{},
		reconciledAtHeartbeat: 10 * time.Minute,
	}, nil)
	handlers := ctrl.applicationEventHandlerFuncs()

	noted := func() bool {
		ctrl.lastReconciledAtMutex.RLock()
		defer ctrl.lastReconciledAtMutex.RUnlock()
		_, ok := ctrl.lastReconciledAt[app.QualifiedName()]
		return ok
	}

	// An app this replica no longer owns: events keep arriving, canProcessApp
	// rejects it.
	unowned := app.DeepCopy()
	unowned.Annotations = map[string]string{common.AnnotationKeyAppSkipReconcile: "true"}
	require.False(t, ctrl.canProcessApp(unowned))

	t.Run("on update", func(t *testing.T) {
		ctrl.noteReconciled(app.QualifiedName(), time.Now())
		require.True(t, noted())
		handlers.UpdateFunc(app, unowned)
		assert.False(t, noted(), "an app this replica no longer processes must not be retained")
	})

	t.Run("on delete", func(t *testing.T) {
		ctrl.noteReconciled(app.QualifiedName(), time.Now())
		require.True(t, noted())
		handlers.DeleteFunc(unowned)
		assert.False(t, noted(), "the delete handler must forget the app before the ownership check")
	})

	t.Run("on delete of an owned app", func(t *testing.T) {
		ctrl.noteReconciled(app.QualifiedName(), time.Now())
		require.True(t, noted())
		handlers.DeleteFunc(app)
		assert.False(t, noted())
	})
}

func TestUpdateHealthStatus(t *testing.T) {
	deployment := kube.MustToUnstructured(&appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "demo",
		Namespace:  "default",
	})
	// The single managed Deployment is the cause of any non-Healthy aggregated app health.
	deploymentCause := "Caused by apps/Deployment:default/demo"
	testCases := []struct {
		name                  string
		app                   *v1alpha1.Application
		persistResourceHealth bool
		initialMessage        string
		configMapData         map[string]string
		expectedStatus        health.HealthStatusCode
		expectedMessage       string
	}{
		{
			name: "Degraded to Missing",
			app:  newFakeAppWithHealthAndTime(health.HealthStatusDegraded, testTimestamp),
			configMapData: map[string]string{
				"resource.customizations": `
apps/Deployment:
  health.lua: |
    hs = {}
    hs.status = "Missing"
    hs.message = ""
    return hs`,
			},
			expectedStatus:  health.HealthStatusMissing,
			expectedMessage: deploymentCause,
		},
		{
			name: "Missing to Progressing",
			app:  newFakeAppWithHealthAndTime(health.HealthStatusMissing, testTimestamp),
			configMapData: map[string]string{
				"resource.customizations": `
apps/Deployment:
  health.lua: |
    hs = {}
    hs.status = "Progressing"
    hs.message = ""
    return hs`,
			},
			expectedStatus:  health.HealthStatusProgressing,
			expectedMessage: deploymentCause,
		},
		{
			name: "Progressing to Healthy",
			app:  newFakeAppWithHealthAndTime(health.HealthStatusProgressing, testTimestamp),
			configMapData: map[string]string{
				"resource.customizations": `
apps/Deployment:
  health.lua: |
    hs = {}
    hs.status = "Healthy"
    hs.message = ""
    return hs`,
			},
			expectedStatus: health.HealthStatusHealthy,
			// A Healthy app has no contributing causes.
			expectedMessage: "",
		},
		{
			name: "Healthy  to Degraded",
			app:  newFakeAppWithHealthAndTime(health.HealthStatusHealthy, testTimestamp),
			configMapData: map[string]string{
				"resource.customizations": `
apps/Deployment:
  health.lua: |
    hs = {}
    hs.status = "Degraded"
    hs.message = ""
    return hs`,
			},
			expectedStatus:  health.HealthStatusDegraded,
			expectedMessage: deploymentCause,
		},
		{
			// No health transition with non-inline resource health: the status stays Degraded,
			// and both the last transition time and the previous health message are preserved.
			name:           "Degraded stays Degraded (non-inline preserves message)",
			app:            newFakeAppWithHealthAndTime(health.HealthStatusDegraded, testTimestamp),
			initialMessage: "Caused by apps/Deployment:default/previous",
			configMapData: map[string]string{
				"resource.customizations": `
apps/Deployment:
  health.lua: |
    hs = {}
    hs.status = "Degraded"
    hs.message = ""
    return hs`,
			},
			expectedStatus:  health.HealthStatusDegraded,
			expectedMessage: "Caused by apps/Deployment:default/previous",
		},
		{
			// No health transition with inline resource health: the status stays Degraded, but
			// the freshly computed message replaces the previous one.
			name:                  "Degraded stays Degraded (inline updates message)",
			app:                   newFakeAppWithHealthAndTime(health.HealthStatusDegraded, testTimestamp),
			persistResourceHealth: true,
			initialMessage:        "Caused by apps/Deployment:default/previous",
			configMapData: map[string]string{
				"resource.customizations": `
apps/Deployment:
  health.lua: |
    hs = {}
    hs.status = "Degraded"
    hs.message = ""
    return hs`,
			},
			expectedStatus:  health.HealthStatusDegraded,
			expectedMessage: deploymentCause,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// A health transition happens when the resulting status differs from the initial one.
			expectTransition := tc.app.Status.Health.Status != tc.expectedStatus
			tc.app.Status.Health.Message = tc.initialMessage
			ctrl := newFakeController(t.Context(), &fakeData{
				apps: []runtime.Object{tc.app, &defaultProj},
				manifestResponse: &apiclient.ManifestResponse{
					Manifests: []string{},
					Namespace: test.FakeDestNamespace,
					Server:    test.FakeClusterURL,
					Revision:  "abc123",
				},
				managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
					kube.GetResourceKey(deployment): deployment,
				},
				configMapData:         tc.configMapData,
				persistResourceHealth: &tc.persistResourceHealth,
			}, nil)

			ctrl.processAppRefreshQueueItem()
			apps, err := ctrl.appLister.List(labels.Everything())
			require.NoError(t, err)
			assert.NotEmpty(t, apps)
			assert.Equal(t, tc.expectedStatus, apps[0].Status.Health.Status)
			// The health message reports the resource(s) that caused the aggregated app health.
			assert.Equal(t, tc.expectedMessage, apps[0].Status.Health.Message)
			if expectTransition {
				// A health transition bumps the last transition time.
				assert.NotEqual(t, testTimestamp, *apps[0].Status.Health.LastTransitionTime)
			} else {
				// Without a transition, the last transition time is preserved (compare the
				// instant, since round-tripping through the client normalizes the location).
				assert.True(t, testTimestamp.Time.Equal(apps[0].Status.Health.LastTransitionTime.Time),
					"last transition time should be preserved when health does not change")
			}
		})
	}
}

func TestUpdateHealthStatusProgression(t *testing.T) {
	app := newFakeAppWithHealthAndTime(health.HealthStatusDegraded, testTimestamp)
	deployment := kube.MustToUnstructured(&appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "demo",
		Namespace:  "default",
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 0,
		},
	})
	configMapData := map[string]string{
		"resource.customizations": `
apps/Deployment:
  health.lua: |
    hs = {}
    hs.status = ""
    hs.message = ""

    if obj.metadata ~= nil then
      if obj.metadata.labels ~= nil then
        current_status = obj.metadata.labels["status"]
        if current_status == "Degraded" then
          hs.status = "Missing"
        elseif current_status == "Missing" then
          hs.status = "Progressing"
        elseif current_status == "Progressing" then
          hs.status = "Healthy"
        elseif current_status == "Healthy" then
          hs.status = "Degraded"
        end
      end
    end

    return hs`,
	}
	ctrl := newFakeControllerWithResync(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(deployment): deployment,
		},
		configMapData: configMapData,
		manifestResponses: []*apiclient.ManifestResponse{
			{},
			{},
			{},
			{},
		},
	}, time.Millisecond*10, nil, nil)

	testCases := []struct {
		name           string
		initialStatus  string
		expectedStatus health.HealthStatusCode
	}{
		{
			name:           "Degraded to Missing",
			initialStatus:  "Degraded",
			expectedStatus: health.HealthStatusMissing,
		},
		{
			name:           "Missing to Progressing",
			initialStatus:  "Missing",
			expectedStatus: health.HealthStatusProgressing,
		},
		{
			name:           "Progressing to Healthy",
			initialStatus:  "Progressing",
			expectedStatus: health.HealthStatusHealthy,
		},
		{
			name:           "Healthy to Degraded",
			initialStatus:  "Healthy",
			expectedStatus: health.HealthStatusDegraded,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			deployment.SetLabels(map[string]string{"status": tc.initialStatus})
			ctrl.processAppRefreshQueueItem()
			apps, err := ctrl.appLister.List(labels.Everything())
			require.NoError(t, err)
			if assert.NotEmpty(t, apps) {
				assert.Equal(t, tc.expectedStatus, apps[0].Status.Health.Status)
				assert.NotEqual(t, testTimestamp, *apps[0].Status.Health.LastTransitionTime)
			}

			ctrl.requestAppRefresh(app.Name, nil, nil)
			time.Sleep(time.Millisecond * 15)
		})
	}
}

func TestProjectErrorToCondition(t *testing.T) {
	app := newFakeApp()
	app.Spec.Project = "wrong project"
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}, nil)
	key, _ := cache.MetaNamespaceKeyFunc(app)
	ctrl.appRefreshQueue.AddRateLimited(key)
	ctrl.requestAppRefresh(app.Name, CompareWithRecent.Pointer(), nil)

	ctrl.processAppRefreshQueueItem()

	obj, ok, err := ctrl.appInformer.GetIndexer().GetByKey(key)
	assert.True(t, ok)
	require.NoError(t, err)
	updatedApp := obj.(*v1alpha1.Application)
	assert.Equal(t, v1alpha1.ApplicationConditionInvalidSpecError, updatedApp.Status.Conditions[0].Type)
	assert.Equal(t, "Application referencing project wrong project which does not exist", updatedApp.Status.Conditions[0].Message)
	assert.Equal(t, v1alpha1.ApplicationConditionInvalidSpecError, updatedApp.Status.Conditions[0].Type)
}

func TestOrphanedIndexDoesNotQueryProjectDuringStartupRace(t *testing.T) {
	var clust corev1.Secret
	err := yaml.Unmarshal([]byte(fakeCluster), &clust)
	require.NoError(t, err)

	mockRepoClient := &mockrepoclient.RepoServerServiceClient{}
	mockRepoClient.EXPECT().GenerateManifest(mock.Anything, mock.Anything).
		Return(&apiclient.ManifestResponse{}, nil).Maybe()
	mockRepoClient.EXPECT().UpdateRevisionForPaths(mock.Anything, mock.Anything).
		Return(nil, nil).Maybe()
	mockRepoClientset := &mockrepoclient.Clientset{RepoServerServiceClient: mockRepoClient}
	mockCommitClientset := &mockcommitclient.Clientset{}

	secret := corev1.Secret{
		Name: "argocd-secret", Namespace: test.FakeArgoCDNamespace,
		Data: map[string][]byte{"admin.password": []byte("test"), "server.secretkey": []byte("test")},
	}
	cm := corev1.ConfigMap{
		Name: "argocd-cm", Namespace: test.FakeArgoCDNamespace,
		Labels: map[string]string{"app.kubernetes.io/part-of": "argocd"},
	}
	kubeClient := fake.NewClientset(&clust, &secret, &cm)
	settingsMgr := settings.NewSettingsManager(t.Context(), kubeClient, test.FakeArgoCDNamespace)
	_ = settingsMgr.ResyncInformers()

	app := newFakeApp()
	proj := &v1alpha1.AppProject{
		Name: "default", Namespace: test.FakeArgoCDNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:       []string{"*"},
			Destinations:      []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			OrphanedResources: &v1alpha1.OrphanedResourcesMonitorSettings{},
		},
	}
	ctrl, err := NewApplicationController(
		test.FakeArgoCDNamespace, settingsMgr, kubeClient,
		appclientset.NewSimpleClientset(app, proj),
		mockRepoClientset, mockCommitClientset,
		appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute),
		nil,
		&MockKubectl{Kubectl: &kubetest.MockKubectlCmd{}},
		time.Minute, time.Hour, time.Second, 0, time.Minute, nil, 0, 10*time.Second,
		common.DefaultPortArgoCDMetrics, 0,
		[]string{}, []string{}, false, []string{},
		0, true, nil, nil, nil, false, false,
		normalizers.IgnoreNormalizerOpts{}, testEnableEventList, false,
		statecache.ClusterCacheConfigFromEnv(),
	)
	require.NoError(t, err)

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()
	ctrl.clusterSharding = sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm)

	// projInformer is NOT started — simulates the startup race.
	require.False(t, ctrl.projInformer.HasSynced())

	require.NoError(t, ctrl.appInformer.GetIndexer().Add(app))

	keys, err := ctrl.appInformer.GetIndexer().IndexKeys(orphanedIndex, test.FakeDestNamespace)
	require.NoError(t, err)
	assert.Empty(t, keys,
		"orphanedIndex must not index apps when projInformer has not synced")
}

func TestOrphanedIndexReturnsNamespaceWhenProjectHasOrphanedResources(t *testing.T) {
	var clust corev1.Secret
	err := yaml.Unmarshal([]byte(fakeCluster), &clust)
	require.NoError(t, err)

	mockRepoClient := &mockrepoclient.RepoServerServiceClient{}
	mockRepoClient.EXPECT().GenerateManifest(mock.Anything, mock.Anything).
		Return(&apiclient.ManifestResponse{}, nil).Maybe()
	mockRepoClient.EXPECT().UpdateRevisionForPaths(mock.Anything, mock.Anything).
		Return(nil, nil).Maybe()
	mockRepoClientset := &mockrepoclient.Clientset{RepoServerServiceClient: mockRepoClient}
	mockCommitClientset := &mockcommitclient.Clientset{}

	secret := corev1.Secret{
		Name: "argocd-secret", Namespace: test.FakeArgoCDNamespace,
		Data: map[string][]byte{"admin.password": []byte("test"), "server.secretkey": []byte("test")},
	}
	cm := corev1.ConfigMap{
		Name: "argocd-cm", Namespace: test.FakeArgoCDNamespace,
		Labels: map[string]string{"app.kubernetes.io/part-of": "argocd"},
	}
	kubeClient := fake.NewClientset(&clust, &secret, &cm)
	settingsMgr := settings.NewSettingsManager(t.Context(), kubeClient, test.FakeArgoCDNamespace)
	_ = settingsMgr.ResyncInformers()

	app := newFakeApp()
	proj := &v1alpha1.AppProject{
		Name: "default", Namespace: test.FakeArgoCDNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:       []string{"*"},
			Destinations:      []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			OrphanedResources: &v1alpha1.OrphanedResourcesMonitorSettings{},
		},
	}
	ctrl, err := NewApplicationController(
		test.FakeArgoCDNamespace, settingsMgr, kubeClient,
		appclientset.NewSimpleClientset(app, proj),
		mockRepoClientset, mockCommitClientset,
		appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute),
		nil,
		&MockKubectl{Kubectl: &kubetest.MockKubectlCmd{}},
		time.Minute, time.Hour, time.Second, 0, time.Minute, nil, 0, 10*time.Second,
		common.DefaultPortArgoCDMetrics, 0,
		[]string{}, []string{}, false, []string{},
		0, true, nil, nil, nil, false, false,
		normalizers.IgnoreNormalizerOpts{}, testEnableEventList, false,
		statecache.ClusterCacheConfigFromEnv(),
	)
	require.NoError(t, err)

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()
	ctrl.clusterSharding = sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm)

	// Start projInformer so the project is cached and HasSynced() is true.
	cancelProj := test.StartInformer(ctrl.projInformer)
	defer cancelProj()

	require.True(t, ctrl.projInformer.HasSynced())

	require.NoError(t, ctrl.appInformer.GetIndexer().Add(app))

	keys, err := ctrl.appInformer.GetIndexer().IndexKeys(orphanedIndex, test.FakeDestNamespace)
	require.NoError(t, err)
	assert.Len(t, keys, 1,
		"orphanedIndex must return destination namespace when project has OrphanedResources")
}

func TestProcessRequestedAppOperation_FailedNoRetries(t *testing.T) {
	app := newFakeApp()
	app.Spec.Project = "default"
	app.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{},
	}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationError, patchedApp.Status.OperationState.Phase)
	assert.Equal(t, "Failed to load application project: error getting app project \"default\": appproject.argoproj.io \"default\" not found", patchedApp.Status.OperationState.Message)
}

func TestProcessRequestedAppOperation_InvalidDestination(t *testing.T) {
	app := newFakeAppWithDestMismatch()
	app.Spec.Project = "test-project"
	app.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{},
	}
	proj := defaultProj
	proj.Name = "test-project"
	proj.Spec.SourceNamespaces = []string{test.FakeArgoCDNamespace}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &proj}}, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationError, patchedApp.Status.OperationState.Phase)
	assert.Contains(t, patchedApp.Status.OperationState.Message, "application destination can't have both name and server defined: another-cluster https://localhost:6443")
}

func TestProcessRequestedAppOperation_FailedHasRetries(t *testing.T) {
	app := newFakeApp()
	app.Spec.Project = "invalid-project"
	app.Operation = &v1alpha1.Operation{
		Sync:  &v1alpha1.SyncOperation{},
		Retry: v1alpha1.RetryStrategy{Limit: 1},
	}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationRunning, patchedApp.Status.OperationState.Phase)
	assert.Contains(t, patchedApp.Status.OperationState.Message, "Failed to load application project: error getting app project \"invalid-project\": appproject.argoproj.io \"invalid-project\" not found. Retrying attempt #1")
	assert.EqualValues(t, 1, patchedApp.Status.OperationState.RetryCount)
}

func TestProcessRequestedAppOperation_FailedRetryMessageTime(t *testing.T) {
	app := newFakeApp()
	app.Spec.Project = "invalid-project"
	app.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{},
		Retry: v1alpha1.RetryStrategy{
			Limit:   1,
			Backoff: &v1alpha1.Backoff{Duration: "2m", MaxDuration: "1h"},
		},
	}
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	start := time.Now()

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	message := patchedApp.Status.OperationState.Message

	assert.Contains(t, message, "Retrying attempt #1 at ")

	// The retry time is absolute rather than relative, because the message is persisted once and
	// never rewritten until the next attempt fails, so a relative delta would go stale on the object.
	match := regexp.MustCompile(`Retrying attempt #1 at (\S+)\.`).FindStringSubmatch(message)
	require.Len(t, match, 2)
	retryAt, err := time.Parse(time.RFC3339, match[1])
	require.NoError(t, err)
	// RFC3339 in UTC, so the time can't be mistaken for the reader's local time.
	assert.Equal(t, time.UTC, retryAt.Location())
	assert.WithinDuration(t, start.Add(2*time.Minute), retryAt, time.Minute)
}

func TestProcessRequestedAppOperation_RunningPreviouslyFailed(t *testing.T) {
	failedAttemptFinisedAt := time.Now().Add(-time.Minute * 5)
	app := newFakeApp()
	app.Operation = &v1alpha1.Operation{
		Sync:  &v1alpha1.SyncOperation{},
		Retry: v1alpha1.RetryStrategy{Limit: 1},
	}
	app.Status.OperationState.Operation = *app.Operation
	app.Status.OperationState.Phase = synccommon.OperationRunning
	app.Status.OperationState.RetryCount = 1
	app.Status.OperationState.FinishedAt = &metav1.Time{Time: failedAttemptFinisedAt}
	app.Status.OperationState.SyncResult.Resources = []*v1alpha1.ResourceResult{{
		Name:   "guestbook",
		Kind:   "Deployment",
		Group:  "apps",
		Status: synccommon.ResultCodeSyncFailed,
	}}

	data := &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}
	ctrl := newFakeController(t.Context(), data, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	require.NotNil(t, patchedApp.Status.OperationState.FinishedAt)
	assert.Equal(t, synccommon.OperationSucceeded, patchedApp.Status.OperationState.Phase)
	assert.Equal(t, "successfully synced (no more tasks)", patchedApp.Status.OperationState.Message)
	assert.Truef(t, patchedApp.Status.OperationState.FinishedAt.After(failedAttemptFinisedAt), "finishedAt was expected to be updated. The retry was not performed.")
}

func TestProcessRequestedAppOperation_RunningPreviouslyFailedBackoff(t *testing.T) {
	failedAttemptFinisedAt := time.Now().Add(-time.Second)
	app := newFakeApp()
	app.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{},
		Retry: v1alpha1.RetryStrategy{
			Limit: 1,
			Backoff: &v1alpha1.Backoff{
				Duration:    "1h",
				Factor:      new(int64(100)),
				MaxDuration: "1h",
			},
		},
	}
	app.Status.OperationState.Operation = *app.Operation
	app.Status.OperationState.Phase = synccommon.OperationRunning
	app.Status.OperationState.Message = "pending retry"
	app.Status.OperationState.RetryCount = 1
	app.Status.OperationState.FinishedAt = &metav1.Time{Time: failedAttemptFinisedAt}
	app.Status.OperationState.SyncResult.Resources = []*v1alpha1.ResourceResult{{
		Name:   "guestbook",
		Kind:   "Deployment",
		Group:  "apps",
		Status: synccommon.ResultCodeSyncFailed,
	}}

	data := &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}
	ctrl := newFakeController(t.Context(), data, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.PrependReactor("patch", "*", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		require.FailNow(t, "A patch should not have been called if the backoff has not passed")
		return true, &v1alpha1.Application{}, nil
	})

	ctrl.processRequestedAppOperation(app)
}

func TestProcessRequestedAppOperation_HasRetriesTerminated(t *testing.T) {
	app := newFakeApp()
	app.Operation = &v1alpha1.Operation{
		Sync:  &v1alpha1.SyncOperation{},
		Retry: v1alpha1.RetryStrategy{Limit: 10},
	}
	app.Status.OperationState.Operation = *app.Operation
	app.Status.OperationState.Phase = synccommon.OperationTerminating
	// No termination reason recorded on the operation state; the final message should not
	// gain a spurious "triggered by" suffix from unrelated leftover state.
	app.Status.OperationState.Message = ""

	data := &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}
	ctrl := newFakeController(t.Context(), data, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationFailed, patchedApp.Status.OperationState.Phase)
	assert.Equal(t, "Operation terminated", patchedApp.Status.OperationState.Message)
}

func TestProcessRequestedAppOperation_HasRetriesTerminatedWithUnrelatedMessage(t *testing.T) {
	app := newFakeApp()
	app.Operation = &v1alpha1.Operation{
		Sync:  &v1alpha1.SyncOperation{},
		Retry: v1alpha1.RetryStrategy{Limit: 10},
	}
	app.Status.OperationState.Operation = *app.Operation
	app.Status.OperationState.Phase = synccommon.OperationTerminating
	// The Terminate UI/API action only sets Phase to Terminating; it does not update
	// Message. This leftover message (e.g. from a prior sync attempt) must not be
	// mislabeled as the termination reason.
	app.Status.OperationState.Message = "dummy operation state message"

	data := &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}
	ctrl := newFakeController(t.Context(), data, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationFailed, patchedApp.Status.OperationState.Phase)
	assert.Equal(t, "Operation terminated", patchedApp.Status.OperationState.Message)
}

func TestProcessRequestedAppOperation_HasRetriesTerminatedWithSizeLimitCause(t *testing.T) {
	app := newFakeApp()
	app.Operation = &v1alpha1.Operation{
		Sync:  &v1alpha1.SyncOperation{},
		Retry: v1alpha1.RetryStrategy{Limit: 10},
	}
	app.Status.OperationState.Operation = *app.Operation
	app.Status.OperationState.Phase = synccommon.OperationTerminating
	// Only the size-limit fallback message (set by setOperationState when the operation
	// state could not be persisted) should be surfaced as the termination cause.
	sizeLimitMessage := operationStateSizeLimitMessagePrefix + " and could not be persisted. error: request entity too large"
	app.Status.OperationState.Message = sizeLimitMessage

	data := &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}
	ctrl := newFakeController(t.Context(), data, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationFailed, patchedApp.Status.OperationState.Phase)
	assert.Equal(t, "Operation terminated, triggered by "+sizeLimitMessage, patchedApp.Status.OperationState.Message)
}

type phaseSyncStateManager struct {
	AppStateManager
	phase synccommon.OperationPhase
}

func (m *phaseSyncStateManager) SyncAppState(_ context.Context, _ *v1alpha1.Application, _ *v1alpha1.AppProject, state *v1alpha1.OperationState) {
	state.Phase = m.phase
	state.Message = "waiting for completion of hook /Pod/hook"
}

func TestProcessRequestedAppOperation_TerminatedWhileSyncing(t *testing.T) {
	tests := []struct {
		name         string
		syncPhase    synccommon.OperationPhase
		retryLimit   int64
		retryStarts  bool
		newOperation bool
		failFirstGet bool
	}{
		{name: "terminated while syncing", syncPhase: synccommon.OperationRunning},
		{name: "terminated before a retry is scheduled", syncPhase: synccommon.OperationFailed, retryLimit: 1},
		{name: "terminated before a retry starts", syncPhase: synccommon.OperationRunning, retryLimit: 1, retryStarts: true},
		{name: "terminated before a new operation starts", syncPhase: synccommon.OperationRunning, newOperation: true},
		{name: "terminated while syncing and the first read fails", syncPhase: synccommon.OperationRunning, failFirstGet: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newFakeApp()
			app.Spec.Project = "default"
			app.Operation = &v1alpha1.Operation{
				Sync:  &v1alpha1.SyncOperation{},
				Retry: v1alpha1.RetryStrategy{Limit: tt.retryLimit},
			}
			if !tt.newOperation {
				app.Status.OperationState.Operation = *app.Operation
				app.Status.OperationState.Phase = synccommon.OperationRunning
				if !tt.retryStarts {
					app.Status.OperationState.FinishedAt = nil
				}
			}

			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, &defaultProj}}, nil)
			ctrl.appStateManager = &phaseSyncStateManager{AppStateManager: ctrl.appStateManager, phase: tt.syncPhase}
			fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
			gvr := v1alpha1.SchemeGroupVersion.WithResource("applications")
			terminate := func() error {
				obj, err := fakeAppCs.Tracker().Get(gvr, app.Namespace, app.Name)
				if err != nil {
					return err
				}
				stored := obj.(*v1alpha1.Application).DeepCopy()
				stored.Status.OperationState.Phase = synccommon.OperationTerminating
				return fakeAppCs.Tracker().Update(gvr, stored, app.Namespace)
			}
			require.NoError(t, terminate())
			if tt.failFirstGet {
				failed := false
				fakeAppCs.PrependReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
					if failed {
						return false, nil, nil
					}
					failed = true
					return true, nil, errors.New("connection refused")
				})
			}

			ctrl.processRequestedAppOperation(app)

			patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, patchedApp.Status.OperationState)
			assert.Equal(t, synccommon.OperationTerminating, patchedApp.Status.OperationState.Phase)
			assert.Equal(t, "operation is terminating", patchedApp.Status.OperationState.Message)
			assert.Nil(t, patchedApp.Status.OperationState.FinishedAt)
			assert.Equal(t, *app.Operation, patchedApp.Status.OperationState.Operation)
		})
	}
}

func TestSetOperationStateIfPhase(t *testing.T) {
	tests := []struct {
		name          string
		informerPhase synccommon.OperationPhase
		storedPhase   synccommon.OperationPhase
		tooLargePatch int
		wantPhase     synccommon.OperationPhase
		wantMessage   string
	}{
		{name: "writes when the stored phase matches", storedPhase: synccommon.OperationRunning, wantPhase: synccommon.OperationRunning, wantMessage: "waiting for completion of hook /Pod/hook"},
		{name: "writes when the stored operation state is empty", wantPhase: synccommon.OperationRunning, wantMessage: "waiting for completion of hook /Pod/hook"},
		{name: "keeps Terminating when the retried write is too large", storedPhase: synccommon.OperationTerminating, tooLargePatch: 2, wantPhase: synccommon.OperationTerminating, wantMessage: operationStateSizeLimitMessagePrefix},
		{name: "ends as Error when the write is still too large after terminating", informerPhase: synccommon.OperationTerminating, storedPhase: synccommon.OperationTerminating, tooLargePatch: 1, wantPhase: synccommon.OperationError, wantMessage: operationStateSizeLimitMessagePrefix},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newFakeApp()
			app.Operation = &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{},
			}
			app.Status.OperationState.Operation = *app.Operation
			app.Status.OperationState.Phase = synccommon.OperationRunning
			if tt.informerPhase != "" {
				app.Status.OperationState.Phase = tt.informerPhase
			}
			stored := app.DeepCopy()
			if tt.storedPhase == "" {
				stored.Status.OperationState = nil
			} else {
				stored.Status.OperationState.Phase = tt.storedPhase
			}
			patches := 0
			ctrl := newFakeControllerWithFailingPatch(t, &fakeData{apps: []runtime.Object{stored}}, func(_ kubetesting.PatchAction) bool {
				patches++
				return patches == tt.tooLargePatch
			})

			state := app.Status.OperationState.DeepCopy()
			state.Message = "waiting for completion of hook /Pod/hook"
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctrl.setOperationStateIfPhase(ctx, app, state, app.Status.OperationState.Phase)

			patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, patchedApp.Status.OperationState)
			assert.Equal(t, tt.wantPhase, patchedApp.Status.OperationState.Phase)
			assert.Contains(t, patchedApp.Status.OperationState.Message, tt.wantMessage)
		})
	}
}

func TestSetOperationStateIfPhase_ReadsAppOnlyAfterFailedPhaseTest(t *testing.T) {
	tests := []struct {
		name        string
		storedPhase synccommon.OperationPhase
		serverError bool
		wantGets    int
		wantPhase   synccommon.OperationPhase
	}{
		{name: "server error retries without reading the app", storedPhase: synccommon.OperationRunning, serverError: true, wantGets: 0, wantPhase: synccommon.OperationRunning},
		{name: "failed phase test reads the app", storedPhase: synccommon.OperationTerminating, wantGets: 1, wantPhase: synccommon.OperationTerminating},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newFakeApp()
			app.Operation = &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}
			app.Status.OperationState.Operation = *app.Operation
			app.Status.OperationState.Phase = synccommon.OperationRunning
			stored := app.DeepCopy()
			stored.Status.OperationState.Phase = tt.storedPhase

			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{stored}}, nil)
			fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
			patches := 0
			fakeAppCs.PrependReactor("patch", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
				patches++
				if tt.serverError && patches == 1 {
					return true, nil, apierrors.NewInternalError(errors.New("etcd unavailable"))
				}
				return false, nil, nil
			})
			gets := 0
			fakeAppCs.PrependReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
				gets++
				return false, nil, nil
			})

			state := app.Status.OperationState.DeepCopy()
			state.Message = "waiting for completion of hook /Pod/hook"
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctrl.setOperationStateIfPhase(ctx, app, state, synccommon.OperationRunning)

			assert.Equal(t, tt.wantGets, gets)
			assert.Equal(t, 2, patches)
			patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, patchedApp.Status.OperationState)
			assert.Equal(t, tt.wantPhase, patchedApp.Status.OperationState.Phase)
		})
	}
}

func TestProcessRequestedAppOperation_Successful(t *testing.T) {
	app := newFakeApp()
	app.Spec.Project = "default"
	app.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{},
	}
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponses: []*apiclient.ManifestResponse{{
			Manifests: []string{},
		}},
	}, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationSucceeded, patchedApp.Status.OperationState.Phase)
	assert.Equal(t, "successfully synced (no more tasks)", patchedApp.Status.OperationState.Message)
	ok, level := ctrl.isRefreshRequested(ctrl.toAppKey(app.Name))
	assert.True(t, ok)
	assert.Equal(t, CompareWithLatestForceResolve, level)
}

func TestProcessRequestedAppAutomatedOperation_Successful(t *testing.T) {
	app := newFakeApp()
	app.Spec.Project = "default"
	app.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{},
		InitiatedBy: v1alpha1.OperationInitiator{
			Automated: true,
		},
	}
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponses: []*apiclient.ManifestResponse{{
			Manifests: []string{},
		}},
	}, nil)

	ctrl.processRequestedAppOperation(app)

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	assert.Equal(t, synccommon.OperationSucceeded, patchedApp.Status.OperationState.Phase)
	assert.Equal(t, "successfully synced (no more tasks)", patchedApp.Status.OperationState.Message)
	ok, level := ctrl.isRefreshRequested(ctrl.toAppKey(app.Name))
	assert.True(t, ok)
	assert.Equal(t, CompareWithLatest, level)
}

func TestSetOperationState_EmptySyncRevisionClearsPreviousRevision(t *testing.T) {
	app := newFakeApp()
	require.Equal(t, "HEAD", app.Status.OperationState.Operation.Sync.Revision)

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app.DeepCopy()}}, nil)

	ctrl.setOperationState(t.Context(), app, &v1alpha1.OperationState{
		Phase:     synccommon.OperationRunning,
		StartedAt: metav1.Now(),
		Operation: v1alpha1.Operation{
			Sync:  &v1alpha1.SyncOperation{},
			Retry: v1alpha1.RetryStrategy{Limit: 5},
		},
	})

	patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, patchedApp.Status.OperationState)
	require.NotNil(t, patchedApp.Status.OperationState.Operation.Sync)
	assert.Empty(t, patchedApp.Status.OperationState.Operation.Sync.Revision,
		"empty Sync.Revision (omitempty) must clear the previous revision if empty instead of preserving it")
}

func TestProcessRequestedAppOperation_SyncTimeout(t *testing.T) {
	testCases := []struct {
		name            string
		startedSince    time.Duration
		syncTimeout     time.Duration
		retryAttempt    int
		currentPhase    synccommon.OperationPhase
		expectedPhase   synccommon.OperationPhase
		expectedMessage string
	}{{
		name:            "Continue when running operation has not exceeded timeout",
		syncTimeout:     time.Minute,
		startedSince:    30 * time.Second,
		currentPhase:    synccommon.OperationRunning,
		expectedPhase:   synccommon.OperationSucceeded,
		expectedMessage: "successfully synced (no more tasks)",
	}, {
		name:            "Continue when terminating operation has exceeded timeout",
		syncTimeout:     time.Minute,
		startedSince:    2 * time.Minute,
		currentPhase:    synccommon.OperationTerminating,
		expectedPhase:   synccommon.OperationFailed,
		expectedMessage: "Operation terminated",
	}, {
		name:            "Terminate when running operation exceeded timeout",
		syncTimeout:     time.Minute,
		startedSince:    2 * time.Minute,
		currentPhase:    synccommon.OperationRunning,
		expectedPhase:   synccommon.OperationFailed,
		expectedMessage: "Operation terminated, triggered by controller sync timeout",
	}, {
		name:            "Terminate when retried operation exceeded timeout",
		syncTimeout:     time.Minute,
		startedSince:    15 * time.Minute,
		currentPhase:    synccommon.OperationRunning,
		retryAttempt:    1,
		expectedPhase:   synccommon.OperationFailed,
		expectedMessage: "Operation terminated, triggered by controller sync timeout (retried 1 times).",
	}}
	for i := range testCases {
		tc := testCases[i]
		t.Run(fmt.Sprintf("case %d: %s", i, tc.name), func(t *testing.T) {
			app := newFakeApp()
			app.Spec.Project = "default"
			app.Operation = &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "HEAD",
				},
			}
			ctrl := newFakeController(t.Context(), &fakeData{
				apps: []runtime.Object{app, &defaultProj},
				manifestResponses: []*apiclient.ManifestResponse{{
					Manifests: []string{},
				}},
			}, nil)

			ctrl.syncTimeout = tc.syncTimeout
			app.Status.OperationState = &v1alpha1.OperationState{
				Operation: *app.Operation,
				Phase:     tc.currentPhase,
				StartedAt: metav1.NewTime(time.Now().Add(-tc.startedSince)),
			}
			if tc.retryAttempt > 0 {
				app.Status.OperationState.FinishedAt = new(metav1.NewTime(time.Now().Add(-tc.startedSince)))
				app.Status.OperationState.RetryCount = int64(tc.retryAttempt)
			}

			ctrl.processRequestedAppOperation(app)

			app, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.ObjectMeta.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.expectedPhase, app.Status.OperationState.Phase)
			assert.Equal(t, tc.expectedMessage, app.Status.OperationState.Message)
		})
	}
}

func TestProcessRequestedAppOperation_RequeuesOperation(t *testing.T) {
	t.Run("requeues with the max requeue interval by default", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Project = "default"
		app.Operation = &v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{},
		}
		ctrl := newFakeController(t.Context(), &fakeData{
			apps: []runtime.Object{app, &defaultProj},
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{},
			}},
		}, nil)
		rq := &recordingOperationQueue{TypedRateLimitingInterface: ctrl.appOperationQueue}
		ctrl.appOperationQueue = rq

		ctrl.processRequestedAppOperation(app)

		require.Len(t, rq.calls, 1)
		assert.Equal(t, ctrl.toAppKey(app.QualifiedName()), rq.calls[0].item)
		assert.Equal(t, appOperationMaxRequeueInterval, rq.calls[0].delay)
	})

	t.Run("caps the requeue delay by the remaining sync timeout", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Project = "default"
		app.Operation = &v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
		}
		ctrl := newFakeController(t.Context(), &fakeData{
			apps: []runtime.Object{app, &defaultProj},
			manifestResponses: []*apiclient.ManifestResponse{{
				Manifests: []string{},
			}},
		}, nil)
		ctrl.syncTimeout = 10 * time.Second
		app.Status.OperationState = &v1alpha1.OperationState{
			Operation: *app.Operation,
			Phase:     synccommon.OperationRunning,
			StartedAt: metav1.Now(),
		}
		rq := &recordingOperationQueue{TypedRateLimitingInterface: ctrl.appOperationQueue}
		ctrl.appOperationQueue = rq

		ctrl.processRequestedAppOperation(app)

		require.Len(t, rq.calls, 1)
		assert.Equal(t, ctrl.toAppKey(app.QualifiedName()), rq.calls[0].item)
		assert.Positive(t, rq.calls[0].delay)
		assert.LessOrEqual(t, rq.calls[0].delay, ctrl.syncTimeout)
		assert.Less(t, rq.calls[0].delay, appOperationMaxRequeueInterval)
	})

	t.Run("requeues after the remaining retry backoff", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Project = "default"
		app.Operation = &v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{},
			Retry: v1alpha1.RetryStrategy{
				Limit: 1,
				Backoff: &v1alpha1.Backoff{
					Duration:    "1h",
					Factor:      new(int64(100)),
					MaxDuration: "1h",
				},
			},
		}
		ctrl := newFakeController(t.Context(), &fakeData{
			apps: []runtime.Object{app, &defaultProj},
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
			},
		}, nil)
		app.Status.OperationState.Operation = *app.Operation
		app.Status.OperationState.Phase = synccommon.OperationRunning
		app.Status.OperationState.RetryCount = 1
		app.Status.OperationState.FinishedAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
		rq := &recordingOperationQueue{TypedRateLimitingInterface: ctrl.appOperationQueue}
		ctrl.appOperationQueue = rq

		ctrl.processRequestedAppOperation(app)

		require.Len(t, rq.calls, 1)
		assert.Equal(t, ctrl.toAppKey(app.QualifiedName()), rq.calls[0].item)
		// The retry backoff (~1h) governs the requeue, well beyond the default backstop.
		assert.Greater(t, rq.calls[0].delay, appOperationMaxRequeueInterval)
	})
}

func TestShouldProcessOperation(t *testing.T) {
	now := metav1.Now()
	testCases := []struct {
		name              string
		operation         *v1alpha1.Operation
		deletionTimestamp *metav1.Time
		expected          bool
	}{
		{
			name:     "no operation and no deletion timestamp",
			expected: false,
		},
		{
			name:      "operation is set",
			operation: &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}},
			expected:  true,
		},
		{
			name:              "deletion timestamp is set",
			deletionTimestamp: &now,
			expected:          true,
		},
		{
			name:              "both operation and deletion timestamp are set",
			operation:         &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}},
			deletionTimestamp: &now,
			expected:          true,
		},
	}

	ctrl := &ApplicationController{}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			app := newFakeApp()
			app.Operation = tc.operation
			app.DeletionTimestamp = tc.deletionTimestamp
			assert.Equal(t, tc.expected, ctrl.shouldProcessOperation(app))
		})
	}
}

func TestApplicationController_PersistAppStatus_FallbackOnSizeLimit(t *testing.T) {
	app := newFakeApp()
	app.Status.Health.Status = health.HealthStatusHealthy
	app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
	app.SetAnnotations(map[string]string{"foo": "bar", v1alpha1.AnnotationKeyRefresh: string(v1alpha1.RefreshTypeNormal)})

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	defaultReactor := fakeAppCs.ReactionChain[0]
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		return defaultReactor.React(action)
	})

	var patchCalls int
	var capturedPatches [][]byte
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		patchAction := action.(kubetesting.PatchAction)
		capturedPatches = append(capturedPatches, patchAction.GetPatch())
		if patchCalls == 1 {
			return true, nil, apierrors.NewRequestEntityTooLargeError("status too large")
		}
		return true, &v1alpha1.Application{}, nil
	})

	newStatus := app.Status.DeepCopy()
	newStatus.Sync.Status = v1alpha1.SyncStatusCodeOutOfSync
	newStatus.Resources = []v1alpha1.ResourceStatus{
		{Name: "bloat-1", Kind: "ConfigMap", Status: v1alpha1.SyncStatusCodeOutOfSync},
	}

	ctrl.persistAppStatus(t.Context(), app, newStatus)

	require.Equal(t, 2, patchCalls, "expected initial patch + fallback patch")

	var fallback map[string]any
	require.NoError(t, json.Unmarshal(capturedPatches[1], &fallback))

	status, ok := fallback["status"].(map[string]any)
	require.True(t, ok, "fallback patch should contain status")
	require.Len(t, fallback, 1, "fallback patch should contain only status")

	_, hasResources := status["resources"]
	assert.False(t, hasResources, "fallback patch should NOT contain status.resources")

	conditions, ok := status["conditions"].([]any)
	require.True(t, ok, "fallback patch should contain status.conditions")
	require.Len(t, conditions, 1)
	cond := conditions[0].(map[string]any)
	assert.Equal(t, v1alpha1.ApplicationConditionUnknownError, cond["type"])
	assert.Contains(t, cond["message"], "exceeds the Kubernetes resource size limit")
}

func TestApplicationController_PersistAppStatus_NonSizeLimitErrorNoFallback(t *testing.T) {
	app := newFakeApp()
	app.Status.Health.Status = health.HealthStatusHealthy
	app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	defaultReactor := fakeAppCs.ReactionChain[0]
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		return defaultReactor.React(action)
	})

	var patchCalls int
	var capturedPatches [][]byte
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		patchAction := action.(kubetesting.PatchAction)
		capturedPatches = append(capturedPatches, patchAction.GetPatch())
		return true, nil, errors.New("boom")
	})

	newStatus := app.Status.DeepCopy()
	newStatus.Sync.Status = v1alpha1.SyncStatusCodeOutOfSync

	ctrl.persistAppStatus(t.Context(), app, newStatus)

	assert.Equal(t, 1, patchCalls, "non-size-limit errors should NOT trigger fallback patch")

	var patch map[string]any
	require.NoError(t, json.Unmarshal(capturedPatches[0], &patch))

	_, ok := patch["status"].(map[string]any)
	require.True(t, ok, "patch should contain status")
	require.Len(t, patch, 1, "patch should contain only status")
}

func TestApplicationController_PersistAppStatus_FallbackMessageContainsUserGuidance(t *testing.T) {
	app := newFakeApp()
	app.Status.Health.Status = health.HealthStatusHealthy
	app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	defaultReactor := fakeAppCs.ReactionChain[0]
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		return defaultReactor.React(action)
	})

	var patchCalls int
	var capturedPatches [][]byte
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		patchAction := action.(kubetesting.PatchAction)
		capturedPatches = append(capturedPatches, patchAction.GetPatch())
		if patchCalls == 1 {
			return true, nil, apierrors.NewRequestEntityTooLargeError("status too large")
		}
		return true, &v1alpha1.Application{}, nil
	})

	newStatus := app.Status.DeepCopy()
	newStatus.Sync.Status = v1alpha1.SyncStatusCodeOutOfSync
	newStatus.Resources = []v1alpha1.ResourceStatus{
		{Name: "bloat-1", Kind: "ConfigMap", Status: v1alpha1.SyncStatusCodeOutOfSync},
	}

	ctrl.persistAppStatus(t.Context(), app, newStatus)

	require.Equal(t, 2, patchCalls, "expected initial patch + fallback patch")

	var fallback map[string]any
	require.NoError(t, json.Unmarshal(capturedPatches[1], &fallback))

	status := fallback["status"].(map[string]any)
	conditions := status["conditions"].([]any)
	require.Len(t, conditions, 1)
	message, ok := conditions[0].(map[string]any)["message"].(string)
	require.True(t, ok, "fallback condition should have a string message")

	// The fallback message must tell the user what happened, that the displayed
	// status may be stale, and give them actionable remediation steps. These
	// substrings are asserted explicitly so the user-facing guidance cannot
	// regress silently.
	assert.Contains(t, message, "exceeds the Kubernetes resource size limit")
	assert.Contains(t, message, "could not be persisted")
	assert.Contains(t, message, "displayed status may be stale")
	assert.Contains(t, message, "Reduce the number of managed resources")
	assert.Contains(t, message, "ApplyOutOfSyncOnly=true")
	assert.Contains(t, message, "spec.revisionHistoryLimit")
	assert.Contains(t, message, "split the Application")
}

func TestApplicationController_PersistAppStatus_FallbackPatchAlsoFails(t *testing.T) {
	app := newFakeApp()
	app.Status.Health.Status = health.HealthStatusHealthy
	app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	defaultReactor := fakeAppCs.ReactionChain[0]
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		return defaultReactor.React(action)
	})

	var patchCalls int
	fakeAppCs.AddReactor("patch", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		if patchCalls == 1 {
			return true, nil, apierrors.NewRequestEntityTooLargeError("status too large")
		}
		return true, nil, errors.New("fallback patch failed")
	})

	newStatus := app.Status.DeepCopy()
	newStatus.Sync.Status = v1alpha1.SyncStatusCodeOutOfSync
	newStatus.Resources = []v1alpha1.ResourceStatus{
		{Name: "bloat-1", Kind: "ConfigMap", Status: v1alpha1.SyncStatusCodeOutOfSync},
	}

	// Must not panic or block when the fallback patch also fails — the error
	// should be logged and persistAppStatus should return normally.
	assert.NotPanics(t, func() {
		ctrl.persistAppStatus(t.Context(), app, newStatus)
	})

	assert.Equal(t, 2, patchCalls, "fallback patch should be attempted exactly once after initial size-limit failure")
}

// mockHostsCache serves livePods and index from GetClusterHosts, counting calls.
func mockHostsCache(livePods map[kube.ResourceKey]statecache.PodInfo, index *statecache.ClusterHosts) (*mockstatecache.LiveStateCache, *atomic.Int32) {
	calls := &atomic.Int32{}
	stateCache := &mockstatecache.LiveStateCache{}
	stateCache.EXPECT().GetClusterHosts(mock.Anything, mock.Anything).RunAndReturn(
		func(_ *v1alpha1.Cluster, _ []kube.ResourceKey) (map[kube.ResourceKey]statecache.PodInfo, *statecache.ClusterHosts, error) {
			calls.Add(1)
			return livePods, index, nil
		}).Maybe()
	return stateCache, calls
}

func TestGetAppHosts(t *testing.T) {
	cpu := func(q string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(q)}
	}
	app := newFakeApp()
	cluster := &v1alpha1.Cluster{Server: "test", Name: "test"}
	pod1 := kube.NewResourceKey("", kube.PodKind, "default", "pod1")
	pod2 := kube.NewResourceKey("", kube.PodKind, "default", "pod2")
	appNodes := []v1alpha1.ResourceNode{{Name: "pod1", Namespace: "default", Kind: kube.PodKind}}
	index := &statecache.ClusterHosts{
		Nodes: map[string]statecache.NodeInfo{"minikube": {
			Name:       "minikube",
			SystemInfo: corev1.NodeSystemInfo{OSImage: "debian"},
			Capacity:   cpu("5"),
			Labels:     map[string]string{"label1": "value1", "label2": "value2", "label3": "value3"},
		}},
		Pods: map[kube.ResourceKey]statecache.PodInfo{
			pod1: {NodeName: "minikube", ResourceRequests: cpu("1")},
			pod2: {NodeName: "minikube", ResourceRequests: cpu("2")},
		},
		RequestsByNode: map[string]map[corev1.ResourceName]int64{"minikube": {corev1.ResourceCPU: 3000}},
	}
	newCtrl := func(t *testing.T) *ApplicationController {
		t.Helper()
		return newFakeController(t.Context(), &fakeData{
			apps:          []runtime.Object{app, &defaultProj},
			configMapData: map[string]string{"application.allowedNodeLabels": "label1,label2"},
		}, nil)
	}

	t.Run("splits node requests between the app and its neighbors", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.stateCache, _ = mockHostsCache(map[kube.ResourceKey]statecache.PodInfo{pod1: index.Pods[pod1]}, index)
		hosts, err := ctrl.getAppHosts(cluster, app, appNodes)
		require.NoError(t, err)
		assert.Equal(t, []v1alpha1.HostInfo{{
			Name:       "minikube",
			SystemInfo: corev1.NodeSystemInfo{OSImage: "debian"},
			ResourcesInfo: []v1alpha1.HostResourceInfo{{
				ResourceName: corev1.ResourceCPU, Capacity: 5000, RequestedByApp: 1000, RequestedByNeighbors: 2000,
			}},
			Labels: map[string]string{"label1": "value1", "label2": "value2"},
		}}, hosts)
	})

	t.Run("uses the app's live pods over the index's copy", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.stateCache, _ = mockHostsCache(map[kube.ResourceKey]statecache.PodInfo{
			pod1: {NodeName: "minikube", ResourceRequests: cpu("3")},
		}, index)
		hosts, err := ctrl.getAppHosts(cluster, app, appNodes)
		require.NoError(t, err)
		require.Len(t, hosts, 1)
		assert.Equal(t, int64(3000), hosts[0].ResourcesInfo[0].RequestedByApp)
		// The index still holds the old request; neighbors must not absorb the change.
		assert.Equal(t, int64(2000), hosts[0].ResourcesInfo[0].RequestedByNeighbors)
	})

	t.Run("subtracts a pod listed twice once", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.stateCache, _ = mockHostsCache(map[kube.ResourceKey]statecache.PodInfo{pod1: index.Pods[pod1]}, index)
		hosts, err := ctrl.getAppHosts(cluster, app, append(appNodes, appNodes...))
		require.NoError(t, err)
		require.Len(t, hosts, 1)
		assert.Equal(t, int64(2000), hosts[0].ResourcesInfo[0].RequestedByNeighbors)
	})

	t.Run("skips the cache for apps without pods", func(t *testing.T) {
		ctrl := newCtrl(t)
		var calls *atomic.Int32
		ctrl.stateCache, calls = mockHostsCache(nil, index)
		hosts, err := ctrl.getAppHosts(cluster, app, nil)
		require.NoError(t, err)
		assert.Empty(t, hosts)
		assert.Equal(t, int32(0), calls.Load())
	})

	t.Run("has no hosts while the app's pods are unscheduled", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.stateCache, _ = mockHostsCache(map[kube.ResourceKey]statecache.PodInfo{pod1: {}}, nil)
		hosts, err := ctrl.getAppHosts(cluster, app, appNodes)
		require.NoError(t, err)
		assert.Empty(t, hosts)
	})
}

func TestMetricsExpiration(t *testing.T) {
	app := newFakeApp()
	// Check expiration is disabled by default
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	assert.False(t, ctrl.metricsServer.HasExpiration())
	// Check expiration is enabled if set
	ctrl = newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}, metricsCacheExpiration: 10 * time.Second}, nil)
	assert.True(t, ctrl.metricsServer.HasExpiration())
}

func TestToAppKey(t *testing.T) {
	ctrl := newFakeController(t.Context(), &fakeData{}, nil)
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"From instance name", "foo_bar", "foo/bar"},
		{"From qualified name", "foo/bar", "foo/bar"},
		{"From unqualified name", "bar", ctrl.namespace + "/bar"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, ctrl.toAppKey(tt.input))
		})
	}
}

func Test_canProcessApp(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	ctrl.applicationNamespaces = []string{"good"}
	t.Run("without cluster filter, good namespace", func(t *testing.T) {
		app.Namespace = "good"
		canProcess := ctrl.canProcessApp(app)
		assert.True(t, canProcess)
	})
	t.Run("without cluster filter, bad namespace", func(t *testing.T) {
		app.Namespace = "bad"
		canProcess := ctrl.canProcessApp(app)
		assert.False(t, canProcess)
	})
	t.Run("with cluster filter, good namespace", func(t *testing.T) {
		app.Namespace = "good"
		canProcess := ctrl.canProcessApp(app)
		assert.True(t, canProcess)
	})
	t.Run("with cluster filter, bad namespace", func(t *testing.T) {
		app.Namespace = "bad"
		canProcess := ctrl.canProcessApp(app)
		assert.False(t, canProcess)
	})
}

func Test_canProcessAppSkipReconcileAnnotation(t *testing.T) {
	appSkipReconcileInvalid := newFakeApp()
	appSkipReconcileInvalid.Annotations = map[string]string{common.AnnotationKeyAppSkipReconcile: "invalid-value"}
	appSkipReconcileFalse := newFakeApp()
	appSkipReconcileFalse.Annotations = map[string]string{common.AnnotationKeyAppSkipReconcile: "false"}
	appSkipReconcileTrue := newFakeApp()
	appSkipReconcileTrue.Annotations = map[string]string{common.AnnotationKeyAppSkipReconcile: "true"}
	ctrl := newFakeController(t.Context(), &fakeData{}, nil)
	tests := []struct {
		name     string
		input    any
		expected bool
	}{
		{"No skip reconcile annotation", newFakeApp(), true},
		{"Contains skip reconcile annotation ", appSkipReconcileInvalid, true},
		{"Contains skip reconcile annotation value false", appSkipReconcileFalse, true},
		{"Contains skip reconcile annotation value true", appSkipReconcileTrue, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, ctrl.canProcessApp(tt.input))
		})
	}
}

func Test_syncDeleteOption(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	cm := newFakeCM()
	t.Run("without delete option object is deleted", func(t *testing.T) {
		cmObj := kube.MustToUnstructured(&cm)
		assert.True(t, ctrl.shouldBeDeleted(app, cmObj))
	})
	t.Run("with delete set to false object is retained", func(t *testing.T) {
		cmObj := kube.MustToUnstructured(&cm)
		cmObj.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-options": "Delete=false"})
		assert.False(t, ctrl.shouldBeDeleted(app, cmObj))
	})
	t.Run("with delete set to false object is retained", func(t *testing.T) {
		cmObj := kube.MustToUnstructured(&cm)
		cmObj.SetAnnotations(map[string]string{"helm.sh/resource-policy": "keep"})
		assert.False(t, ctrl.shouldBeDeleted(app, cmObj))
	})

	t.Run("delete set on the app level", func(t *testing.T) {
		newApp := app.DeepCopy()
		newApp.Spec.SyncPolicy.SyncOptions = []string{"Delete=false"}
		cmObj := kube.MustToUnstructured(&cm)
		cmObj.SetAnnotations(map[string]string{})
		assert.False(t, ctrl.shouldBeDeleted(newApp, cmObj))
	})
	t.Run("delete should be overridden on the resource", func(t *testing.T) {
		newApp := app.DeepCopy()
		newApp.Spec.SyncPolicy.SyncOptions = []string{"Delete=false"}
		cmObj := kube.MustToUnstructured(&cm)
		cmObj.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-options": "Delete=foo"})
		assert.True(t, ctrl.shouldBeDeleted(newApp, cmObj))
	})
}

func TestAddControllerNamespace(t *testing.T) {
	t.Run("set controllerNamespace when the app is in the controller namespace", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{
			apps:             []runtime.Object{app, &defaultProj},
			manifestResponse: &apiclient.ManifestResponse{},
		}, nil)

		ctrl.processAppRefreshQueueItem()

		updatedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(ctrl.namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, test.FakeArgoCDNamespace, updatedApp.Status.ControllerNamespace)
	})
	t.Run("set controllerNamespace when the app is in another namespace than the controller", func(t *testing.T) {
		appNamespace := "app-namespace"

		app := newFakeApp()
		app.Namespace = appNamespace
		proj := defaultProj
		proj.Spec.SourceNamespaces = []string{appNamespace}
		ctrl := newFakeController(t.Context(), &fakeData{
			apps:                  []runtime.Object{app, &proj},
			manifestResponse:      &apiclient.ManifestResponse{},
			applicationNamespaces: []string{appNamespace},
		}, nil)

		ctrl.processAppRefreshQueueItem()

		updatedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(appNamespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, test.FakeArgoCDNamespace, updatedApp.Status.ControllerNamespace)
	})
}

func TestHelmValuesObjectHasReplaceStrategy(t *testing.T) {
	app := v1alpha1.Application{
		Status: v1alpha1.ApplicationStatus{Sync: v1alpha1.SyncStatus{ComparedTo: v1alpha1.ComparedTo{
			Source: v1alpha1.ApplicationSource{
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValuesObject: &runtime.RawExtension{
						Object: &unstructured.Unstructured{Object: map[string]any{"key": []string{"value"}}},
					},
				},
			},
		}}},
	}

	appModified := v1alpha1.Application{
		Status: v1alpha1.ApplicationStatus{Sync: v1alpha1.SyncStatus{ComparedTo: v1alpha1.ComparedTo{
			Source: v1alpha1.ApplicationSource{
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValuesObject: &runtime.RawExtension{
						Object: &unstructured.Unstructured{Object: map[string]any{"key": []string{"value-modified1"}}},
					},
				},
			},
		}}},
	}

	patch, _, err := createMergePatch(
		app,
		appModified)
	require.NoError(t, err)
	assert.JSONEq(t, `{"status":{"sync":{"comparedTo":{"source":{"helm":{"valuesObject":{"key":["value-modified1"]}}}}}}}`, string(patch))
}

func TestAppStatusIsReplaced(t *testing.T) {
	original := &v1alpha1.ApplicationStatus{Sync: v1alpha1.SyncStatus{
		ComparedTo: v1alpha1.ComparedTo{
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://mycluster",
			},
		},
	}}

	updated := &v1alpha1.ApplicationStatus{Sync: v1alpha1.SyncStatus{
		ComparedTo: v1alpha1.ComparedTo{
			Destination: v1alpha1.ApplicationDestination{
				Name: "mycluster",
			},
		},
	}}

	patchData, ok, err := createMergePatch(original, updated)

	require.NoError(t, err)
	require.True(t, ok)
	patchObj := map[string]any{}
	require.NoError(t, json.Unmarshal(patchData, &patchObj))

	val, has, err := unstructured.NestedFieldNoCopy(patchObj, "sync", "comparedTo", "destination", "server")
	require.NoError(t, err)
	require.True(t, has)
	require.Nil(t, val)
}

func TestAlreadyAttemptSync(t *testing.T) {
	app := newFakeApp()
	defaultRevision := app.Status.OperationState.SyncResult.Revision

	t.Run("no operation state", func(t *testing.T) {
		app := app.DeepCopy()
		app.Status.OperationState = nil
		attempted, _, _ := alreadyAttemptedSync(app, []string{defaultRevision}, true)
		assert.False(t, attempted)
	})

	t.Run("no sync result for running sync", func(t *testing.T) {
		app := app.DeepCopy()
		app.Status.OperationState.SyncResult = nil
		app.Status.OperationState.Phase = synccommon.OperationRunning
		attempted, _, _ := alreadyAttemptedSync(app, []string{defaultRevision}, true)
		assert.False(t, attempted)
	})

	t.Run("no sync result for completed sync", func(t *testing.T) {
		app := app.DeepCopy()
		app.Status.OperationState.SyncResult = nil
		app.Status.OperationState.Phase = synccommon.OperationError
		attempted, _, _ := alreadyAttemptedSync(app, []string{defaultRevision}, true)
		assert.True(t, attempted)
	})

	t.Run("single source", func(t *testing.T) {
		t.Run("no revision", func(t *testing.T) {
			attempted, _, _ := alreadyAttemptedSync(app, []string{}, true)
			assert.False(t, attempted)
		})

		t.Run("empty revision", func(t *testing.T) {
			attempted, _, _ := alreadyAttemptedSync(app, []string{""}, true)
			assert.False(t, attempted)
		})

		t.Run("too many revision", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Revision = "sha"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha", "sha2"}, true)
			assert.False(t, attempted)
		})

		t.Run("same manifest, same SHA with changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Revision = "sha"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha"}, true)
			assert.True(t, attempted)
		})

		t.Run("same manifest, different SHA with changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Revision = "sha1"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha2"}, true)
			assert.False(t, attempted)
		})

		t.Run("same manifest, different SHA without changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Revision = "sha1"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha2"}, false)
			assert.True(t, attempted)
		})

		t.Run("different manifest, same SHA with changes", func(t *testing.T) {
			// This test represents the case where the user changed a source's target revision to a new branch, but it
			// points to the same revision as the old branch. We currently do not consider this as having been "already
			// attempted." In the future we may want to short-circuit the auto-sync in these cases.
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Source = v1alpha1.ApplicationSource{TargetRevision: "branch1"}
			app.Spec.Source = &v1alpha1.ApplicationSource{TargetRevision: "branch2"}
			app.Status.OperationState.SyncResult.Revision = "sha"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha"}, true)
			assert.False(t, attempted)
		})

		t.Run("different manifest, different SHA with changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Source = v1alpha1.ApplicationSource{Path: "folder1"}
			app.Spec.Source = &v1alpha1.ApplicationSource{Path: "folder2"}
			app.Status.OperationState.SyncResult.Revision = "sha1"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha2"}, true)
			assert.False(t, attempted)
		})

		t.Run("different manifest, different SHA without changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Source = v1alpha1.ApplicationSource{Path: "folder1"}
			app.Spec.Source = &v1alpha1.ApplicationSource{Path: "folder2"}
			app.Status.OperationState.SyncResult.Revision = "sha1"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha2"}, false)
			assert.False(t, attempted)
		})

		t.Run("different manifest, same SHA without changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Source = v1alpha1.ApplicationSource{Path: "folder1"}
			app.Spec.Source = &v1alpha1.ApplicationSource{Path: "folder2"}
			app.Status.OperationState.SyncResult.Revision = "sha"
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha"}, false)
			assert.False(t, attempted)
		})
	})

	t.Run("multi-source", func(t *testing.T) {
		app := app.DeepCopy()
		app.Status.OperationState.SyncResult.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder2"}}
		app.Spec.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder2"}}

		t.Run("same manifest, same SHAs with changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Revisions = []string{"sha_a", "sha_b"}
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha_a", "sha_b"}, true)
			assert.True(t, attempted)
		})

		t.Run("same manifest, different SHAs with changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Revisions = []string{"sha_a_=", "sha_b_1"}
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha_a_2", "sha_b_2"}, true)
			assert.False(t, attempted)
		})

		t.Run("same manifest, different SHA without changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Revisions = []string{"sha_a_=", "sha_b_1"}
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha_a_2", "sha_b_2"}, false)
			assert.True(t, attempted)
		})

		t.Run("different manifest, same SHA with changes", func(t *testing.T) {
			// This test represents the case where the user changed a source's target revision to a new branch, but it
			// points to the same revision as the old branch. We currently do not consider this as having been "already
			// attempted." In the future we may want to short-circuit the auto-sync in these cases.
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Sources = []v1alpha1.ApplicationSource{{TargetRevision: "branch1"}, {TargetRevision: "branch2"}}
			app.Spec.Sources = []v1alpha1.ApplicationSource{{TargetRevision: "branch1"}, {TargetRevision: "branch3"}}
			app.Status.OperationState.SyncResult.Revisions = []string{"sha_a_2", "sha_b_2"}
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha_a_2", "sha_b_2"}, false)
			assert.False(t, attempted)
		})

		t.Run("different manifest, different SHA with changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder2"}}
			app.Spec.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder3"}}
			app.Status.OperationState.SyncResult.Revisions = []string{"sha_a", "sha_b"}
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha_a", "sha_b_2"}, true)
			assert.False(t, attempted)
		})

		t.Run("different manifest, different SHA without changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder2"}}
			app.Spec.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder3"}}
			app.Status.OperationState.SyncResult.Revisions = []string{"sha_a", "sha_b"}
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha_a", "sha_b_2"}, false)
			assert.False(t, attempted)
		})

		t.Run("different manifest, same SHA without changes", func(t *testing.T) {
			app := app.DeepCopy()
			app.Status.OperationState.SyncResult.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder2"}}
			app.Spec.Sources = []v1alpha1.ApplicationSource{{Path: "folder1"}, {Path: "folder3"}}
			app.Status.OperationState.SyncResult.Revisions = []string{"sha_a", "sha_b"}
			attempted, _, _ := alreadyAttemptedSync(app, []string{"sha_a", "sha_b"}, false)
			assert.False(t, attempted)
		})
	})
}

func assertDurationAround(t *testing.T, expected time.Duration, actual time.Duration) {
	t.Helper()
	delta := time.Second / 2
	assert.GreaterOrEqual(t, expected, actual-delta)
	assert.LessOrEqual(t, expected, actual+delta)
}

func TestSelfHealRemainingBackoff(t *testing.T) {
	ctrl := newFakeController(t.Context(), &fakeData{}, nil)
	ctrl.selfHealBackoff = &wait.Backoff{
		Factor:   3,
		Duration: 2 * time.Second,
		Cap:      2 * time.Minute,
	}
	app := &v1alpha1.Application{
		Status: v1alpha1.ApplicationStatus{
			OperationState: &v1alpha1.OperationState{
				Operation: v1alpha1.Operation{
					Sync: &v1alpha1.SyncOperation{},
				},
			},
		},
	}

	testCases := []struct {
		attempts         int
		finishedAt       *metav1.Time
		expectedDuration time.Duration
		shouldSelfHeal   bool
	}{{
		attempts:         0,
		finishedAt:       new(metav1.Now()),
		expectedDuration: 0,
		shouldSelfHeal:   true,
	}, {
		attempts:         1,
		finishedAt:       new(metav1.Now()),
		expectedDuration: 2 * time.Second,
		shouldSelfHeal:   false,
	}, {
		attempts:         2,
		finishedAt:       new(metav1.Now()),
		expectedDuration: 6 * time.Second,
		shouldSelfHeal:   false,
	}, {
		attempts:         3,
		finishedAt:       nil,
		expectedDuration: 18 * time.Second,
		shouldSelfHeal:   false,
	}, {
		attempts:         4,
		finishedAt:       nil,
		expectedDuration: 54 * time.Second,
		shouldSelfHeal:   false,
	}, {
		attempts:         5,
		finishedAt:       nil,
		expectedDuration: 120 * time.Second,
		shouldSelfHeal:   false,
	}, {
		attempts:         6,
		finishedAt:       nil,
		expectedDuration: 120 * time.Second,
		shouldSelfHeal:   false,
	}, {
		attempts:         6,
		finishedAt:       new(metav1.Now()),
		expectedDuration: 120 * time.Second,
		shouldSelfHeal:   false,
	}, {
		attempts:         40,
		finishedAt:       &metav1.Time{Time: time.Now().Add(-1 * time.Minute)},
		expectedDuration: 60 * time.Second,
		shouldSelfHeal:   false,
	}}

	for i := range testCases {
		tc := testCases[i]
		t.Run(fmt.Sprintf("test case %d", i), func(t *testing.T) {
			app.Status.OperationState.FinishedAt = tc.finishedAt
			duration := ctrl.selfHealRemainingBackoff(app, tc.attempts)
			shouldSelfHeal := duration <= 0
			require.Equal(t, tc.shouldSelfHeal, shouldSelfHeal)
			assertDurationAround(t, tc.expectedDuration, duration)
		})
	}
}

func TestPersistReconciliationStatus_AnnotationManagement(t *testing.T) {
	t.Run("persistReconciliationStatus deletes only refresh annotation", func(t *testing.T) {
		app := newFakeApp()
		timestamp := time.Now().Format(time.RFC3339Nano)
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh:          string(v1alpha1.RefreshTypeNormal),
			v1alpha1.AnnotationKeyHydrate:          string(v1alpha1.HydrateTypeNormal),
			v1alpha1.AnnotationKeyRefreshTimestamp: timestamp,
			v1alpha1.AnnotationKeyHydrateTimestamp: timestamp,
			"other-annotation":                     "other-value",
		}
		app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
		app.Status.Health.Status = health.HealthStatusHealthy

		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		origApp := app.DeepCopy()
		newStatus := app.Status.DeepCopy()

		ctrl.persistReconciliationStatus(t.Context(), origApp, newStatus)

		// Verify the patch was created correctly
		patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)

		// Refresh annotation should be deleted
		_, hasRefresh := patchedApp.Annotations[v1alpha1.AnnotationKeyRefresh]
		assert.False(t, hasRefresh, "refresh annotation should be deleted")

		_, hasRefreshTimestamp := patchedApp.Annotations[v1alpha1.AnnotationKeyRefreshTimestamp]
		assert.False(t, hasRefreshTimestamp, "refresh-timestamp annotation should be deleted")

		// Hydrate annotation should still exist
		hydrateValue, hasHydrate := patchedApp.Annotations[v1alpha1.AnnotationKeyHydrate]
		assert.True(t, hasHydrate, "hydrate annotation should still exist")
		assert.Equal(t, string(v1alpha1.HydrateTypeNormal), hydrateValue)

		hydrateTimestampValue, hasHydrateTimestamp := patchedApp.Annotations[v1alpha1.AnnotationKeyHydrateTimestamp]
		assert.True(t, hasHydrateTimestamp, "hydrate-timestamp annotation should still exist")
		assert.Equal(t, timestamp, hydrateTimestampValue)

		// Other annotations should be preserved
		otherValue, hasOther := patchedApp.Annotations["other-annotation"]
		assert.True(t, hasOther, "other annotations should be preserved")
		assert.Equal(t, "other-value", otherValue)
	})
	t.Run("persistReconciliationStatus does not patch when there are unrelated annotations", func(t *testing.T) {
		app := newFakeApp()
		app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
		app.Status.Health.Status = health.HealthStatusHealthy
		app.Annotations = map[string]string{
			"other-annotation": "other-value",
		}

		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		appCs := ctrl.applicationClientset.(*appclientset.Clientset)
		appCs.ReactionChain = nil
		var patchCalls int
		appCs.AddReactor("patch", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			patchCalls++
			return true, app, nil
		})

		origApp := app.DeepCopy()
		newStatus := app.Status.DeepCopy()

		ctrl.persistReconciliationStatus(t.Context(), origApp, newStatus)
		// Verify no patch was performed
		assert.Zero(t, patchCalls)
	})
	t.Run("persistReconciliationStatus does not patch when there are no annotations", func(t *testing.T) {
		app := newFakeApp()
		app.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
		app.Status.Health.Status = health.HealthStatusHealthy

		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		appCs := ctrl.applicationClientset.(*appclientset.Clientset)
		appCs.ReactionChain = nil
		var patchCalls int
		appCs.AddReactor("patch", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			patchCalls++
			return true, app, nil
		})

		origApp := app.DeepCopy()
		newStatus := app.Status.DeepCopy()

		ctrl.persistReconciliationStatus(t.Context(), origApp, newStatus)
		// Verify no patch was performed
		assert.Zero(t, patchCalls)
	})
}

func TestHandleRefreshAnnotation(t *testing.T) {
	ts1 := time.Now().Format(time.RFC3339Nano)
	ts2 := time.Now().Add(time.Second).Format(time.RFC3339Nano)

	// unprocessableErr simulates the HTTP 422 the API server returns when a
	// JSON Patch "test" operation fails (e.g. the timestamp changed).
	unprocessableErr := func(appName string) error {
		return apierrors.NewInvalid(schema.GroupKind{}, appName, nil)
	}

	type patchOp struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value string `json:"value,omitempty"`
	}
	parsePatch := func(t *testing.T, action kubetesting.Action) []patchOp {
		t.Helper()
		var ops []patchOp
		require.NoError(t, json.Unmarshal(action.(kubetesting.PatchAction).GetPatch(), &ops))
		return ops
	}

	refreshPath := "/metadata/annotations/argocd.argoproj.io~1refresh"
	refreshTSPath := "/metadata/annotations/argocd.argoproj.io~1refresh-timestamp"

	t.Run("removes both refresh annotations on success", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh:          string(v1alpha1.RefreshTypeNormal),
			v1alpha1.AnnotationKeyRefreshTimestamp: ts1,
			"other":                                "value",
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)

		patched, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		_, hasRefresh := patched.Annotations[v1alpha1.AnnotationKeyRefresh]
		assert.False(t, hasRefresh, "refresh annotation should be removed")
		_, hasTS := patched.Annotations[v1alpha1.AnnotationKeyRefreshTimestamp]
		assert.False(t, hasTS, "refresh-timestamp annotation should be removed")
		assert.Equal(t, "value", patched.Annotations["other"], "unrelated annotations should be preserved")
	})

	t.Run("removes both hydrate annotations on success", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyHydrate:          string(v1alpha1.HydrateTypeNormal),
			v1alpha1.AnnotationKeyHydrateTimestamp: ts1,
			"other":                                "value",
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyHydrate, v1alpha1.AnnotationKeyHydrateTimestamp)

		patched, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		_, hasHydrate := patched.Annotations[v1alpha1.AnnotationKeyHydrate]
		assert.False(t, hasHydrate, "hydrate annotation should be removed")
		_, hasTS := patched.Annotations[v1alpha1.AnnotationKeyHydrateTimestamp]
		assert.False(t, hasTS, "hydrate-timestamp annotation should be removed")
		assert.Equal(t, "value", patched.Annotations["other"], "unrelated annotations should be preserved")
	})

	t.Run("removes main annotation when timestamp annotation is absent", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh: string(v1alpha1.RefreshTypeHard),
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)

		patched, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		_, hasRefresh := patched.Annotations[v1alpha1.AnnotationKeyRefresh]
		assert.False(t, hasRefresh, "refresh annotation should be removed even without a timestamp companion")
	})

	t.Run("no-op when neither annotation is present", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		var patchCalls int
		fakeAppCs.PrependReactor("patch", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			time.Sleep(1 * time.Millisecond)
			patchCalls++
			return false, nil, nil
		})

		duration := ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)

		assert.Equal(t, 0, patchCalls, "no API call should be made when annotations are absent")
		assert.Zero(t, duration, "duration should be zero when no patch call is made")
	})

	t.Run("leaves annotations in place when a newer refresh arrived during reconcile", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh:          string(v1alpha1.RefreshTypeNormal),
			v1alpha1.AnnotationKeyRefreshTimestamp: ts1,
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.ReactionChain = nil

		// Simulate a concurrent refresh: the live object now carries a newer timestamp.
		appWithNewTimestamp := app.DeepCopy()
		appWithNewTimestamp.Annotations[v1alpha1.AnnotationKeyRefreshTimestamp] = ts2

		var getCalls, patchCalls int
		var capturedPatches [][]patchOp
		fakeAppCs.AddReactor("get", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			getCalls++
			return true, appWithNewTimestamp, nil
		})
		fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
			time.Sleep(time.Millisecond)
			patchCalls++
			capturedPatches = append(capturedPatches, parsePatch(t, action))
			return true, nil, unprocessableErr(app.Name)
		})

		duration := ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)

		assert.Equal(t, 1, patchCalls, "should attempt the patch exactly once")
		assert.Equal(t, 1, getCalls, "should read current app state to verify the timestamp change")
		assert.GreaterOrEqual(t, duration, time.Millisecond, "duration should reflect the single (failed) patch call time")
		require.Len(t, capturedPatches, 1)
		assert.Equal(t, []patchOp{
			{Op: "test", Path: refreshTSPath, Value: ts1},
			{Op: "remove", Path: refreshTSPath},
			{Op: "remove", Path: refreshPath},
		}, capturedPatches[0], "patch should test the original timestamp before removing both annotations")
	})

	t.Run("retries annotation cleanup after 422 when there is no timestamp conflict", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh:          string(v1alpha1.RefreshTypeNormal),
			v1alpha1.AnnotationKeyRefreshTimestamp: ts1,
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.ReactionChain = nil

		// Get returns the app with the same timestamp — not a concurrent refresh.
		var getCalls, patchCalls int
		var capturedPatches [][]patchOp
		fakeAppCs.AddReactor("get", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			getCalls++
			return true, app.DeepCopy(), nil
		})
		fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
			time.Sleep(time.Millisecond)
			patchCalls++
			capturedPatches = append(capturedPatches, parsePatch(t, action))
			if patchCalls == 1 {
				return true, nil, unprocessableErr(app.Name)
			}
			return true, &v1alpha1.Application{}, nil
		})

		duration := ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)

		assert.Equal(t, 2, patchCalls, "should retry the cleanup patch once after a spurious 422")
		assert.Equal(t, 1, getCalls, "should read current app state once to check the timestamp")
		assert.GreaterOrEqual(t, duration, 2*time.Millisecond, "duration should accumulate time from both patch calls")
		require.Len(t, capturedPatches, 2)
		expectedOps := []patchOp{
			{Op: "test", Path: refreshTSPath, Value: ts1},
			{Op: "remove", Path: refreshTSPath},
			{Op: "remove", Path: refreshPath},
		}
		assert.Equal(t, expectedOps, capturedPatches[0], "first patch should test+remove timestamp and remove refresh")
		assert.Equal(t, expectedOps, capturedPatches[1], "retry patch should be identical to the first")
	})

	t.Run("returns without retry when Get fails after 422", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh:          string(v1alpha1.RefreshTypeNormal),
			v1alpha1.AnnotationKeyRefreshTimestamp: ts1,
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.ReactionChain = nil

		var getCalls, patchCalls int
		var capturedPatches [][]patchOp
		fakeAppCs.AddReactor("get", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			getCalls++
			return true, nil, errors.New("get failed")
		})
		fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
			time.Sleep(time.Millisecond)
			patchCalls++
			capturedPatches = append(capturedPatches, parsePatch(t, action))
			return true, nil, unprocessableErr(app.Name)
		})

		var duration time.Duration
		assert.NotPanics(t, func() {
			duration = ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)
		})
		assert.Equal(t, 1, patchCalls, "should not retry after Get failure")
		assert.Equal(t, 1, getCalls, "should have attempted Get once")
		assert.GreaterOrEqual(t, duration, time.Millisecond, "duration should reflect the single (failed) patch call time")
		require.Len(t, capturedPatches, 1)
		assert.Equal(t, []patchOp{
			{Op: "test", Path: refreshTSPath, Value: ts1},
			{Op: "remove", Path: refreshTSPath},
			{Op: "remove", Path: refreshPath},
		}, capturedPatches[0], "patch should test+remove timestamp and remove refresh annotation")
	})

	t.Run("does not retry on non-422 patch error", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh:          string(v1alpha1.RefreshTypeNormal),
			v1alpha1.AnnotationKeyRefreshTimestamp: ts1,
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.ReactionChain = nil

		var getCalls, patchCalls int
		var capturedPatches [][]patchOp
		fakeAppCs.AddReactor("get", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			getCalls++
			return true, app, nil
		})
		fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
			time.Sleep(time.Millisecond)
			patchCalls++
			capturedPatches = append(capturedPatches, parsePatch(t, action))
			return true, nil, errors.New("internal server error")
		})

		duration := ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)

		assert.Equal(t, 1, patchCalls, "should not retry on a non-422 error")
		assert.Equal(t, 0, getCalls, "should not Get on a non-422 error")
		assert.GreaterOrEqual(t, duration, time.Millisecond, "duration should reflect the single (failed) patch call time")
		require.Len(t, capturedPatches, 1)
		assert.Equal(t, []patchOp{
			{Op: "test", Path: refreshTSPath, Value: ts1},
			{Op: "remove", Path: refreshTSPath},
			{Op: "remove", Path: refreshPath},
		}, capturedPatches[0], "patch should test+remove timestamp and remove refresh annotation")
	})

	t.Run("does not retry on 422 when no timestamp annotation was set", func(t *testing.T) {
		app := newFakeApp()
		app.Annotations = map[string]string{
			v1alpha1.AnnotationKeyRefresh: string(v1alpha1.RefreshTypeNormal),
			// no timestamp annotation: the hasTimestamp guard must prevent the retry path
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.ReactionChain = nil

		var getCalls, patchCalls int
		var capturedPatches [][]patchOp
		fakeAppCs.AddReactor("get", "*", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			getCalls++
			return true, app, nil
		})
		fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
			time.Sleep(time.Millisecond)
			patchCalls++
			capturedPatches = append(capturedPatches, parsePatch(t, action))
			return true, nil, unprocessableErr(app.Name)
		})

		duration := ctrl.handleRefreshAnnotation(t.Context(), app.DeepCopy(), v1alpha1.AnnotationKeyRefresh, v1alpha1.AnnotationKeyRefreshTimestamp)

		assert.Equal(t, 1, patchCalls, "should not retry when orig had no timestamp annotation")
		assert.Equal(t, 0, getCalls, "should not Get when the hasTimestamp guard is false")
		assert.GreaterOrEqual(t, duration, time.Millisecond, "duration should reflect the single (failed) patch call time")
		require.Len(t, capturedPatches, 1)
		assert.Equal(t, []patchOp{
			{Op: "remove", Path: refreshPath},
		}, capturedPatches[0], "patch without timestamp should only remove the refresh annotation, no test op")
	})
}

func TestIsOperationStatePayloadTooLargeError(t *testing.T) {
	// "etcdserver: request is too large" — carried by rpctypes.ErrGRPCRequestTooLarge
	t.Run("etcdserver: request is too large", func(t *testing.T) {
		assert.True(t, isOperationStatePayloadTooLargeError(
			&apierrors.StatusError{
				ErrStatus: metav1.Status{
					Status:  metav1.StatusFailure,
					Reason:  "",
					Message: "etcdserver: request is too large",
				},
			},
		))
	})

	// "rpc error: code = ResourceExhausted desc = trying to send message larger than max" —
	// arrives as a plain string after being unwrapped through the REST layer
	t.Run("rpc error: code = ResourceExhausted desc = trying to send message larger than max", func(t *testing.T) {
		err := errors.New("rpc error: code = ResourceExhausted desc = trying to send message larger than max")
		assert.True(t, isOperationStatePayloadTooLargeError(err))
	})

	// "Request entity too large: limit is 3145728" — HTTP 413 from kube-apiserver
	t.Run("Request entity too large: limit is 3145728", func(t *testing.T) {
		err := apierrors.NewRequestEntityTooLargeError("limit is 3145728")
		assert.True(t, isOperationStatePayloadTooLargeError(err))
	})

	t.Run("unrelated error returns false", func(t *testing.T) {
		assert.False(t, isOperationStatePayloadTooLargeError(errors.New("some other error")))
	})

	t.Run("error is nil, returns false", func(t *testing.T) {
		assert.False(t, isOperationStatePayloadTooLargeError(nil))
	})
}

// newFakeControllerWithFailingPatch builds a fake controller whose "patch" reactor fails with
// a 413 (request entity too large) whenever shouldFail returns true for the patch action, and
// otherwise passes the action through to the default reactor. "get" always passes through.
func newFakeControllerWithFailingPatch(t *testing.T, data *fakeData, shouldFail func(kubetesting.PatchAction) bool) *ApplicationController {
	t.Helper()
	ctrl := newFakeController(t.Context(), data, nil)

	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	defaultReactor := fakeAppCs.ReactionChain[0]
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("get", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		return defaultReactor.React(action)
	})
	fakeAppCs.AddReactor("patch", "*", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		patchAction := action.(kubetesting.PatchAction)
		if shouldFail(patchAction) {
			return true, nil, apierrors.NewRequestEntityTooLargeError("limit is 3145728")
		}
		return defaultReactor.React(action)
	})

	return ctrl
}

// newFakeControllerWithTooLargeFirstPatch builds a fake controller for app where the first
// application patch fails with a 413 (request entity too large) and the second patch
// succeeds. It returns the controller, a pointer to the running patch call count, and a
// pointer that is set to the raw bytes of the second (fallback) patch once it happens.
func newFakeControllerWithTooLargeFirstPatch(t *testing.T, app *v1alpha1.Application) (*ApplicationController, *int, *[]byte) {
	t.Helper()
	callCount := 0
	var capturedPatch []byte
	ctrl := newFakeControllerWithFailingPatch(t, &fakeData{apps: []runtime.Object{app}}, func(patchAction kubetesting.PatchAction) bool {
		callCount++
		if callCount == 1 {
			return true
		}
		capturedPatch = patchAction.GetPatch()
		return false
	})
	return ctrl, &callCount, &capturedPatch
}

// decodeJSONPatchOps decodes a JSON Patch (RFC 6902) document into a map keyed by the
// operation's path, with the op's "value" as the map value. Fallback patches now use
// JSON Patch (replacing the whole /status/operationState) rather than a merge patch, so
// tests inspect the operations through this helper.
func decodeJSONPatchOps(t *testing.T, patch []byte) map[string]any {
	t.Helper()
	var ops []map[string]any
	require.NoError(t, json.Unmarshal(patch, &ops))
	byPath := make(map[string]any, len(ops))
	for _, op := range ops {
		path, _ := op["path"].(string)
		byPath[path] = op["value"]
	}
	return byPath
}

// jsonPatchOperationStateMessage extracts the "message" of the /status/operationState value
// from a JSON Patch (RFC 6902) body, or "" if the patch does not replace operationState. Used
// by test fakes to tell a real setOperationState patch from a size-limit fallback patch.
func jsonPatchOperationStateMessage(patch []byte) string {
	var ops []map[string]any
	if err := json.Unmarshal(patch, &ops); err != nil {
		return ""
	}
	for _, op := range ops {
		if path, _ := op["path"].(string); path != "/status/operationState" {
			continue
		}
		opState, ok := op["value"].(map[string]any)
		if !ok {
			return ""
		}
		msg, _ := opState["message"].(string)
		return msg
	}
	return ""
}

// newFakeControllerWithAlwaysTooLargeRealPatch builds a fake controller for app where every
// "real" operation-state patch (the JSONPatch setOperationState issues to persist the actual
// state) fails with a 413 (request entity too large), while every fallback patch (the
// MergePatch setOperationState issues once it strips SyncResult.Resources) succeeds. This
// models an operation state that is permanently too large to persist as-is, so it can be used
// to drive processRequestedAppOperation across multiple reconciles and verify the fallback
// state machine (Running -> Terminating -> OperationError) terminates within a bounded number
// of reconciles instead of retrying forever.
func newFakeControllerWithAlwaysTooLargeRealPatch(t *testing.T, app *v1alpha1.Application) (*ApplicationController, *int) {
	t.Helper()
	realPatchAttempts := 0
	data := &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		// One response per reconcile: each processRequestedAppOperation call performs a full
		// compare/sync regardless of whether it ends up terminating, since the too-large
		// fallback never mutates the in-memory state processRequestedAppOperation continues
		// with after the initial setOperationState call.
		manifestResponses: []*apiclient.ManifestResponse{
			{Manifests: []string{}},
			{Manifests: []string{}},
			{Manifests: []string{}},
		},
	}
	// realPatchAttempts only counts the "real" setOperationState patches that persist the
	// actual (too-large) state, i.e. one per reconcile. Both the real patch and the fallback
	// patches are now JSONPatch, so they are distinguished by the operationState.message they
	// replace: a fallback patch's message starts with the size-limit prefix, while a real
	// patch's message does not (a terminated real patch may *reference* the prefix in its
	// "triggered by" text, so we match the prefix only at the start). We fail only the real
	// patches (modeling a permanently-too-large state) and let the smaller fallbacks succeed,
	// so the count reflects only the retry behavior under test.
	ctrl := newFakeControllerWithFailingPatch(t, data, func(patchAction kubetesting.PatchAction) bool {
		if patchAction.GetPatchType() != types.JSONPatchType {
			return false
		}
		if strings.HasPrefix(jsonPatchOperationStateMessage(patchAction.GetPatch()), operationStateSizeLimitMessagePrefix) {
			// A fallback patch; let it succeed so the fallback state machine can make progress.
			return false
		}
		realPatchAttempts++
		return true
	})
	return ctrl, &realPatchAttempts
}

func TestProcessRequestedAppOperation_TooLargeRequestTerminatesWithinBoundedReconciles(t *testing.T) {
	app := newFakeApp()
	app.Spec.Project = "default"
	app.Operation = &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}
	app.Status.OperationState.Operation = *app.Operation
	app.Status.OperationState.Phase = synccommon.OperationRunning
	app.Status.OperationState.Message = "running"
	app.Status.OperationState.FinishedAt = nil

	ctrl, realPatchAttempts := newFakeControllerWithAlwaysTooLargeRealPatch(t, app)

	// Bound well below what an infinite retry loop would need, so this test fails loudly
	// (instead of hanging) if the fallback logic regresses into looping forever.
	const maxReconciles = 3
	var finalPhase synccommon.OperationPhase
	for range maxReconciles {
		ctrl.processRequestedAppOperation(app)

		patchedApp, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		app = patchedApp
		finalPhase = app.Status.OperationState.Phase
		if finalPhase.Completed() {
			break
		}
	}

	require.True(t, finalPhase.Completed(), "operation must reach a terminal phase within %d reconciles, not loop forever", maxReconciles)
	assert.Equal(t, synccommon.OperationError, finalPhase)
	assert.Nil(t, app.Operation, "operation must be cleared once finalized, so the controller stops re-queuing it")
	assert.Contains(t, app.Status.OperationState.Message, "exceeds the Kubernetes resource size limit")
	assert.Equal(t, 2, *realPatchAttempts, "each reconcile must attempt the real patch exactly once before falling back, not retry it in a loop")
}

func TestSetOperationStateTooLargeRequest(t *testing.T) {
	newState := &v1alpha1.OperationState{
		Operation: v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
		},
		Phase:   synccommon.OperationRunning,
		Message: "running",
	}

	tests := []struct {
		name          string
		setupApp      func() *v1alpha1.Application
		wantPhase     string
		wantOperation bool // whether "operation" should remain set (not cleared) in the patch
	}{
		{
			name: "operationState is nil",
			setupApp: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Status.OperationState = nil
				return app
			},
			// First time we see the size error, we ask the operation to terminate instead of
			// erroring out immediately, so the operation is left in place.
			wantPhase:     string(synccommon.OperationTerminating),
			wantOperation: true,
		},
		{
			name:          "operationState is not nil and not already terminating",
			setupApp:      newFakeApp,
			wantPhase:     string(synccommon.OperationTerminating),
			wantOperation: true,
		},
		{
			name: "operationState is already terminating",
			setupApp: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Status.OperationState.Phase = synccommon.OperationTerminating
				return app
			},
			// Once termination has already been requested and the patch still fails, we give up
			// and finalize as an error, clearing the operation so the controller stops retrying.
			wantPhase:     string(synccommon.OperationError),
			wantOperation: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := tt.setupApp()
			ctrl, patchCallCount, capturedPatch := newFakeControllerWithTooLargeFirstPatch(t, app)

			ctrl.setOperationState(t.Context(), app, newState)

			assert.Equal(t, 2, *patchCallCount)

			// Inspect the JSON Patch operations: the fallback replaces the whole
			// /status/operationState rather than merging into it.
			ops := decodeJSONPatchOps(t, *capturedPatch)
			opState, ok := ops["/status/operationState"].(map[string]any)
			require.True(t, ok, "fallback must replace the whole /status/operationState")
			phase, _, _ := unstructured.NestedString(opState, "phase")
			message, _, _ := unstructured.NestedString(opState, "message")
			assert.Equal(t, tt.wantPhase, phase)
			assert.Contains(t, message, "exceeds the Kubernetes resource size limit")

			_, clearsOperation := ops["/operation"]
			if tt.wantOperation {
				assert.False(t, clearsOperation, "operation should not be cleared while termination is still pending")
			} else {
				assert.True(t, clearsOperation, "operation should be cleared once the operation has finalized")
				assert.Nil(t, ops["/operation"])
			}

			// Inspect the stored object to confirm the replace took effect on the server and no
			// omitted fields survived from the previous state.
			stored, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, stored.Status.OperationState)
			assert.Equal(t, tt.wantPhase, string(stored.Status.OperationState.Phase))
			assert.Contains(t, stored.Status.OperationState.Message, "exceeds the Kubernetes resource size limit")
			if !tt.wantOperation {
				assert.Nil(t, stored.Operation, "operation should be cleared once the operation has finalized")
			}
			if stored.Status.OperationState.SyncResult != nil {
				assert.Nil(t, stored.Status.OperationState.SyncResult.Resources)
			}
			require.NotNil(t, stored.Status.OperationState.Operation.Sync)
			assert.Equal(t, "HEAD", stored.Status.OperationState.Operation.Sync.Revision, "fallback patch must retain the attempted operation, not just phase/message")
		})
	}
}

// TestSetOperationStateTooLargeRequest_PreservesHookResultsForTermination verifies that the
// size-limit fallback keeps hook results while dropping the bulky non-hook resource results.
// When the fallback routes the operation through Terminating, the next reconcile seeds the sync
// context's initial state from SyncResult.Resources; Terminate can only clean up hooks it sees
// there, so dropping hook results would make termination a silent no-op.
func TestSetOperationStateTooLargeRequest_PreservesHookResultsForTermination(t *testing.T) {
	newState := &v1alpha1.OperationState{
		Operation: v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
		},
		Phase:   synccommon.OperationRunning,
		Message: "running",
		SyncResult: &v1alpha1.SyncOperationResult{
			Resources: v1alpha1.ResourceResults{
				{Kind: "ConfigMap", Name: "bulky-non-hook", Status: synccommon.ResultCodeSynced},
				{Kind: "Job", Name: "running-presync-hook", HookType: synccommon.HookTypePreSync, HookPhase: synccommon.OperationRunning},
			},
		},
	}

	app := newFakeApp()
	ctrl, patchCallCount, capturedPatch := newFakeControllerWithTooLargeFirstPatch(t, app)

	ctrl.setOperationState(t.Context(), app, newState)

	assert.Equal(t, 2, *patchCallCount)

	// The fallback routes through Terminating (not already terminating), so the hook must survive.
	ops := decodeJSONPatchOps(t, *capturedPatch)
	opState, ok := ops["/status/operationState"].(map[string]any)
	require.True(t, ok, "fallback must replace the whole /status/operationState")
	assert.Equal(t, string(synccommon.OperationTerminating), opState["phase"])

	stored, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, stored.Status.OperationState)
	require.NotNil(t, stored.Status.OperationState.SyncResult)
	results := stored.Status.OperationState.SyncResult.Resources
	require.Len(t, results, 1, "only hook results should survive the size-limit fallback")
	assert.Equal(t, "running-presync-hook", results[0].Name)
	assert.Equal(t, synccommon.HookTypePreSync, results[0].HookType, "hook results needed for termination must be retained")
}

func TestSetOperationStateTooLargeRequest_PreservesFinishedAtOnCompletion(t *testing.T) {
	finishedAt := metav1.Now()
	newState := &v1alpha1.OperationState{
		Operation: v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
		},
		Phase:      synccommon.OperationSucceeded,
		Message:    "succeeded",
		FinishedAt: &finishedAt,
	}

	app := newFakeApp()
	app.Status.OperationState.Phase = synccommon.OperationRunning
	app.Status.OperationState.FinishedAt = nil

	ctrl, patchCallCount, capturedPatch := newFakeControllerWithTooLargeFirstPatch(t, app)

	ctrl.setOperationState(t.Context(), app, newState)

	assert.Equal(t, 2, *patchCallCount)

	ops := decodeJSONPatchOps(t, *capturedPatch)
	opState, ok := ops["/status/operationState"].(map[string]any)
	require.True(t, ok, "fallback must replace the whole /status/operationState")
	finishedAtStr, _, _ := unstructured.NestedString(opState, "finishedAt")
	assert.NotEmpty(t, finishedAtStr, "fallback patch must retain FinishedAt from the attempted (completed) state")

	// The replace must also land on the server.
	stored, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, stored.Status.OperationState)
	assert.NotNil(t, stored.Status.OperationState.FinishedAt, "stored state must retain FinishedAt from the attempted (completed) state")
}

func TestSetOperationStateTooLargeRequest_EmitsCompletionTelemetryOnFinalFallback(t *testing.T) {
	newState := &v1alpha1.OperationState{
		Operation: v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
		},
		Phase:   synccommon.OperationTerminating,
		Message: "terminating",
	}

	app := newFakeApp()
	// Use a name unique to this test so its sync metrics don't collide with values
	// recorded by other tests that share the same package-level Prometheus vectors.
	app.Name = "too-large-request-completion-telemetry-test"
	app.Status.OperationState.Phase = synccommon.OperationTerminating

	ctrl, patchCallCount, _ := newFakeControllerWithTooLargeFirstPatch(t, app)

	ctrl.setOperationState(t.Context(), app, newState)

	assert.Equal(t, 2, *patchCallCount)

	// The fallback finalized as OperationError (the "already terminating, giving up" branch),
	// so it should emit the same completion event and sync metrics as the normal terminal
	// path, not just return silently after the patch.
	kubeClient := ctrl.kubeClientset.(*fake.Clientset)
	var completionEvent *corev1.Event
	for _, action := range kubeClient.Actions() {
		createAction, ok := action.(kubetesting.CreateAction)
		if !ok || createAction.GetResource().Resource != "events" {
			continue
		}
		event, ok := createAction.GetObject().(*corev1.Event)
		if ok && event.Reason == string(argo.EventReasonOperationCompleted) {
			completionEvent = event
			break
		}
	}
	require.NotNil(t, completionEvent, "fallback finalizing as OperationError must emit an OperationCompleted event")
	assert.Equal(t, corev1.EventTypeWarning, completionEvent.Type)
	assert.Contains(t, completionEvent.Message, "failed")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, metrics.MetricsPath, http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	ctrl.metricsServer.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	assert.Contains(t, body, fmt.Sprintf(`argocd_app_sync_total{dest_server="https://localhost:6443",dry_run="false",name=%q,namespace=%q,phase="Error",project="default"} 1`, app.Name, app.Namespace),
		"fallback finalizing as OperationError must increment the sync counter, same as the normal terminal path")
}

func TestRecordOperationCompletion_EventMessageRevision(t *testing.T) {
	tests := []struct {
		name       string
		app        *v1alpha1.Application
		state      *v1alpha1.OperationState
		wantMsg    string
		wantEvType string
	}{
		{
			name: "single source",
			app:  newFakeApp(),
			state: &v1alpha1.OperationState{
				Operation:  v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}},
				Phase:      synccommon.OperationSucceeded,
				SyncResult: &v1alpha1.SyncOperationResult{Revision: "abc123"},
			},
			wantMsg:    "Sync operation to abc123 succeeded",
			wantEvType: corev1.EventTypeNormal,
		},
		{
			name: "multi source",
			app:  newFakeMultiSourceApp(),
			state: &v1alpha1.OperationState{
				Operation:  v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}},
				Phase:      synccommon.OperationSucceeded,
				SyncResult: &v1alpha1.SyncOperationResult{Revisions: []string{"abc123", "def456"}},
			},
			wantMsg:    "Sync operation to abc123,def456 succeeded",
			wantEvType: corev1.EventTypeNormal,
		},
		{
			name: "multi source partial sync failed",
			app:  newFakeMultiSourceApp(),
			state: &v1alpha1.OperationState{
				Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{
					Resources: []v1alpha1.SyncOperationResource{{Kind: "ConfigMap", Name: "cm"}},
				}},
				Phase:      synccommon.OperationFailed,
				Message:    "boom",
				SyncResult: &v1alpha1.SyncOperationResult{Revisions: []string{"abc123", "def456"}},
			},
			wantMsg:    "Partial sync operation to abc123,def456 failed: boom",
			wantEvType: corev1.EventTypeWarning,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{tt.app}}, nil)

			ctrl.recordOperationCompletion(t.Context(), tt.app, logrus.WithField("test", t.Name()), tt.state)

			var completionEvent *corev1.Event
			for _, action := range ctrl.kubeClientset.(*fake.Clientset).Actions() {
				createAction, ok := action.(kubetesting.CreateAction)
				if !ok || createAction.GetResource().Resource != "events" {
					continue
				}
				if event, ok := createAction.GetObject().(*corev1.Event); ok && event.Reason == string(argo.EventReasonOperationCompleted) {
					completionEvent = event
					break
				}
			}
			require.NotNil(t, completionEvent)
			assert.Equal(t, tt.wantMsg, completionEvent.Message)
			assert.Equal(t, tt.wantEvType, completionEvent.Type)
		})
	}
}

func TestSetOperationStateTooLargeRequest_FallbackAlsoTooLarge(t *testing.T) {
	newState := &v1alpha1.OperationState{
		Operation: v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{Revision: "HEAD", Manifests: []string{"huge-manifest"}},
		},
		Phase:   synccommon.OperationRunning,
		Message: "running",
	}

	app := newFakeApp()
	app.Status.OperationState.Phase = synccommon.OperationTerminating

	var callCount int
	var capturedPatch []byte
	ctrl := newFakeControllerWithFailingPatch(t, &fakeData{apps: []runtime.Object{app}}, func(patchAction kubetesting.PatchAction) bool {
		callCount++
		if callCount <= 2 {
			return true
		}
		capturedPatch = patchAction.GetPatch()
		return false
	})

	ctrl.setOperationState(t.Context(), app, newState)

	assert.Equal(t, 3, callCount, "expected real patch + fallback patch + minimal fallback patch, all rejected until the minimal one")

	// Inspect the JSON Patch operations of the minimal fallback.
	ops := decodeJSONPatchOps(t, capturedPatch)
	opState, ok := ops["/status/operationState"].(map[string]any)
	require.True(t, ok, "minimal fallback must replace the whole /status/operationState")
	phase, _, _ := unstructured.NestedString(opState, "phase")
	assert.Equal(t, string(synccommon.OperationError), phase, "minimal fallback must finalize the operation, not loop back to Terminating")

	_, clearsOperation := ops["/operation"]
	assert.True(t, clearsOperation, "minimal fallback must clear the top-level requested operation")
	assert.Nil(t, ops["/operation"])

	_, syncFound, err := unstructured.NestedMap(opState, "operation", "sync")
	require.NoError(t, err)
	assert.False(t, syncFound, "minimal fallback must omit the bulky attempted operation (e.g. local manifests)")

	// Confirm the replace landed on the server with none of the stale fields surviving.
	stored, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, stored.Status.OperationState)
	assert.Equal(t, synccommon.OperationError, stored.Status.OperationState.Phase)
	assert.Nil(t, stored.Operation, "minimal fallback must clear the top-level requested operation on the server")
	assert.Nil(t, stored.Status.OperationState.SyncResult, "minimal fallback must not leave a stale syncResult on the server")
	assert.Nil(t, stored.Status.OperationState.Operation.Sync, "minimal fallback must drop the bulky attempted operation on the server")
}

// TestSetOperationStateTooLargeRequest_MinimalFallbackClearsSyncResult covers the
// not-already-terminating path: the fallback patch carries Phase=Terminating (not yet a
// completed phase), so if it also fails as too large, the minimal fallback built on top of it
// must still (a) drop any stale, oversized syncResult already on the server - the JSON Patch
// replace of the whole /status/operationState guarantees omitted fields cannot survive - and
// (b) set a non-nil finishedAt despite the intermediate fallbackStatus never having reached a
// completed phase.
func TestSetOperationStateTooLargeRequest_MinimalFallbackClearsSyncResult(t *testing.T) {
	newState := &v1alpha1.OperationState{
		Operation: v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{Revision: "HEAD", Manifests: []string{"huge-manifest"}},
		},
		Phase:   synccommon.OperationRunning,
		Message: "running",
	}

	app := newFakeApp()

	var callCount int
	var capturedPatch []byte
	ctrl := newFakeControllerWithFailingPatch(t, &fakeData{apps: []runtime.Object{app}}, func(patchAction kubetesting.PatchAction) bool {
		callCount++
		if callCount <= 2 {
			return true
		}
		capturedPatch = patchAction.GetPatch()
		return false
	})

	ctrl.setOperationState(t.Context(), app, newState)

	require.Equal(t, 3, callCount, "expected real patch + fallback patch + minimal fallback patch, all rejected until the minimal one")

	// Inspect the JSON Patch operations of the minimal fallback.
	ops := decodeJSONPatchOps(t, capturedPatch)
	opState, ok := ops["/status/operationState"].(map[string]any)
	require.True(t, ok, "minimal fallback must replace the whole /status/operationState")

	_, hasSyncResult := opState["syncResult"]
	assert.False(t, hasSyncResult, "minimal fallback replaces the whole operationState, so the oversized syncResult is dropped entirely")

	finishedAt, _, err := unstructured.NestedString(opState, "finishedAt")
	require.NoError(t, err)
	assert.NotEmpty(t, finishedAt, "minimal fallback finalizes as OperationError, so finishedAt must be set even though the intermediate fallback never reached a completed phase")

	// Confirm the replace landed on the server: the stale syncResult from newFakeApp must be gone.
	stored, err := ctrl.applicationClientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, stored.Status.OperationState)
	assert.Nil(t, stored.Status.OperationState.SyncResult, "minimal fallback must clear any stale syncResult on the server")
	assert.NotNil(t, stored.Status.OperationState.FinishedAt, "minimal fallback finalizes as OperationError, so finishedAt must be set on the server")
}

func TestWriteBackToInformer(t *testing.T) {
	t.Run("updates an application that is still in the store", func(t *testing.T) {
		app := newFakeApp()
		app.ResourceVersion = "1"
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		updated := app.DeepCopy()
		updated.ResourceVersion = "2"
		ctrl.writeBackToInformer(updated)

		obj, exists, err := ctrl.appInformer.GetStore().GetByKey(app.QualifiedName())
		require.NoError(t, err)
		require.True(t, exists)
		assert.Equal(t, "2", obj.(*v1alpha1.Application).ResourceVersion)
	})

	t.Run("does not resurrect an application the reflector already removed", func(t *testing.T) {
		app := newFakeApp()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		// The reflector processed the DELETED watch event while a patch was in flight.
		require.NoError(t, ctrl.appInformer.GetStore().Delete(app))

		// The patch response arrives and is written back.
		ctrl.writeBackToInformer(app.DeepCopy())

		_, exists, err := ctrl.appInformer.GetStore().GetByKey(app.QualifiedName())
		require.NoError(t, err)
		assert.False(t, exists, "write-back must not re-add an application that is no longer in the informer store")
	})

	t.Run("does not overwrite a replacement created under the same name", func(t *testing.T) {
		app := newFakeApp()
		app.UID = "old"
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		replacement := app.DeepCopy()
		replacement.UID = "new"
		require.NoError(t, ctrl.appInformer.GetStore().Update(replacement))

		ctrl.writeBackToInformer(app.DeepCopy())

		obj, exists, err := ctrl.appInformer.GetStore().GetByKey(app.QualifiedName())
		require.NoError(t, err)
		require.True(t, exists)
		assert.Equal(t, types.UID("new"), obj.(*v1alpha1.Application).UID)
	})

	t.Run("does not overwrite a newer version the reflector already stored", func(t *testing.T) {
		app := newFakeApp()
		app.ResourceVersion = "4"
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		newer := app.DeepCopy()
		newer.ResourceVersion = "5"
		newer.Operation = &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}
		require.NoError(t, ctrl.appInformer.GetStore().Update(newer))

		ctrl.writeBackToInformer(app.DeepCopy())

		obj, exists, err := ctrl.appInformer.GetStore().GetByKey(app.QualifiedName())
		require.NoError(t, err)
		require.True(t, exists)
		stored := obj.(*v1alpha1.Application)
		assert.Equal(t, "5", stored.ResourceVersion)
		assert.NotNil(t, stored.Operation, "write-back must not drop an operation the API server set after the patch")
	})

	t.Run("writes back when resource versions are not numeric", func(t *testing.T) {
		app := newFakeApp()
		app.ResourceVersion = "b"
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		updated := app.DeepCopy()
		updated.ResourceVersion = "a"
		ctrl.writeBackToInformer(updated)

		obj, exists, err := ctrl.appInformer.GetStore().GetByKey(app.QualifiedName())
		require.NoError(t, err)
		require.True(t, exists)
		assert.Equal(t, "a", obj.(*v1alpha1.Application).ResourceVersion)
	})
}

func TestEvictDeletedApp(t *testing.T) {
	t.Run("leaves a replacement created under the same name alone", func(t *testing.T) {
		app := newFakeApp()
		app.UID = "old"
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)

		replacement := app.DeepCopy()
		replacement.UID = "new"
		require.NoError(t, ctrl.appInformer.GetStore().Update(replacement))

		ctrl.evictDeletedApp(app)

		obj, exists, err := ctrl.appInformer.GetStore().GetByKey(app.QualifiedName())
		require.NoError(t, err)
		require.True(t, exists)
		assert.Equal(t, types.UID("new"), obj.(*v1alpha1.Application).UID)
	})
}

func TestApplicationController_PersistAppStatus_EvictsWhenFallbackPatchFindsAppGone(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)

	patchCalls := 0
	fakeAppCs.PrependReactor("patch", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		if patchCalls == 1 {
			return true, nil, apierrors.NewRequestEntityTooLargeError("status too large")
		}
		return true, nil, apierrors.NewNotFound(v1alpha1.Resource("applications"), app.Name)
	})

	newStatus := app.Status.DeepCopy()
	newStatus.Sync.Status = v1alpha1.SyncStatusCodeOutOfSync
	ctrl.persistAppStatus(t.Context(), app, newStatus)

	require.Equal(t, 2, patchCalls)
	_, exists, err := ctrl.appInformer.GetStore().Get(app)
	require.NoError(t, err)
	assert.False(t, exists, "a NotFound from the fallback patch must evict the cached application")
}

// projectFinalizerPatched installs a reactor recording whether a project finalizer patch was issued.
func projectFinalizerPatched(t *testing.T, ctrl *ApplicationController) func() bool {
	t.Helper()
	patched := false
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.PrependReactor("patch", "appprojects", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		patched = true
		return true, &v1alpha1.AppProject{}, nil
	})
	return func() bool { return patched }
}

func newTerminatingProj(spec v1alpha1.AppProjectSpec) *v1alpha1.AppProject {
	now := metav1.Now()
	return &v1alpha1.AppProject{
		Name:              "default",
		Namespace:         test.FakeArgoCDNamespace,
		DeletionTimestamp: &now,
		Finalizers:        []string{v1alpha1.ResourcesFinalizerName},
		Spec:              spec,
	}
}

func TestFinalizeProjectDeletion(t *testing.T) {
	t.Run("removes the finalizer when nothing references the project", func(t *testing.T) {
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{proj}}, nil)

		receivedPatch := map[string]any{}
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.PrependReactor("patch", "appprojects", func(action kubetesting.Action) (bool, runtime.Object, error) {
			require.NoError(t, json.Unmarshal(action.(kubetesting.PatchAction).GetPatch(), &receivedPatch))
			return true, &v1alpha1.AppProject{}, nil
		})

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.Equal(t, map[string]any{"metadata": map[string]any{"finalizers": []any{}}}, receivedPatch)
	})

	t.Run("keeps the finalizer while a live application references the project", func(t *testing.T) {
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{newFakeApp(), proj}}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.False(t, wasPatched())
	})

	t.Run("keeps the finalizer for a live application in a permitted source namespace", func(t *testing.T) {
		app := newFakeApp()
		app.Namespace = "team-a"
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{SourceNamespaces: []string{"team-a"}})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, proj}, applicationNamespaces: []string{"team-a"}}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.False(t, wasPatched())
	})

	t.Run("ignores applications in namespaces the controller does not watch", func(t *testing.T) {
		app := newFakeApp()
		app.Namespace = "team-b"
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, proj}, applicationNamespaces: []string{"team-a"}}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.True(t, wasPatched())
	})

	t.Run("ignores applications the project does not permit", func(t *testing.T) {
		app := newFakeApp()
		app.Namespace = "team-b"
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{SourceNamespaces: []string{"team-a"}})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, proj}, applicationNamespaces: []string{"team-a", "team-b"}}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.True(t, wasPatched())
	})

	t.Run("removes the finalizer and evicts a cached application the API server no longer has", func(t *testing.T) {
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{proj}}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)

		// A phantom: present in the informer store, absent from the API server.
		phantom := newFakeApp()
		require.NoError(t, ctrl.appInformer.GetStore().Add(phantom))
		cached, err := ctrl.appLister.List(labels.Everything())
		require.NoError(t, err)
		require.Len(t, cached, 1, "the phantom must be counted by the lister, otherwise this test proves nothing")

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.True(t, wasPatched(), "a cached reference the API server does not have must not block the finalizer")
		_, exists, err := ctrl.appInformer.GetStore().Get(phantom)
		require.NoError(t, err)
		assert.False(t, exists, "a confirmed NotFound application must be evicted from the informer store")
	})

	t.Run("removes the finalizer when the live application has moved to another project", func(t *testing.T) {
		app := newFakeApp()
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app, proj}}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)

		// The informer copy still says "default"; the API server has already moved the app.
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.PrependReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			moved := app.DeepCopy()
			moved.Spec.Project = "other"
			return true, moved, nil
		})

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.True(t, wasPatched(), "a stale cached project reference must not block the finalizer")
	})

	t.Run("fails closed when the live state cannot be confirmed", func(t *testing.T) {
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{proj}}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)
		require.NoError(t, ctrl.appInformer.GetStore().Add(newFakeApp()))

		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.PrependReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(errors.New("boom"))
		})

		require.Error(t, ctrl.finalizeProjectDeletion(t.Context(), proj), "the caller must see the error so it can requeue")
		assert.False(t, wasPatched(), "an unconfirmed reference must leave the finalizer in place")
	})

	t.Run("stops at the first live reference instead of listing every application", func(t *testing.T) {
		// A legitimately blocked project has many real references. Confirming the first one answers the
		// question, so the cost must not scale with the number of references.
		proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
		objs := []runtime.Object{proj}
		for i := range 50 {
			app := newFakeApp()
			app.Name = fmt.Sprintf("app-%d", i)
			objs = append(objs, app)
		}
		ctrl := newFakeController(t.Context(), &fakeData{apps: objs}, nil)
		wasPatched := projectFinalizerPatched(t, ctrl)

		cached, err := ctrl.appLister.List(labels.Everything())
		require.NoError(t, err)
		require.Len(t, cached, 50)

		gets := 0
		fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
		fakeAppCs.PrependReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			gets++
			return false, nil, nil
		})
		fakeAppCs.PrependReactor("list", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			require.Fail(t, "finalizeProjectDeletion must not list every application to confirm a reference")
			return false, nil, nil
		})

		require.NoError(t, ctrl.finalizeProjectDeletion(t.Context(), proj))
		assert.False(t, wasPatched())
		assert.Equal(t, 1, gets, "one surviving reference answers the question; the other 49 must not be read")
	})
}

// recordingProjectQueue embeds a real rate-limiting queue but records AddAfter calls instead of
// forwarding them, so tests can assert the retry (item and delay) without waiting for the timer.
type recordingProjectQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	mu      sync.Mutex
	retries []operationRequeue
}

func (q *recordingProjectQueue) AddAfter(item string, d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.retries = append(q.retries, operationRequeue{item: item, delay: d})
}

func (q *recordingProjectQueue) recorded() []operationRequeue {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]operationRequeue(nil), q.retries...)
}

func TestProcessProjectQueueItem_RequeuesWhenFinalizationFails(t *testing.T) {
	proj := newTerminatingProj(v1alpha1.AppProjectSpec{})
	var projQueue *recordingProjectQueue
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{proj},
		wrapProjectRefreshQueue: func(q workqueue.TypedRateLimitingInterface[string]) workqueue.TypedRateLimitingInterface[string] {
			projQueue = &recordingProjectQueue{TypedRateLimitingInterface: q}
			return projQueue
		},
	}, nil)
	wasPatched := projectFinalizerPatched(t, ctrl)
	require.NoError(t, ctrl.appInformer.GetStore().Add(newFakeApp()))

	failGets := true
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	fakeAppCs.PrependReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		if failGets {
			return true, nil, apierrors.NewInternalError(errors.New("boom"))
		}
		return false, nil, nil
	})

	key := test.FakeArgoCDNamespace + "/" + proj.Name
	ctrl.projectRefreshQueue.Add(key)
	ctrl.processProjectQueueItem(t.Context())
	assert.False(t, wasPatched())
	assert.Equal(t, []operationRequeue{{item: key, delay: projectFinalizeRetryDelay}}, projQueue.recorded(),
		"a transient API error must retry the project after a fixed delay, not immediately")

	// Once the API server answers, the phantom is evicted and the finalizer goes.
	failGets = false
	ctrl.projectRefreshQueue.Add(key)
	ctrl.processProjectQueueItem(t.Context())
	assert.True(t, wasPatched())
	assert.Len(t, projQueue.recorded(), 1, "a successful pass must not schedule another retry")
	assert.Equal(t, 0, ctrl.projectRefreshQueue.Len())
}

func TestFinalizeApplicationDeletion_EvictsApplicationGoneFromAPIServer(t *testing.T) {
	ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{&defaultProj}}, nil)
	phantom := newFakeApp()
	require.NoError(t, ctrl.appInformer.GetStore().Add(phantom))

	require.NoError(t, ctrl.finalizeApplicationDeletion(t.Context(), phantom, nil))

	_, exists, err := ctrl.appInformer.GetStore().Get(phantom)
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestNewApplicationController_InvalidClusterCacheConfig(t *testing.T) {
	ctrl, err := NewApplicationController(
		test.FakeArgoCDNamespace, nil, nil, nil, nil, nil, nil, nil, nil,
		time.Minute, time.Hour, time.Second, 0, time.Minute, nil, 0, 10*time.Second,
		common.DefaultPortArgoCDMetrics, 0,
		[]string{}, []string{}, false, []string{},
		0, true, nil, nil, nil, false, false,
		normalizers.IgnoreNormalizerOpts{}, testEnableEventList, false,
		statecache.ClusterCacheConfig{},
	)

	require.ErrorContains(t, err, "invalid cluster cache configuration")
	assert.Nil(t, ctrl)
}
