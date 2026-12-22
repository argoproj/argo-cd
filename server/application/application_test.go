package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/labels"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
	"github.com/argoproj/pkg/v2/sync"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	appsv1 "k8s.io/api/apps/v1"
	k8sbatchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	kubetesting "k8s.io/client-go/testing"
	k8scache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	apps "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned/fake"
	appinformer "github.com/argoproj/argo-cd/v3/pkg/client/informers/externalversions"
	applisters "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient/mocks"
	"github.com/argoproj/argo-cd/v3/server/broadcast"
	servercache "github.com/argoproj/argo-cd/v3/server/cache"
	"github.com/argoproj/argo-cd/v3/server/rbacpolicy"
	"github.com/argoproj/argo-cd/v3/test"
	applog "github.com/argoproj/argo-cd/v3/util/app/log"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/assets"
	"github.com/argoproj/argo-cd/v3/util/cache"
	"github.com/argoproj/argo-cd/v3/util/cache/appstate"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/grpc"
	"github.com/argoproj/argo-cd/v3/util/rbac"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

const (
	testNamespace = "default"
	fakeRepoURL   = "https://git.com/repo.git"
)

var testEnableEventList []string = argo.DefaultEnableEventList()

type broadcasterMock struct {
	objects []runtime.Object
}

func (b broadcasterMock) Subscribe(ch chan *v1alpha1.ApplicationWatchEvent, _ ...func(event *v1alpha1.ApplicationWatchEvent) bool) func() {
	// Simulate the broadcaster notifying the subscriber of an application update.
	// The second parameter to Subscribe is filters. For the purposes of tests, we ignore the filters. Future tests
	// might require implementing those.
	go func() {
		for _, obj := range b.objects {
			app, ok := obj.(*v1alpha1.Application)
			if ok {
				oldVersion, err := strconv.Atoi(app.ResourceVersion)
				if err != nil {
					oldVersion = 0
				}
				clonedApp := app.DeepCopy()
				clonedApp.ResourceVersion = strconv.Itoa(oldVersion + 1)
				ch <- &v1alpha1.ApplicationWatchEvent{Type: watch.Added, Application: *clonedApp}
			}
		}
	}()
	return func() {}
}

func (broadcasterMock) OnAdd(any, bool)   {}
func (broadcasterMock) OnUpdate(any, any) {}
func (broadcasterMock) OnDelete(any)      {}

// mockApplicationWatchServer captures the applications sent through a Watch stream. The embedded
// grpc.ServerStream is never used because Watch only calls Context and Send, both overridden here.
type mockApplicationWatchServer struct {
	googlegrpc.ServerStream
	ctx  context.Context
	sent []*v1alpha1.ApplicationWatchEvent
}

func (m *mockApplicationWatchServer) Send(event *v1alpha1.ApplicationWatchEvent) error {
	m.sent = append(m.sent, event)
	return nil
}

func (m *mockApplicationWatchServer) Context() context.Context {
	return m.ctx
}

func fakeRepo() *v1alpha1.Repository {
	return &v1alpha1.Repository{
		Repo: fakeRepoURL,
	}
}

func fakeCluster() *v1alpha1.Cluster {
	return &v1alpha1.Cluster{
		Server: "https://cluster-api.example.com",
		Name:   "fake-cluster",
		Config: v1alpha1.ClusterConfig{},
	}
}

func fakeResolveRevisionResponse() *apiclient.ResolveRevisionResponse {
	return &apiclient.ResolveRevisionResponse{
		Revision:          "f9ba9e98119bf8c1176fbd65dbae26a71d044add",
		AmbiguousRevision: "HEAD (f9ba9e98119bf8c1176fbd65dbae26a71d044add)",
	}
}

func fakeResolveRevisionResponseHelm() *apiclient.ResolveRevisionResponse {
	return &apiclient.ResolveRevisionResponse{
		Revision:          "0.7.*",
		AmbiguousRevision: "0.7.* (0.7.2)",
	}
}

func fakeRepoServerClient(isHelm bool) *mocks.RepoServerServiceClient {
	mockRepoServiceClient := &mocks.RepoServerServiceClient{}
	mockRepoServiceClient.EXPECT().GenerateManifest(mock.Anything, mock.Anything).Return(&apiclient.ManifestResponse{}, nil)
	mockRepoServiceClient.EXPECT().GetAppDetails(mock.Anything, mock.Anything).Return(&apiclient.RepoAppDetailsResponse{}, nil)
	mockRepoServiceClient.EXPECT().TestRepository(mock.Anything, mock.Anything).Return(&apiclient.TestRepositoryResponse{}, nil)
	mockRepoServiceClient.EXPECT().GetRevisionMetadata(mock.Anything, mock.Anything).Return(&v1alpha1.RevisionMetadata{}, nil)
	mockWithFilesClient := &mocks.RepoServerService_GenerateManifestWithFilesClient{}
	mockWithFilesClient.EXPECT().Send(mock.Anything).Return(nil).Maybe()
	mockWithFilesClient.EXPECT().CloseAndRecv().Return(&apiclient.ManifestResponse{}, nil).Maybe()
	mockRepoServiceClient.EXPECT().GenerateManifestWithFiles(mock.Anything, mock.Anything).Return(mockWithFilesClient, nil)
	mockRepoServiceClient.EXPECT().GetRevisionChartDetails(mock.Anything, mock.Anything).Return(&v1alpha1.ChartDetails{}, nil)

	if isHelm {
		mockRepoServiceClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything).Return(fakeResolveRevisionResponseHelm(), nil)
	} else {
		mockRepoServiceClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything).Return(fakeResolveRevisionResponse(), nil)
	}

	return mockRepoServiceClient
}

// return an ApplicationServiceServer which returns fake data
func newTestAppServer(t *testing.T, objects ...runtime.Object) *Server {
	t.Helper()
	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}
	return newTestAppServerWithEnforcerConfigure(t, f, map[string]string{}, objects...)
}

func newTestAppServerWithEnforcerConfigure(t *testing.T, f func(*rbac.Enforcer), additionalConfig map[string]string, objects ...runtime.Object) *Server {
	t.Helper()
	kubeclientset := fake.NewClientset(&corev1.ConfigMap{
		Namespace: testNamespace,
		Name:      "argocd-cm",
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: additionalConfig,
	}, &corev1.Secret{
		Name:      "argocd-secret",
		Namespace: testNamespace,
		Data: map[string][]byte{
			"admin.password":   []byte("test"),
			"server.secretkey": []byte("test"),
		},
	})
	ctx := t.Context()
	db := db.NewDB(testNamespace, settings.NewSettingsManager(ctx, kubeclientset, testNamespace), kubeclientset)
	_, err := db.CreateRepository(ctx, fakeRepo())
	require.NoError(t, err)
	_, err = db.CreateCluster(ctx, fakeCluster())
	require.NoError(t, err)

	mockRepoClient := &mocks.Clientset{RepoServerServiceClient: fakeRepoServerClient(false)}

	defaultProj := &v1alpha1.AppProject{
		Name: "default", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
		},
	}

	myProj := &v1alpha1.AppProject{
		Name: "my-proj", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
		},
	}
	projWithSyncWindows := &v1alpha1.AppProject{
		Name: "proj-maint", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			SyncWindows:  v1alpha1.SyncWindows{},
		},
	}
	matchingWindow := &v1alpha1.InlineSyncWindow{
		Kind:         "allow",
		Schedule:     "* * * * *",
		Duration:     "1h",
		Applications: []string{"test-app"},
	}
	projWithSyncWindows.Spec.SyncWindows = append(projWithSyncWindows.Spec.SyncWindows, matchingWindow)

	objects = append(objects, defaultProj, myProj, projWithSyncWindows)

	fakeAppsClientset := apps.NewSimpleClientset(objects...)
	factory := appinformer.NewSharedInformerFactoryWithOptions(fakeAppsClientset, 0, appinformer.WithNamespace(""), appinformer.WithTweakListOptions(func(_ *metav1.ListOptions) {}))
	fakeProjLister := factory.Argoproj().V1alpha1().AppProjects().Lister().AppProjects(testNamespace)

	enforcer := rbac.NewEnforcer(kubeclientset, testNamespace, common.ArgoCDRBACConfigMapName, nil)
	f(enforcer)
	enforcer.SetClaimsEnforcerFunc(rbacpolicy.NewRBACPolicyEnforcer(enforcer, fakeProjLister).EnforceClaims)

	settingsMgr := settings.NewSettingsManager(ctx, kubeclientset, testNamespace)

	// populate the app informer with the fake objects
	appInformer := factory.Argoproj().V1alpha1().Applications().Informer()
	// TODO(jessesuen): probably should return cancel function so tests can stop background informer
	// ctx, cancel := context.WithCancel(t.Context())
	go appInformer.Run(ctx.Done())
	if !k8scache.WaitForCacheSync(ctx.Done(), appInformer.HasSynced) {
		panic("Timed out waiting for caches to sync")
	}

	projInformer := factory.Argoproj().V1alpha1().AppProjects().Informer()
	go projInformer.Run(ctx.Done())
	if !k8scache.WaitForCacheSync(ctx.Done(), projInformer.HasSynced) {
		panic("Timed out waiting for caches to sync")
	}

	broadcaster := broadcasterMock{
		objects: objects,
	}

	appStateCache := appstate.NewCache(cache.NewCache(cache.NewInMemoryCache(time.Hour)), time.Hour)
	// pre-populate the app cache
	for _, obj := range objects {
		app, ok := obj.(*v1alpha1.Application)
		if ok {
			err := appStateCache.SetAppManagedResources(app.Name, []*v1alpha1.ResourceDiff{})
			require.NoError(t, err)

			// Pre-populate the resource tree based on the app's resources.
			nodes := make([]v1alpha1.ResourceNode, len(app.Status.Resources))
			for i, res := range app.Status.Resources {
				nodes[i] = v1alpha1.ResourceNode{
					Group:     res.Group,
					Kind:      res.Kind,
					Version:   res.Version,
					Name:      res.Name,
					Namespace: res.Namespace,
					UID:       "fake",
				}
			}
			err = appStateCache.SetAppResourcesTree(app.Name, &v1alpha1.ApplicationTree{
				Nodes: nodes,
			})
			require.NoError(t, err)
		}
	}
	appCache := servercache.NewCache(appStateCache, time.Hour, time.Hour)

	kubectl := &kubetest.MockKubectlCmd{}
	kubectl = kubectl.WithGetResourceFunc(func(_ context.Context, _ *rest.Config, gvk schema.GroupVersionKind, name string, namespace string) (*unstructured.Unstructured, error) {
		for _, obj := range objects {
			if obj.GetObjectKind().GroupVersionKind().GroupKind() == gvk.GroupKind() {
				if obj, ok := obj.(*unstructured.Unstructured); ok && obj.GetName() == name && obj.GetNamespace() == namespace {
					return obj, nil
				}
			}
		}
		return nil, nil
	})

	server, _ := NewServer(
		testNamespace,
		kubeclientset,
		fakeAppsClientset,
		factory.Argoproj().V1alpha1().Applications().Lister(),
		appInformer,
		broadcaster,
		mockRepoClient,
		appCache,
		kubectl,
		db,
		enforcer,
		sync.NewKeyLock(),
		settingsMgr,
		projInformer,
		[]string{},
		testEnableEventList,
		true,
	)
	return server.(*Server)
}

func newCachedManagedResources(t *testing.T, server *Server, app *v1alpha1.Application, objects ...*unstructured.Unstructured) *servercache.Cache {
	t.Helper()
	cacheClient := cache.NewCache(cache.NewInMemoryCache(1 * time.Hour))
	appStateCache := appstate.NewCache(cacheClient, time.Minute)
	appInstanceName := app.InstanceName(server.appNamespaceOrDefault(app.Namespace))

	managedResources := make([]*v1alpha1.ResourceDiff, len(objects))
	for i, res := range objects {
		managedResources[i] = &v1alpha1.ResourceDiff{
			Group:     res.GroupVersionKind().Group,
			Kind:      res.GetObjectKind().GroupVersionKind().Kind,
			Name:      res.GetName(),
			Namespace: res.GetNamespace(),
		}
	}
	err := appStateCache.SetAppManagedResources(appInstanceName, managedResources)
	require.NoError(t, err)

	return servercache.NewCache(appStateCache, time.Hour, time.Hour)
}

// return an ApplicationServiceServer which returns fake data
func newTestAppServerWithBenchmark(b *testing.B, objects ...runtime.Object) *Server {
	b.Helper()
	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}
	return newTestAppServerWithEnforcerConfigureWithBenchmark(b, f, objects...)
}

func newTestAppServerWithEnforcerConfigureWithBenchmark(b *testing.B, f func(*rbac.Enforcer), objects ...runtime.Object) *Server {
	b.Helper()
	kubeclientset := fake.NewClientset(&corev1.ConfigMap{
		Namespace: testNamespace,
		Name:      "argocd-cm",
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
	}, &corev1.Secret{
		Name:      "argocd-secret",
		Namespace: testNamespace,
		Data: map[string][]byte{
			"admin.password":   []byte("test"),
			"server.secretkey": []byte("test"),
		},
	})
	ctx := b.Context()
	db := db.NewDB(testNamespace, settings.NewSettingsManager(ctx, kubeclientset, testNamespace), kubeclientset)
	_, err := db.CreateRepository(ctx, fakeRepo())
	require.NoError(b, err)
	_, err = db.CreateCluster(ctx, fakeCluster())
	require.NoError(b, err)

	mockRepoClient := &mocks.Clientset{RepoServerServiceClient: fakeRepoServerClient(false)}

	defaultProj := &v1alpha1.AppProject{
		Name: "default", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
		},
	}
	myProj := &v1alpha1.AppProject{
		Name: "my-proj", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
		},
	}
	projWithSyncWindows := &v1alpha1.AppProject{
		Name: "proj-maint", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			SyncWindows:  v1alpha1.SyncWindows{},
		},
	}
	matchingWindow := &v1alpha1.InlineSyncWindow{
		Kind:         "allow",
		Schedule:     "* * * * *",
		Duration:     "1h",
		Applications: []string{"test-app"},
	}
	projWithSyncWindows.Spec.SyncWindows = append(projWithSyncWindows.Spec.SyncWindows, matchingWindow)

	objects = append(objects, defaultProj, myProj, projWithSyncWindows)

	fakeAppsClientset := apps.NewSimpleClientset(objects...)
	factory := appinformer.NewSharedInformerFactoryWithOptions(fakeAppsClientset, 0, appinformer.WithNamespace(""), appinformer.WithTweakListOptions(func(_ *metav1.ListOptions) {}))
	fakeProjLister := factory.Argoproj().V1alpha1().AppProjects().Lister().AppProjects(testNamespace)

	enforcer := rbac.NewEnforcer(kubeclientset, testNamespace, common.ArgoCDRBACConfigMapName, nil)
	f(enforcer)
	enforcer.SetClaimsEnforcerFunc(rbacpolicy.NewRBACPolicyEnforcer(enforcer, fakeProjLister).EnforceClaims)

	settingsMgr := settings.NewSettingsManager(ctx, kubeclientset, testNamespace)

	// populate the app informer with the fake objects
	appInformer := factory.Argoproj().V1alpha1().Applications().Informer()

	go appInformer.Run(ctx.Done())
	if !k8scache.WaitForCacheSync(ctx.Done(), appInformer.HasSynced) {
		panic("Timed out waiting for caches to sync")
	}

	projInformer := factory.Argoproj().V1alpha1().AppProjects().Informer()
	go projInformer.Run(ctx.Done())
	if !k8scache.WaitForCacheSync(ctx.Done(), projInformer.HasSynced) {
		panic("Timed out waiting for caches to sync")
	}

	broadcaster := broadcasterMock{
		objects: objects,
	}

	appStateCache := appstate.NewCache(cache.NewCache(cache.NewInMemoryCache(time.Hour)), time.Hour)
	// pre-populate the app cache
	for _, obj := range objects {
		app, ok := obj.(*v1alpha1.Application)
		if ok {
			err := appStateCache.SetAppManagedResources(app.Name, []*v1alpha1.ResourceDiff{})
			require.NoError(b, err)

			// Pre-populate the resource tree based on the app's resources.
			nodes := make([]v1alpha1.ResourceNode, len(app.Status.Resources))
			for i, res := range app.Status.Resources {
				nodes[i] = v1alpha1.ResourceNode{
					Group:     res.Group,
					Kind:      res.Kind,
					Version:   res.Version,
					Name:      res.Name,
					Namespace: res.Namespace,
					UID:       "fake",
				}
			}
			err = appStateCache.SetAppResourcesTree(app.Name, &v1alpha1.ApplicationTree{
				Nodes: nodes,
			})
			require.NoError(b, err)
		}
	}
	appCache := servercache.NewCache(appStateCache, time.Hour, time.Hour)

	kubectl := &kubetest.MockKubectlCmd{}
	kubectl = kubectl.WithGetResourceFunc(func(_ context.Context, _ *rest.Config, gvk schema.GroupVersionKind, name string, namespace string) (*unstructured.Unstructured, error) {
		for _, obj := range objects {
			if obj.GetObjectKind().GroupVersionKind().GroupKind() == gvk.GroupKind() {
				if obj, ok := obj.(*unstructured.Unstructured); ok && obj.GetName() == name && obj.GetNamespace() == namespace {
					return obj, nil
				}
			}
		}
		return nil, nil
	})

	server, _ := NewServer(
		testNamespace,
		kubeclientset,
		fakeAppsClientset,
		factory.Argoproj().V1alpha1().Applications().Lister(),
		appInformer,
		broadcaster,
		mockRepoClient,
		appCache,
		kubectl,
		db,
		enforcer,
		sync.NewKeyLock(),
		settingsMgr,
		projInformer,
		[]string{},
		testEnableEventList,
		true,
	)
	return server.(*Server)
}

const fakeApp = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: test-app
  namespace: default
spec:
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
    targetRevision: HEAD
    ksonnet:
      environment: default
  destination:
    namespace: ` + test.FakeDestNamespace + `
    server: https://cluster-api.example.com
`

const fakeAppWithDestName = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: test-app
  namespace: default
spec:
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
    targetRevision: HEAD
    ksonnet:
      environment: default
  destination:
    namespace: ` + test.FakeDestNamespace + `
    name: fake-cluster
`

const fakeAppWithAnnotations = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: test-app
  namespace: default
  annotations:
    test.annotation: test
spec:
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
    targetRevision: HEAD
    ksonnet:
      environment: default
  destination:
    namespace: ` + test.FakeDestNamespace + `
    server: https://cluster-api.example.com
`

func newTestAppWithDestName(opts ...func(app *v1alpha1.Application)) *v1alpha1.Application {
	return createTestApp(fakeAppWithDestName, opts...)
}

func newTestApp(opts ...func(app *v1alpha1.Application)) *v1alpha1.Application {
	return createTestApp(fakeApp, opts...)
}

func newMultiSourceTestApp(opts ...func(app *v1alpha1.Application)) *v1alpha1.Application {
	multiSourceApp := newTestApp(opts...)
	multiSourceApp.Name = "multi-source-app"
	multiSourceApp.Spec = v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
				Path:           "helm-guestbook",
				TargetRevision: "appbranch1",
			},
			{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
				Path:           "kustomize-guestbook",
				TargetRevision: "appbranch2",
			},
		},
		Destination: v1alpha1.ApplicationDestination{
			Server:    "https://cluster-api.example.com",
			Namespace: test.FakeDestNamespace,
		},
	}
	return multiSourceApp
}

func newTestAppWithAnnotations(opts ...func(app *v1alpha1.Application)) *v1alpha1.Application {
	return createTestApp(fakeAppWithAnnotations, opts...)
}

func createTestApp(testApp string, opts ...func(app *v1alpha1.Application)) *v1alpha1.Application {
	var app v1alpha1.Application
	err := yaml.Unmarshal([]byte(testApp), &app)
	if err != nil {
		panic(err)
	}
	for i := range opts {
		opts[i](&app)
	}
	return &app
}

type TestServerStream struct {
	ctx        context.Context
	appName    string
	headerSent bool
	project    string
}

func (t *TestServerStream) SetHeader(metadata.MD) error {
	return nil
}

func (t *TestServerStream) SendHeader(metadata.MD) error {
	return nil
}

func (t *TestServerStream) SetTrailer(metadata.MD) {}

func (t *TestServerStream) Context() context.Context {
	return t.ctx
}

func (t *TestServerStream) SendMsg(_ any) error {
	return nil
}

func (t *TestServerStream) RecvMsg(_ any) error {
	return nil
}

func (t *TestServerStream) SendAndClose(_ *apiclient.ManifestResponse) error {
	return nil
}

func (t *TestServerStream) Recv() (*application.ApplicationManifestQueryWithFilesWrapper, error) {
	if !t.headerSent {
		t.headerSent = true
		return &application.ApplicationManifestQueryWithFilesWrapper{Part: &application.ApplicationManifestQueryWithFilesWrapper_Query{
			Query: &application.ApplicationManifestQueryWithFiles{
				Name:     new(t.appName),
				Project:  new(t.project),
				Checksum: new(""),
			},
		}}, nil
	}
	return nil, io.EOF
}

func (t *TestServerStream) ServerStream() TestServerStream {
	return TestServerStream{}
}

type TestResourceTreeServer struct {
	ctx context.Context
}

func (t *TestResourceTreeServer) Send(_ *v1alpha1.ApplicationTree) error {
	return nil
}

func (t *TestResourceTreeServer) SetHeader(metadata.MD) error {
	return nil
}

func (t *TestResourceTreeServer) SendHeader(metadata.MD) error {
	return nil
}

func (t *TestResourceTreeServer) SetTrailer(metadata.MD) {}

func (t *TestResourceTreeServer) Context() context.Context {
	return t.ctx
}

func (t *TestResourceTreeServer) SendMsg(_ any) error {
	return nil
}

func (t *TestResourceTreeServer) RecvMsg(_ any) error {
	return nil
}

type TestPodLogsServer struct {
	ctx context.Context
}

func (t *TestPodLogsServer) Send(_ *application.LogEntry) error {
	return nil
}

func (t *TestPodLogsServer) SetHeader(metadata.MD) error {
	return nil
}

func (t *TestPodLogsServer) SendHeader(metadata.MD) error {
	return nil
}

func (t *TestPodLogsServer) SetTrailer(metadata.MD) {}

func (t *TestPodLogsServer) Context() context.Context {
	return t.ctx
}

func (t *TestPodLogsServer) SendMsg(_ any) error {
	return nil
}

func (t *TestPodLogsServer) RecvMsg(_ any) error {
	return nil
}

func TestNoAppEnumeration(t *testing.T) {
	// This test ensures that malicious users can't infer the existence or non-existence of Applications by inspecting
	// error messages. The errors for "app does not exist" must be the same as errors for "you aren't allowed to
	// interact with this app."

	// These tests are only important on API calls where the full app RBAC name (project, namespace, and name) is _not_
	// known based on the query parameters. For example, the Create call cannot leak existence of Applications, because
	// the Application's project, namespace, and name are all specified in the API call. The call can be rejected
	// immediately if the user does not have access. But the Delete endpoint may be called with just the Application
	// name. So we cannot return a different error message for "does not exist" and "you don't have delete permissions,"
	// because the user could infer that the Application exists if they do not get the "does not exist" message. For
	// endpoints that do not require the full RBAC name, we must return a generic "permission denied" for both "does not
	// exist" and "no access."

	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:none")
	}
	deployment := appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "test",
		Namespace:  "test",
	}
	testApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "test"
		app.Status.Resources = []v1alpha1.ResourceStatus{
			{
				Group:     deployment.GroupVersionKind().Group,
				Kind:      deployment.GroupVersionKind().Kind,
				Version:   deployment.GroupVersionKind().Version,
				Name:      deployment.Name,
				Namespace: deployment.Namespace,
				Status:    "Synced",
			},
		}
		app.Status.History = []v1alpha1.RevisionHistory{
			{
				ID: 0,
				Source: v1alpha1.ApplicationSource{
					TargetRevision: "something-old",
				},
			},
		}
	})
	testHelmApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "test-helm"
		app.Spec.Source.Path = ""
		app.Spec.Source.Chart = "test"
		app.Status.Resources = []v1alpha1.ResourceStatus{
			{
				Group:     deployment.GroupVersionKind().Group,
				Kind:      deployment.GroupVersionKind().Kind,
				Version:   deployment.GroupVersionKind().Version,
				Name:      deployment.Name,
				Namespace: deployment.Namespace,
				Status:    "Synced",
			},
		}
		app.Status.History = []v1alpha1.RevisionHistory{
			{
				ID: 0,
				Source: v1alpha1.ApplicationSource{
					TargetRevision: "something-old",
				},
			},
		}
	})
	testAppMulti := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "test-multi"
		app.Spec.Sources = v1alpha1.ApplicationSources{
			v1alpha1.ApplicationSource{
				TargetRevision: "something-old",
			},
			v1alpha1.ApplicationSource{
				TargetRevision: "something-old",
			},
		}
		app.Status.Resources = []v1alpha1.ResourceStatus{
			{
				Group:     deployment.GroupVersionKind().Group,
				Kind:      deployment.GroupVersionKind().Kind,
				Version:   deployment.GroupVersionKind().Version,
				Name:      deployment.Name,
				Namespace: deployment.Namespace,
				Status:    "Synced",
			},
		}
		app.Status.History = []v1alpha1.RevisionHistory{
			{
				ID: 1,
				Sources: v1alpha1.ApplicationSources{
					v1alpha1.ApplicationSource{
						TargetRevision: "something-old",
					},
					v1alpha1.ApplicationSource{
						TargetRevision: "something-old",
					},
				},
			},
		}
	})
	testDeployment := kube.MustToUnstructured(&deployment)
	appServer := newTestAppServerWithEnforcerConfigure(t, f, map[string]string{}, testApp, testHelmApp, testAppMulti, testDeployment)

	noRoleCtx := t.Context()
	//nolint:staticcheck
	adminCtx := context.WithValue(noRoleCtx, "claims", &jwt.MapClaims{"groups": []string{"admin"}})

	t.Run("Get", func(t *testing.T) {
		_, err := appServer.Get(adminCtx, &application.ApplicationQuery{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.Get(noRoleCtx, &application.ApplicationQuery{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Get(adminCtx, &application.ApplicationQuery{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Get(adminCtx, &application.ApplicationQuery{Name: new("doest-not-exist"), Project: []string{"test"}})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("GetManifests", func(t *testing.T) {
		_, err := appServer.GetManifests(adminCtx, &application.ApplicationManifestQuery{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.GetManifests(noRoleCtx, &application.ApplicationManifestQuery{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.GetManifests(adminCtx, &application.ApplicationManifestQuery{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.GetManifests(adminCtx, &application.ApplicationManifestQuery{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("ListResourceEvents", func(t *testing.T) {
		_, err := appServer.ListResourceEvents(adminCtx, &application.ApplicationResourceEventsQuery{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.ListResourceEvents(noRoleCtx, &application.ApplicationResourceEventsQuery{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListResourceEvents(adminCtx, &application.ApplicationResourceEventsQuery{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListResourceEvents(adminCtx, &application.ApplicationResourceEventsQuery{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("UpdateSpec", func(t *testing.T) {
		_, err := appServer.UpdateSpec(adminCtx, &application.ApplicationUpdateSpecRequest{Name: new("test"), Spec: &v1alpha1.ApplicationSpec{
			Destination: v1alpha1.ApplicationDestination{Namespace: "default", Server: "https://cluster-api.example.com"},
			Source:      &v1alpha1.ApplicationSource{RepoURL: "https://some-fake-source", Path: "."},
		}})
		require.NoError(t, err)
		_, err = appServer.UpdateSpec(noRoleCtx, &application.ApplicationUpdateSpecRequest{Name: new("test"), Spec: &v1alpha1.ApplicationSpec{
			Destination: v1alpha1.ApplicationDestination{Namespace: "default", Server: "https://cluster-api.example.com"},
			Source:      &v1alpha1.ApplicationSource{RepoURL: "https://some-fake-source", Path: "."},
		}})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.UpdateSpec(adminCtx, &application.ApplicationUpdateSpecRequest{Name: new("doest-not-exist"), Spec: &v1alpha1.ApplicationSpec{
			Destination: v1alpha1.ApplicationDestination{Namespace: "default", Server: "https://cluster-api.example.com"},
			Source:      &v1alpha1.ApplicationSource{RepoURL: "https://some-fake-source", Path: "."},
		}})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.UpdateSpec(adminCtx, &application.ApplicationUpdateSpecRequest{Name: new("doest-not-exist"), Project: new("test"), Spec: &v1alpha1.ApplicationSpec{
			Destination: v1alpha1.ApplicationDestination{Namespace: "default", Server: "https://cluster-api.example.com"},
			Source:      &v1alpha1.ApplicationSource{RepoURL: "https://some-fake-source", Path: "."},
		}})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("Patch", func(t *testing.T) {
		_, err := appServer.Patch(adminCtx, &application.ApplicationPatchRequest{Name: new("test"), Patch: new(`[{"op": "replace", "path": "/spec/source/path", "value": "foo"}]`)})
		require.NoError(t, err)
		_, err = appServer.Patch(noRoleCtx, &application.ApplicationPatchRequest{Name: new("test"), Patch: new(`[{"op": "replace", "path": "/spec/source/path", "value": "foo"}]`)})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Patch(adminCtx, &application.ApplicationPatchRequest{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Patch(adminCtx, &application.ApplicationPatchRequest{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("GetResource", func(t *testing.T) {
		_, err := appServer.GetResource(adminCtx, &application.ApplicationResourceRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.NoError(t, err)
		_, err = appServer.GetResource(noRoleCtx, &application.ApplicationResourceRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.GetResource(adminCtx, &application.ApplicationResourceRequest{Name: new("doest-not-exist"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.GetResource(adminCtx, &application.ApplicationResourceRequest{Name: new("doest-not-exist"), Project: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("PatchResource", func(t *testing.T) {
		_, err := appServer.PatchResource(adminCtx, &application.ApplicationResourcePatchRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test"), Patch: new(`[{"op": "replace", "path": "/spec/replicas", "value": 3}]`)})
		// This will always throw an error, because the kubectl mock for PatchResource is hard-coded to return nil.
		// The best we can do is to confirm we get past the permission check.
		assert.NotEqual(t, common.PermissionDeniedAPIError.Error(), err.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.PatchResource(noRoleCtx, &application.ApplicationResourcePatchRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test"), Patch: new(`[{"op": "replace", "path": "/spec/replicas", "value": 3}]`)})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.PatchResource(adminCtx, &application.ApplicationResourcePatchRequest{Name: new("doest-not-exist"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test"), Patch: new(`[{"op": "replace", "path": "/spec/replicas", "value": 3}]`)})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.PatchResource(adminCtx, &application.ApplicationResourcePatchRequest{Name: new("doest-not-exist"), Project: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test"), Patch: new(`[{"op": "replace", "path": "/spec/replicas", "value": 3}]`)})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("DeleteResource", func(t *testing.T) {
		_, err := appServer.DeleteResource(adminCtx, &application.ApplicationResourceDeleteRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.NoError(t, err)
		_, err = appServer.DeleteResource(noRoleCtx, &application.ApplicationResourceDeleteRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.DeleteResource(adminCtx, &application.ApplicationResourceDeleteRequest{Name: new("doest-not-exist"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.DeleteResource(adminCtx, &application.ApplicationResourceDeleteRequest{Name: new("doest-not-exist"), Project: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("ResourceTree", func(t *testing.T) {
		_, err := appServer.ResourceTree(adminCtx, &application.ResourcesQuery{ApplicationName: new("test")})
		require.NoError(t, err)
		_, err = appServer.ResourceTree(noRoleCtx, &application.ResourcesQuery{ApplicationName: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ResourceTree(adminCtx, &application.ResourcesQuery{ApplicationName: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ResourceTree(adminCtx, &application.ResourcesQuery{ApplicationName: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("RevisionMetadata", func(t *testing.T) {
		_, err := appServer.RevisionMetadata(adminCtx, &application.RevisionMetadataQuery{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.RevisionMetadata(adminCtx, &application.RevisionMetadataQuery{Name: new("test-multi"), SourceIndex: new(int32(0)), VersionId: new(int32(1))})
		require.NoError(t, err)
		_, err = appServer.RevisionMetadata(noRoleCtx, &application.RevisionMetadataQuery{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RevisionMetadata(adminCtx, &application.RevisionMetadataQuery{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RevisionMetadata(adminCtx, &application.RevisionMetadataQuery{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("RevisionChartDetails", func(t *testing.T) {
		_, err := appServer.RevisionChartDetails(adminCtx, &application.RevisionMetadataQuery{Name: new("test-helm")})
		require.NoError(t, err)
		_, err = appServer.RevisionChartDetails(noRoleCtx, &application.RevisionMetadataQuery{Name: new("test-helm")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RevisionChartDetails(adminCtx, &application.RevisionMetadataQuery{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RevisionChartDetails(adminCtx, &application.RevisionMetadataQuery{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("ManagedResources", func(t *testing.T) {
		_, err := appServer.ManagedResources(adminCtx, &application.ResourcesQuery{ApplicationName: new("test")})
		require.NoError(t, err)
		_, err = appServer.ManagedResources(noRoleCtx, &application.ResourcesQuery{ApplicationName: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ManagedResources(adminCtx, &application.ResourcesQuery{ApplicationName: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ManagedResources(adminCtx, &application.ResourcesQuery{ApplicationName: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("Sync", func(t *testing.T) {
		_, err := appServer.Sync(adminCtx, &application.ApplicationSyncRequest{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.Sync(noRoleCtx, &application.ApplicationSyncRequest{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Sync(adminCtx, &application.ApplicationSyncRequest{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Sync(adminCtx, &application.ApplicationSyncRequest{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("TerminateOperation", func(t *testing.T) {
		// The sync operation is already started from the previous test. We just need to set the field that the
		// controller would set if this were an actual Argo CD environment.
		setSyncRunningOperationState(t, appServer)
		_, err := appServer.TerminateOperation(adminCtx, &application.OperationTerminateRequest{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.TerminateOperation(noRoleCtx, &application.OperationTerminateRequest{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.TerminateOperation(adminCtx, &application.OperationTerminateRequest{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.TerminateOperation(adminCtx, &application.OperationTerminateRequest{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("Rollback", func(t *testing.T) {
		unsetSyncRunningOperationState(t, appServer)
		_, err := appServer.Rollback(adminCtx, &application.ApplicationRollbackRequest{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.Rollback(adminCtx, &application.ApplicationRollbackRequest{Name: new("test-multi"), Id: new(int64(1))})
		require.NoError(t, err)
		_, err = appServer.Rollback(noRoleCtx, &application.ApplicationRollbackRequest{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Rollback(adminCtx, &application.ApplicationRollbackRequest{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Rollback(adminCtx, &application.ApplicationRollbackRequest{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("ListResourceActions", func(t *testing.T) {
		_, err := appServer.ListResourceActions(adminCtx, &application.ApplicationResourceRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.NoError(t, err)
		_, err = appServer.ListResourceActions(noRoleCtx, &application.ApplicationResourceRequest{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListResourceActions(noRoleCtx, &application.ApplicationResourceRequest{Group: new("argoproj.io"), Kind: new("Application"), Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListResourceActions(adminCtx, &application.ApplicationResourceRequest{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListResourceActions(adminCtx, &application.ApplicationResourceRequest{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	//nolint:staticcheck // SA1019: RunResourceAction is deprecated, but we still need to support it for backward compatibility.
	t.Run("RunResourceAction", func(t *testing.T) {
		_, err := appServer.RunResourceAction(adminCtx, &application.ResourceActionRunRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test"), Action: new("restart")})
		require.NoError(t, err)
		_, err = appServer.RunResourceAction(noRoleCtx, &application.ResourceActionRunRequest{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RunResourceAction(noRoleCtx, &application.ResourceActionRunRequest{Group: new("argoproj.io"), Kind: new("Application"), Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RunResourceAction(adminCtx, &application.ResourceActionRunRequest{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RunResourceAction(adminCtx, &application.ResourceActionRunRequest{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("RunResourceActionV2", func(t *testing.T) {
		_, err := appServer.RunResourceActionV2(adminCtx, &application.ResourceActionRunRequestV2{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test"), Action: new("restart")})
		require.NoError(t, err)
		_, err = appServer.RunResourceActionV2(noRoleCtx, &application.ResourceActionRunRequestV2{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RunResourceActionV2(noRoleCtx, &application.ResourceActionRunRequestV2{Group: new("argoproj.io"), Kind: new("Application"), Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RunResourceActionV2(adminCtx, &application.ResourceActionRunRequestV2{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.RunResourceActionV2(adminCtx, &application.ResourceActionRunRequestV2{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("GetApplicationSyncWindows", func(t *testing.T) {
		_, err := appServer.GetApplicationSyncWindows(adminCtx, &application.ApplicationSyncWindowsQuery{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.GetApplicationSyncWindows(noRoleCtx, &application.ApplicationSyncWindowsQuery{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.GetApplicationSyncWindows(adminCtx, &application.ApplicationSyncWindowsQuery{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.GetApplicationSyncWindows(adminCtx, &application.ApplicationSyncWindowsQuery{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("GetManifestsWithFiles", func(t *testing.T) {
		err := appServer.GetManifestsWithFiles(&TestServerStream{ctx: adminCtx, appName: "test"})
		require.NoError(t, err)
		err = appServer.GetManifestsWithFiles(&TestServerStream{ctx: noRoleCtx, appName: "test"})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		err = appServer.GetManifestsWithFiles(&TestServerStream{ctx: adminCtx, appName: "does-not-exist"})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		err = appServer.GetManifestsWithFiles(&TestServerStream{ctx: adminCtx, appName: "does-not-exist", project: "test"})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"does-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("WatchResourceTree", func(t *testing.T) {
		err := appServer.WatchResourceTree(&application.ResourcesQuery{ApplicationName: new("test")}, &TestResourceTreeServer{ctx: adminCtx})
		require.NoError(t, err)
		err = appServer.WatchResourceTree(&application.ResourcesQuery{ApplicationName: new("test")}, &TestResourceTreeServer{ctx: noRoleCtx})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		err = appServer.WatchResourceTree(&application.ResourcesQuery{ApplicationName: new("does-not-exist")}, &TestResourceTreeServer{ctx: adminCtx})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		err = appServer.WatchResourceTree(&application.ResourcesQuery{ApplicationName: new("does-not-exist"), Project: new("test")}, &TestResourceTreeServer{ctx: adminCtx})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"does-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("PodLogs", func(t *testing.T) {
		err := appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("test")}, &TestPodLogsServer{ctx: adminCtx})
		require.NoError(t, err)
		err = appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("test")}, &TestPodLogsServer{ctx: noRoleCtx})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		err = appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("does-not-exist")}, &TestPodLogsServer{ctx: adminCtx})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		err = appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("does-not-exist"), Project: new("test")}, &TestPodLogsServer{ctx: adminCtx})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"does-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("ListLinks", func(t *testing.T) {
		_, err := appServer.ListLinks(adminCtx, &application.ListAppLinksRequest{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.ListLinks(noRoleCtx, &application.ListAppLinksRequest{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListLinks(adminCtx, &application.ListAppLinksRequest{Name: new("does-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListLinks(adminCtx, &application.ListAppLinksRequest{Name: new("does-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"does-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	t.Run("ListResourceLinks", func(t *testing.T) {
		_, err := appServer.ListResourceLinks(adminCtx, &application.ApplicationResourceRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.NoError(t, err)
		_, err = appServer.ListResourceLinks(noRoleCtx, &application.ApplicationResourceRequest{Name: new("test"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListResourceLinks(adminCtx, &application.ApplicationResourceRequest{Name: new("does-not-exist"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.ListResourceLinks(adminCtx, &application.ApplicationResourceRequest{Name: new("does-not-exist"), ResourceName: new("test"), Group: new("apps"), Kind: new("Deployment"), Namespace: new("test"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"does-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})

	// Do this last so other stuff doesn't fail.
	t.Run("Delete", func(t *testing.T) {
		_, err := appServer.Delete(adminCtx, &application.ApplicationDeleteRequest{Name: new("test")})
		require.NoError(t, err)
		_, err = appServer.Delete(noRoleCtx, &application.ApplicationDeleteRequest{Name: new("test")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Delete(adminCtx, &application.ApplicationDeleteRequest{Name: new("doest-not-exist")})
		require.EqualError(t, err, common.PermissionDeniedAPIError.Error(), "error message must be _only_ the permission error, to avoid leaking information about app existence")
		_, err = appServer.Delete(adminCtx, &application.ApplicationDeleteRequest{Name: new("doest-not-exist"), Project: new("test")})
		assert.EqualError(t, err, "rpc error: code = NotFound desc = applications.argoproj.io \"doest-not-exist\" not found", "when the request specifies a project, we can return the standard k8s error message")
	})
}

// setSyncRunningOperationState simulates starting a sync operation on the given app.
func setSyncRunningOperationState(t *testing.T, appServer *Server) {
	t.Helper()
	appIf := appServer.appclientset.ArgoprojV1alpha1().Applications("default")
	app, err := appIf.Get(t.Context(), "test", metav1.GetOptions{})
	require.NoError(t, err)
	// This sets the status that would be set by the controller usually.
	app.Status.OperationState = &v1alpha1.OperationState{Phase: synccommon.OperationRunning, Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}}
	_, err = appIf.Update(t.Context(), app, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// unsetSyncRunningOperationState simulates finishing a sync operation on the given app.
func unsetSyncRunningOperationState(t *testing.T, appServer *Server) {
	t.Helper()
	appIf := appServer.appclientset.ArgoprojV1alpha1().Applications("default")
	app, err := appIf.Get(t.Context(), "test", metav1.GetOptions{})
	require.NoError(t, err)
	app.Operation = nil
	app.Status.OperationState = nil
	_, err = appIf.Update(t.Context(), app, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func TestListAppsInNamespaceWithLabels(t *testing.T) {
	appServer := newTestAppServer(t, newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App1"
		app.Namespace = "test-namespace"
		app.SetLabels(map[string]string{"key1": "value1", "key2": "value1"})
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App2"
		app.Namespace = "test-namespace"
		app.SetLabels(map[string]string{"key1": "value2"})
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App3"
		app.Namespace = "test-namespace"
		app.SetLabels(map[string]string{"key1": "value3"})
	}))
	appServer.ns = "test-namespace"
	appQuery := application.ApplicationQuery{}
	namespace := "test-namespace"
	appQuery.AppNamespace = &namespace
	testListAppsWithLabels(t, appQuery, appServer)
}

func TestListAppsInDefaultNSWithLabels(t *testing.T) {
	appServer := newTestAppServer(t, newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App1"
		app.SetLabels(map[string]string{"key1": "value1", "key2": "value1"})
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App2"
		app.SetLabels(map[string]string{"key1": "value2"})
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App3"
		app.SetLabels(map[string]string{"key1": "value3"})
	}))
	appQuery := application.ApplicationQuery{}
	testListAppsWithLabels(t, appQuery, appServer)
}

func testListAppsWithLabels(t *testing.T, appQuery application.ApplicationQuery, appServer *Server) {
	t.Helper()
	validTests := []struct {
		testName       string
		label          string
		expectedResult []string
	}{
		{
			testName:       "Equality based filtering using '=' operator",
			label:          "key1=value1",
			expectedResult: []string{"App1"},
		},
		{
			testName:       "Equality based filtering using '==' operator",
			label:          "key1==value1",
			expectedResult: []string{"App1"},
		},
		{
			testName:       "Equality based filtering using '!=' operator",
			label:          "key1!=value1",
			expectedResult: []string{"App2", "App3"},
		},
		{
			testName:       "Set based filtering using 'in' operator",
			label:          "key1 in (value1, value3)",
			expectedResult: []string{"App1", "App3"},
		},
		{
			testName:       "Set based filtering using 'notin' operator",
			label:          "key1 notin (value1, value3)",
			expectedResult: []string{"App2"},
		},
		{
			testName:       "Set based filtering using 'exists' operator",
			label:          "key1",
			expectedResult: []string{"App1", "App2", "App3"},
		},
		{
			testName:       "Set based filtering using 'not exists' operator",
			label:          "!key2",
			expectedResult: []string{"App2", "App3"},
		},
	}
	// test valid scenarios
	for _, validTest := range validTests {
		t.Run(validTest.testName, func(t *testing.T) {
			appQuery.Selector = &validTest.label
			res, err := appServer.List(t.Context(), &appQuery)
			require.NoError(t, err)
			apps := []string{}
			for i := range res.Items {
				apps = append(apps, res.Items[i].Name)
			}
			assert.Equal(t, validTest.expectedResult, apps)
		})
	}

	invalidTests := []struct {
		testName    string
		label       string
		errorMesage string
	}{
		{
			testName:    "Set based filtering using '>' operator",
			label:       "key1>value1",
			errorMesage: "error parsing the selector",
		},
		{
			testName:    "Set based filtering using '<' operator",
			label:       "key1<value1",
			errorMesage: "error parsing the selector",
		},
	}
	// test invalid scenarios
	for _, invalidTest := range invalidTests {
		t.Run(invalidTest.testName, func(t *testing.T) {
			appQuery.Selector = &invalidTest.label
			_, err := appServer.List(t.Context(), &appQuery)
			assert.ErrorContains(t, err, invalidTest.errorMesage)
		})
	}
}

func TestListAppWithProjects(t *testing.T) {
	appServer := newTestAppServer(t, newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App1"
		app.Spec.Project = "test-project1"
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App2"
		app.Spec.Project = "test-project2"
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App3"
		app.Spec.Project = "test-project3"
	}))

	t.Run("List all apps", func(t *testing.T) {
		appQuery := application.ApplicationQuery{}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 3)
	})

	t.Run("List apps with projects filter set", func(t *testing.T) {
		appQuery := application.ApplicationQuery{Projects: []string{"test-project1"}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 1)
		for _, app := range appList.Items {
			assert.Equal(t, "test-project1", app.Spec.Project)
		}
	})

	t.Run("List apps with project filter set (legacy field)", func(t *testing.T) {
		appQuery := application.ApplicationQuery{Project: []string{"test-project1"}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 1)
		for _, app := range appList.Items {
			assert.Equal(t, "test-project1", app.Spec.Project)
		}
	})

	t.Run("List apps with both projects and project filter set", func(t *testing.T) {
		// If the older field is present, we should use it instead of the newer field.
		appQuery := application.ApplicationQuery{Project: []string{"test-project1"}, Projects: []string{"test-project2"}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 1)
		for _, app := range appList.Items {
			assert.Equal(t, "test-project1", app.Spec.Project)
		}
	})
}

func TestListAppWithNames(t *testing.T) {
	appServer := newTestAppServer(t, newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App1"
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App2"
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App3"
	}))

	t.Run("List all apps", func(t *testing.T) {
		appQuery := application.ApplicationQuery{}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 3)
	})

	t.Run("List apps with names filter set", func(t *testing.T) {
		appQuery := application.ApplicationQuery{Names: []string{"App1", "App3"}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 2)
		for _, app := range appList.Items {
			assert.Contains(t, []string{"App1", "App3"}, app.Name)
		}
	})

	t.Run("List apps with empty names filter returns all apps", func(t *testing.T) {
		appQuery := application.ApplicationQuery{Names: []string{}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 3)
	})
}

func TestListAppWithNamespacedNames(t *testing.T) {
	// The same application name in two namespaces, as possible with apps-in-any-namespace.
	appServer := newTestAppServer(t, newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App1"
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "App1"
		app.Namespace = "argocd-1"
	}))
	appServer.enabledNamespaces = []string{"argocd-1"}

	t.Run("List apps with a namespace qualified name returns only the app in that namespace", func(t *testing.T) {
		appQuery := application.ApplicationQuery{Names: []string{"argocd-1/App1"}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		require.Len(t, appList.Items, 1)
		assert.Equal(t, "argocd-1", appList.Items[0].Namespace)
	})

	t.Run("List apps with an unqualified name returns the app in every namespace", func(t *testing.T) {
		appQuery := application.ApplicationQuery{Names: []string{"App1"}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Len(t, appList.Items, 2)
	})

	t.Run("List apps with a name qualified by an unknown namespace returns nothing", func(t *testing.T) {
		appQuery := application.ApplicationQuery{Names: []string{"argocd-2/App1"}}
		appList, err := appServer.List(t.Context(), &appQuery)
		require.NoError(t, err)
		assert.Empty(t, appList.Items)
	})
}

func TestWatchAppsWithNamesFilter(t *testing.T) {
	matchApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "match-app"
	})
	otherApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "other-app"
	})
	appServer := newTestAppServer(t, matchApp, otherApp)

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel immediately so Watch returns after emitting the initial ADDED events for the existing
	// applications instead of blocking on the broadcaster loop.
	cancel()
	ws := &mockApplicationWatchServer{ctx: ctx}

	err := appServer.Watch(&application.ApplicationQuery{Names: []string{"match-app"}}, ws)
	require.NoError(t, err)

	// The initial send loop always emits the matching application, and the names filter must never
	// let a non-matching application through.
	require.NotEmpty(t, ws.sent)
	for _, event := range ws.sent {
		assert.Equal(t, "match-app", event.Application.Name)
	}
}

func TestWatchAppsWithNamespacedNamesFilter(t *testing.T) {
	// The same application name in two namespaces, as possible with apps-in-any-namespace.
	matchApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "match-app"
		app.Namespace = "argocd-1"
	})
	otherApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "match-app"
	})
	appServer := newTestAppServer(t, matchApp, otherApp)
	appServer.enabledNamespaces = []string{"argocd-1"}

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel immediately so Watch returns after emitting the initial ADDED events for the existing
	// applications instead of blocking on the broadcaster loop.
	cancel()
	ws := &mockApplicationWatchServer{ctx: ctx}

	err := appServer.Watch(&application.ApplicationQuery{Names: []string{"argocd-1/match-app"}}, ws)
	require.NoError(t, err)

	// A namespace qualified name must not let the same name in another namespace through.
	require.NotEmpty(t, ws.sent)
	for _, event := range ws.sent {
		assert.Equal(t, "argocd-1", event.Application.Namespace)
	}
}

// listThenPublishLister returns the informer snapshot and then publishes a newer
// application. That is the update Watch must not miss between subscribing and listing.
type listThenPublishLister struct {
	applisters.ApplicationLister
	publish func()
}

func (l *listThenPublishLister) List(selector labels.Selector) ([]*v1alpha1.Application, error) {
	apps, err := l.ApplicationLister.List(selector)
	if err != nil {
		return nil, err
	}
	l.publish()
	return apps, nil
}

// publishThenReturnLister publishes while Watch is inside List, then returns a
// fixed snapshot. Events published here are already buffered when the snapshot
// resource versions are recorded.
type publishThenReturnLister struct {
	applisters.ApplicationLister
	publish func()
	apps    []*v1alpha1.Application
}

func (l *publishThenReturnLister) List(labels.Selector) ([]*v1alpha1.Application, error) {
	l.publish()
	return l.apps, nil
}

type recordingWatchServer struct {
	googlegrpc.ServerStream
	ctx context.Context
	got chan *v1alpha1.ApplicationWatchEvent
}

func (s *recordingWatchServer) Send(event *v1alpha1.ApplicationWatchEvent) error {
	s.got <- event
	return nil
}

func (s *recordingWatchServer) Context() context.Context {
	return s.ctx
}

// TestWatchDeliversUpdatePublishedDuringInitialList reproduces the application
// watch race that made `argocd app sync` time out after the controller had
// already synced. The completion is published while Watch is listing the
// informer. The watch must deliver that completion, because a later
// reconciliation that does not change the application never sends another event.
func TestWatchDeliversUpdatePublishedDuringInitialList(t *testing.T) {
	app := newTestApp(func(app *v1alpha1.Application) {
		app.ResourceVersion = "1"
		app.Status.Sync.Status = v1alpha1.SyncStatusCodeOutOfSync
	})
	appServer := newTestAppServer(t, app)

	broadcaster := broadcast.NewHandler[v1alpha1.Application, v1alpha1.ApplicationWatchEvent](
		func(app *v1alpha1.Application, eventType watch.EventType) *v1alpha1.ApplicationWatchEvent {
			return &v1alpha1.ApplicationWatchEvent{Application: *app, Type: eventType}
		},
		applog.GetAppLogFields,
	)
	appServer.appBroadcaster = broadcaster
	appServer.appLister = &listThenPublishLister{
		ApplicationLister: appServer.appLister,
		publish: func() {
			updated := app.DeepCopy()
			updated.ResourceVersion = "2"
			updated.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
			updated.Status.OperationState = &v1alpha1.OperationState{Phase: synccommon.OperationSucceeded}
			broadcaster.OnUpdate(app, updated)
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	ws := &recordingWatchServer{ctx: ctx, got: make(chan *v1alpha1.ApplicationWatchEvent, 8)}
	watchDone := make(chan error, 1)
	go func() {
		name := app.Name
		resourceVersion := "1"
		watchDone <- appServer.Watch(&application.ApplicationQuery{
			Name:            &name,
			ResourceVersion: &resourceVersion,
		}, ws)
	}()
	defer func() {
		cancel()
		require.NoError(t, <-watchDone)
	}()

	var seen []v1alpha1.SyncStatusCode
	deadline := time.Now().Add(time.Second)
	for {
		select {
		case event := <-ws.got:
			seen = append(seen, event.Application.Status.Sync.Status)
			if slices.Contains(seen, v1alpha1.SyncStatusCodeSynced) {
				return
			}
		default:
			if time.Now().After(deadline) {
				t.Fatalf("watch missed the sync completion published while the initial application list was in progress; got %v", seen)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// TestWatchSuppressesEventsBufferedBeforeNewerSnapshot covers the resource-version
// guard. List observes version 3 while versions 2 and 3 are already buffered, and
// version 4 follows them. The watch must send the snapshot and version 4, and must
// not move the client back to version 2 or repeat version 3.
func TestWatchSuppressesEventsBufferedBeforeNewerSnapshot(t *testing.T) {
	app := newTestApp(func(app *v1alpha1.Application) {
		app.ResourceVersion = "1"
	})
	appServer := newTestAppServer(t, app)

	broadcaster := broadcast.NewHandler[v1alpha1.Application, v1alpha1.ApplicationWatchEvent](
		func(app *v1alpha1.Application, eventType watch.EventType) *v1alpha1.ApplicationWatchEvent {
			return &v1alpha1.ApplicationWatchEvent{Application: *app, Type: eventType}
		},
		applog.GetAppLogFields,
	)
	appServer.appBroadcaster = broadcaster
	snapshot := app.DeepCopy()
	snapshot.ResourceVersion = "3"
	appServer.appLister = &publishThenReturnLister{
		ApplicationLister: appServer.appLister,
		publish: func() {
			for _, rv := range []string{"2", "3", "4"} {
				updated := app.DeepCopy()
				updated.ResourceVersion = rv
				broadcaster.OnUpdate(app, updated)
			}
		},
		apps: []*v1alpha1.Application{snapshot},
	}

	ctx, cancel := context.WithCancel(t.Context())
	ws := &recordingWatchServer{ctx: ctx, got: make(chan *v1alpha1.ApplicationWatchEvent, 8)}
	watchDone := make(chan error, 1)
	go func() {
		name := app.Name
		resourceVersion := "1"
		watchDone <- appServer.Watch(&application.ApplicationQuery{
			Name:            &name,
			ResourceVersion: &resourceVersion,
		}, ws)
	}()
	defer func() {
		cancel()
		require.NoError(t, <-watchDone)
	}()

	var seen []string
	deadline := time.Now().Add(time.Second)
	for len(seen) < 2 {
		select {
		case event := <-ws.got:
			seen = append(seen, event.Application.ResourceVersion)
		default:
			if time.Now().After(deadline) {
				t.Fatalf("watch did not deliver the snapshot and the newer event; got %v", seen)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for {
		select {
		case event := <-ws.got:
			seen = append(seen, event.Application.ResourceVersion)
		default:
			require.Equal(t, []string{"3", "4"}, seen)
			return
		}
	}
}

func TestListApps(t *testing.T) {
	appServer := newTestAppServer(t, newTestApp(func(app *v1alpha1.Application) {
		app.Name = "bcd"
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "abc"
	}), newTestApp(func(app *v1alpha1.Application) {
		app.Name = "def"
	}))

	res, err := appServer.List(t.Context(), &application.ApplicationQuery{})
	require.NoError(t, err)
	var names []string
	for i := range res.Items {
		names = append(names, res.Items[i].Name)
	}
	assert.Equal(t, []string{"abc", "bcd", "def"}, names)
}

// List returns the informer's objects without copying them, because copying every application on
// every list call dominated List's cost on large instances. If List copied applications again, its
// allocations would grow with the size of each application's status.
func TestListDoesNotCopyApplications(t *testing.T) {
	listAllocs := func(statusSize int) float64 {
		apps := make([]runtime.Object, 0, 50)
		for i := range 50 {
			apps = append(apps, newTestApp(func(app *v1alpha1.Application) {
				app.Name = fmt.Sprintf("app-%02d", i)
				app.Status.Resources = make([]v1alpha1.ResourceStatus, statusSize)
				for j := range app.Status.Resources {
					app.Status.Resources[j] = v1alpha1.ResourceStatus{Kind: "ConfigMap", Name: fmt.Sprintf("cm-%d", j), Health: &v1alpha1.HealthStatus{Status: health.HealthStatusHealthy}}
				}
				app.Status.History = make(v1alpha1.RevisionHistories, statusSize/5)
				for j := range app.Status.History {
					app.Status.History[j] = v1alpha1.RevisionHistory{ID: int64(j), Revision: strconv.Itoa(j), Sources: v1alpha1.ApplicationSources{{RepoURL: "https://example.com/repo.git"}}}
				}
			}))
		}
		appServer := newTestAppServer(t, apps...)
		return testing.AllocsPerRun(20, func() {
			res, err := appServer.List(t.Context(), &application.ApplicationQuery{})
			require.NoError(t, err)
			require.Len(t, res.Items, 50)
		})
	}

	small := listAllocs(1)
	large := listAllocs(500)
	// A deep copy of 50 applications with 500 resources and 100 history entries each allocates
	// tens of thousands of objects, so the tolerance only absorbs background noise.
	assert.InDelta(t, small, large, small*0.1+20,
		"List allocations grew with the size of the applications' status (%.0f with 1 resource, %.0f with 500), so it is probably copying them", small, large)
}

// Without copies, List hands out the informer's own objects, so it must never modify them:
// a modification would corrupt the cache for every other reader.
func TestListDoesNotModifyInformerCache(t *testing.T) {
	newApp := func(name, project, repo string, appLabels map[string]string) *v1alpha1.Application {
		return newTestApp(func(app *v1alpha1.Application) {
			app.Name = name
			app.Labels = appLabels
			app.Annotations = map[string]string{"note": name}
			app.Spec.Project = project
			app.Spec.Source.RepoURL = repo
			app.Status.Resources = []v1alpha1.ResourceStatus{{Kind: "ConfigMap", Name: name}}
			app.Status.History = v1alpha1.RevisionHistories{{ID: 1, Revision: "abc"}}
		})
	}
	// Names out of order, so List has to sort.
	appServer := newTestAppServer(t,
		newApp("zeta", "default", "https://example.com/a.git", map[string]string{"team": "a"}),
		newApp("alpha", "default", "https://example.com/b.git", map[string]string{"team": "b"}),
		newApp("mid", "other", "https://example.com/a.git", map[string]string{"team": "a"}),
	)

	cached, err := appServer.sharedAppLister.List(labels.Everything())
	require.NoError(t, err)
	require.Len(t, cached, 3)
	snapshot := make(map[string]*v1alpha1.Application, len(cached))
	for _, app := range cached {
		snapshot[app.Name] = app.DeepCopy()
	}

	queries := []*application.ApplicationQuery{
		{},
		{AppNamespace: ptr.To(testNamespace)},
		{Selector: ptr.To("team=a")},
		{Projects: []string{"default"}},
		{Repo: ptr.To("https://example.com/a.git")},
		{Name: ptr.To("alpha")},
	}
	for _, q := range queries {
		res, err := appServer.List(t.Context(), q)
		require.NoError(t, err)
		require.NotEmpty(t, res.Items)
	}

	cached, err = appServer.sharedAppLister.List(labels.Everything())
	require.NoError(t, err)
	require.Len(t, cached, 3)
	for _, app := range cached {
		assert.Equal(t, snapshot[app.Name], app, "List modified the informer's copy of %s", app.Name)
	}
}

// With a field selection, List returns applications that hold only the selected fields.
func TestListWithFieldsReturnsOnlySelectedFields(t *testing.T) {
	newApp := func(name string) *v1alpha1.Application {
		return newTestApp(func(app *v1alpha1.Application) {
			app.Name = name
			app.Labels = map[string]string{"team": "a"}
			app.Status.Health = v1alpha1.AppHealthStatus{Status: health.HealthStatusHealthy}
			app.Status.Resources = []v1alpha1.ResourceStatus{{Kind: "ConfigMap", Name: name}}
			app.Status.History = v1alpha1.RevisionHistories{{ID: 1, Revision: "abc"}}
		})
	}
	appServer := newTestAppServer(t, newApp("bcd"), newApp("abc"))

	res, err := appServer.List(t.Context(), &application.ApplicationQuery{Fields: ptr.To("metadata.resourceVersion,items.metadata.name,items.status.health")})
	require.NoError(t, err)
	require.Len(t, res.Items, 2)
	assert.Equal(t, "abc", res.Items[0].Name)
	assert.Equal(t, "bcd", res.Items[1].Name)
	for _, app := range res.Items {
		assert.Equal(t, health.HealthStatusHealthy, app.Status.Health.Status)
		assert.Empty(t, app.Labels)
		assert.Empty(t, app.Status.Resources)
		assert.Empty(t, app.Status.History)
	}

	// Without a selection, List returns whole applications.
	res, err = appServer.List(t.Context(), &application.ApplicationQuery{})
	require.NoError(t, err)
	require.Len(t, res.Items, 2)
	assert.NotEmpty(t, res.Items[0].Status.History)
	assert.NotEmpty(t, res.Items[0].Labels)
}

// With a field selection, Watch sends applications that hold only the selected fields.
func TestWatchWithFieldsSendsOnlySelectedFields(t *testing.T) {
	appServer := newTestAppServer(t, newTestApp(func(app *v1alpha1.Application) {
		app.Name = "app"
		app.Status.Resources = []v1alpha1.ResourceStatus{{Kind: "ConfigMap", Name: "cm"}}
		app.Status.History = v1alpha1.RevisionHistories{{ID: 1, Revision: "abc"}}
	}))

	// The test server's broadcaster replays the application to every subscriber. Without it, the
	// only event is the initial one, whichever of the event and the cancellation Watch sees first.
	appServer.appBroadcaster = broadcasterMock{}

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel immediately so Watch returns after the initial ADDED events.
	cancel()
	ws := &mockApplicationWatchServer{ctx: ctx}
	err := appServer.Watch(&application.ApplicationQuery{Fields: ptr.To("result.type,result.application.metadata.name,result.application.status.resources")}, ws)
	require.NoError(t, err)
	require.Len(t, ws.sent, 1)
	app := ws.sent[0].Application
	assert.Equal(t, "app", app.Name)
	assert.Len(t, app.Status.Resources, 1)
	assert.Empty(t, app.Status.History)
}

// chanWatchServer hands every sent event to the test, so the test can wait for a specific one.
type chanWatchServer struct {
	googlegrpc.ServerStream
	ctx    context.Context
	events chan *v1alpha1.ApplicationWatchEvent
}

func (c *chanWatchServer) Send(event *v1alpha1.ApplicationWatchEvent) error {
	select {
	case c.events <- event:
	case <-c.ctx.Done():
	}
	return nil
}

func (c *chanWatchServer) Context() context.Context {
	return c.ctx
}

// Watch events carry the informer's own objects, so the watch path must not modify them either:
// List serializes the same objects without copying them. This uses the real broadcaster, so the
// event that reaches Watch is the one the informer produced for a real update.
func TestWatchDoesNotModifyInformerCache(t *testing.T) {
	testApp := newTestApp(func(app *v1alpha1.Application) {
		app.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
		app.Status.Resources = []v1alpha1.ResourceStatus{{Group: "apps", Kind: "Deployment", Name: "guestbook", Namespace: "default"}}
	})
	appServer := newTestAppServer(t, testApp)

	broadcaster := broadcast.NewHandler[v1alpha1.Application, v1alpha1.ApplicationWatchEvent](
		func(app *v1alpha1.Application, eventType watch.EventType) *v1alpha1.ApplicationWatchEvent {
			return &v1alpha1.ApplicationWatchEvent{Application: *app, Type: eventType}
		},
		applog.GetAppLogFields,
	)
	_, err := appServer.appInformer.AddEventHandler(broadcaster)
	require.NoError(t, err)
	appServer.appBroadcaster = broadcaster

	// The health of the resources comes from the cached tree, which is what makes Watch fill it in.
	appStateCache := appstate.NewCache(cache.NewCache(cache.NewInMemoryCache(time.Hour)), time.Minute)
	err = appStateCache.SetAppResourcesTree(testApp.InstanceName(appServer.appNamespaceOrDefault(testApp.Namespace)), &v1alpha1.ApplicationTree{
		Nodes: []v1alpha1.ResourceNode{{Group: "apps", Kind: "Deployment", Name: "guestbook", Namespace: "default", Health: &v1alpha1.HealthStatus{Status: health.HealthStatusDegraded}}},
	})
	require.NoError(t, err)
	appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ws := &chanWatchServer{ctx: ctx, events: make(chan *v1alpha1.ApplicationWatchEvent)}
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- appServer.Watch(&application.ApplicationQuery{}, ws)
	}()

	// Update the application through the API until Watch reports a change. Watch subscribes to the
	// broadcaster only after it has sent the existing applications, so an early update can be missed.
	var modified *v1alpha1.ApplicationWatchEvent
	for attempt := 0; modified == nil; attempt++ {
		require.Less(t, attempt, 100, "Watch never reported the update")
		updated := testApp.DeepCopy()
		updated.Annotations = map[string]string{"attempt": strconv.Itoa(attempt)}
		_, err := appServer.appclientset.ArgoprojV1alpha1().Applications(testApp.Namespace).Update(ctx, updated, metav1.UpdateOptions{})
		require.NoError(t, err)
		timeout := time.After(100 * time.Millisecond)
	drain:
		for {
			select {
			case event := <-ws.events:
				if event.Type == watch.Modified {
					modified = event
					break drain
				}
			case <-timeout:
				break drain
			}
		}
	}
	cancel()
	require.NoError(t, <-watchDone)

	// The event has the health from the tree...
	require.Len(t, modified.Application.Status.Resources, 1)
	require.NotNil(t, modified.Application.Status.Resources[0].Health)
	assert.Equal(t, health.HealthStatusDegraded, modified.Application.Status.Resources[0].Health.Status)

	// ...and the informer's object is exactly what the API server has: nothing Watch did reached it.
	stored, err := appServer.appclientset.ArgoprojV1alpha1().Applications(testApp.Namespace).Get(t.Context(), testApp.Name, metav1.GetOptions{})
	require.NoError(t, err)
	cached, err := appServer.sharedAppLister.Applications(testApp.Namespace).Get(testApp.Name)
	require.NoError(t, err)
	assert.Equal(t, stored, cached, "Watch modified the informer's copy of the application")
}

// The terminal handler only reads one application per session, so it gets copies: nothing it does
// with the application can reach the informer's cache.
func TestTerminalHandlerGetsCopiesOfApplications(t *testing.T) {
	testApp := newTestApp()
	appServer := newTestAppServer(t, testApp)

	handler := NewHandler(appServer.sharedAppLister, testNamespace, nil, nil, nil, nil, nil, &TerminalOptions{})

	cached, err := appServer.sharedAppLister.Applications(testApp.Namespace).Get(testApp.Name)
	require.NoError(t, err)
	got, err := handler.appLister.Applications(testApp.Namespace).Get(testApp.Name)
	require.NoError(t, err)
	assert.Equal(t, cached, got)
	assert.NotSame(t, cached, got, "the terminal handler was given the informer's own object")
}

func TestCoupleAppsListApps(t *testing.T) {
	var objects []runtime.Object
	ctx := t.Context()

	var groups []string
	for i := range 50 {
		groups = append(groups, fmt.Sprintf("group-%d", i))
	}
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.MapClaims{"groups": groups})
	for projectId := range 100 {
		projectName := fmt.Sprintf("proj-%d", projectId)
		for appId := range 100 {
			objects = append(objects, newTestApp(func(app *v1alpha1.Application) {
				app.Name = fmt.Sprintf("app-%d-%d", projectId, appId)
				app.Spec.Project = projectName
			}))
		}
	}

	f := func(enf *rbac.Enforcer) {
		policy := `
p, role:test, applications, *, proj-10/*, allow
g, group-45, role:test
p, role:test2, applications, *, proj-15/*, allow
g, group-47, role:test2
p, role:test3, applications, *, proj-20/*, allow
g, group-49, role:test3
`
		_ = enf.SetUserPolicy(policy)
	}
	appServer := newTestAppServerWithEnforcerConfigure(t, f, map[string]string{}, objects...)

	res, err := appServer.List(ctx, &application.ApplicationQuery{})

	require.NoError(t, err)
	var names []string
	for i := range res.Items {
		names = append(names, res.Items[i].Name)
	}
	assert.Len(t, names, 300)
}

func generateTestApp(num int) []*v1alpha1.Application {
	apps := []*v1alpha1.Application{}
	for i := range num {
		apps = append(apps, newTestApp(func(app *v1alpha1.Application) {
			app.Name = fmt.Sprintf("test-app%.6d", i)
		}))
	}

	return apps
}

func BenchmarkListMuchApps(b *testing.B) {
	// 10000 apps
	apps := generateTestApp(10000)
	obj := make([]runtime.Object, len(apps))
	for i, v := range apps {
		obj[i] = v
	}
	appServer := newTestAppServerWithBenchmark(b, obj...)

	for b.Loop() {
		_, err := appServer.List(b.Context(), &application.ApplicationQuery{})
		if err != nil {
			break
		}
	}
}

func BenchmarkListSomeApps(b *testing.B) {
	// 500 apps
	apps := generateTestApp(500)
	obj := make([]runtime.Object, len(apps))
	for i, v := range apps {
		obj[i] = v
	}
	appServer := newTestAppServerWithBenchmark(b, obj...)

	for b.Loop() {
		_, err := appServer.List(b.Context(), &application.ApplicationQuery{})
		if err != nil {
			break
		}
	}
}

func BenchmarkListFewApps(b *testing.B) {
	// 10 apps
	apps := generateTestApp(10)
	obj := make([]runtime.Object, len(apps))
	for i, v := range apps {
		obj[i] = v
	}
	appServer := newTestAppServerWithBenchmark(b, obj...)

	for b.Loop() {
		_, err := appServer.List(b.Context(), &application.ApplicationQuery{})
		if err != nil {
			break
		}
	}
}

func BenchmarkListMuchAppsWithName(b *testing.B) {
	// 10000 apps
	appsMuch := generateTestApp(10000)
	obj := make([]runtime.Object, len(appsMuch))
	for i, v := range appsMuch {
		obj[i] = v
	}
	appServer := newTestAppServerWithBenchmark(b, obj...)

	for b.Loop() {
		app := &application.ApplicationQuery{Name: new("test-app000099")}
		_, err := appServer.List(b.Context(), app)
		if err != nil {
			break
		}
	}
}

func BenchmarkListMuchAppsWithProjects(b *testing.B) {
	// 10000 apps
	appsMuch := generateTestApp(10000)
	appsMuch[999].Spec.Project = "test-project1"
	appsMuch[1999].Spec.Project = "test-project2"
	obj := make([]runtime.Object, len(appsMuch))
	for i, v := range appsMuch {
		obj[i] = v
	}
	appServer := newTestAppServerWithBenchmark(b, obj...)

	for b.Loop() {
		app := &application.ApplicationQuery{Project: []string{"test-project1", "test-project2"}}
		_, err := appServer.List(b.Context(), app)
		if err != nil {
			break
		}
	}
}

func BenchmarkListMuchAppsWithRepo(b *testing.B) {
	// 10000 apps
	appsMuch := generateTestApp(10000)
	appsMuch[999].Spec.Source.RepoURL = "https://some-fake-source"
	obj := make([]runtime.Object, len(appsMuch))
	for i, v := range appsMuch {
		obj[i] = v
	}
	appServer := newTestAppServerWithBenchmark(b, obj...)

	for b.Loop() {
		app := &application.ApplicationQuery{Repo: new("https://some-fake-source")}
		_, err := appServer.List(b.Context(), app)
		if err != nil {
			break
		}
	}
}

func TestCreateApp(t *testing.T) {
	testApp := newTestApp()
	appServer := newTestAppServer(t)
	testApp.Spec.Project = ""
	createReq := application.ApplicationCreateRequest{
		Application: testApp,
	}
	app, err := appServer.Create(t.Context(), &createReq)
	require.NoError(t, err)
	assert.NotNil(t, app)
	assert.NotNil(t, app.Spec)
	assert.Equal(t, "default", app.Spec.Project)
}

func TestCreateAppWithDestName(t *testing.T) {
	appServer := newTestAppServer(t)
	testApp := newTestAppWithDestName()
	createReq := application.ApplicationCreateRequest{
		Application: testApp,
	}
	app, err := appServer.Create(t.Context(), &createReq)
	require.NoError(t, err)
	assert.NotNil(t, app)
}

// TestCreateAppWithOperation tests that an application created with an operation is created with the operation removed.
// Avoids regressions of https://github.com/argoproj/argo-cd/security/advisories/GHSA-g623-jcgg-mhmm
func TestCreateAppWithOperation(t *testing.T) {
	appServer := newTestAppServer(t)
	testApp := newTestAppWithDestName()
	testApp.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{
			Manifests: []string{
				"test",
			},
		},
	}
	createReq := application.ApplicationCreateRequest{
		Application: testApp,
	}
	app, err := appServer.Create(t.Context(), &createReq)
	require.NoError(t, err)
	require.NotNil(t, app)
	assert.Nil(t, app.Operation)
}

func TestCreateAppUpsert(t *testing.T) {
	t.Parallel()
	t.Run("No error when spec equals", func(t *testing.T) {
		t.Parallel()
		appServer := newTestAppServer(t)
		testApp := newTestApp()

		createReq := application.ApplicationCreateRequest{
			Application: testApp,
		}
		// Call Create() instead of adding the object to the tesst server to make sure the app is correctly normalized.
		_, err := appServer.Create(t.Context(), &createReq)
		require.NoError(t, err)

		app, err := appServer.Create(t.Context(), &createReq)
		require.NoError(t, err)
		require.NotNil(t, app)
	})
	t.Run("Error on update without upsert", func(t *testing.T) {
		t.Parallel()
		appServer := newTestAppServer(t)
		testApp := newTestApp()

		// Call Create() instead of adding the object to the tesst server to make sure the app is correctly normalized.
		_, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{
			Application: testApp,
		})
		require.NoError(t, err)

		newApp := newTestApp()
		newApp.Spec.Source.Name = "updated"
		createReq := application.ApplicationCreateRequest{
			Application: newApp,
		}
		_, err = appServer.Create(t.Context(), &createReq)
		require.EqualError(t, err, "rpc error: code = InvalidArgument desc = existing application spec is different, use upsert flag to force update")
	})
	t.Run("Invalid existing app can be updated", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Spec.Destination.Server = "https://invalid-cluster"
		appServer := newTestAppServer(t, testApp)

		newApp := newTestAppWithDestName()
		newApp.TypeMeta = testApp.TypeMeta
		newApp.Spec.Source.Name = "updated"
		createReq := application.ApplicationCreateRequest{
			Application: newApp,
			Upsert:      new(true),
		}
		app, err := appServer.Create(t.Context(), &createReq)
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, "updated", app.Spec.Source.Name)
	})
	t.Run("Can update application project", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)

		newApp := newTestAppWithDestName()
		newApp.TypeMeta = testApp.TypeMeta
		newApp.Spec.Project = "my-proj"
		createReq := application.ApplicationCreateRequest{
			Application: newApp,
			Upsert:      new(true),
		}
		app, err := appServer.Create(t.Context(), &createReq)
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, "my-proj", app.Spec.Project)
	})
	t.Run("Labels and annotations are replaced", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Annotations = map[string]string{"removed": "test-value", "update": "old"}
		testApp.Labels = map[string]string{"removed": "test-value", "update": "old"}
		appServer := newTestAppServer(t, testApp)

		newApp := newTestAppWithDestName()
		newApp.TypeMeta = testApp.TypeMeta
		newApp.Annotations = map[string]string{"update": "new", "added": "new"}
		newApp.Labels = map[string]string{"update": "new", "added": "new"}
		createReq := application.ApplicationCreateRequest{
			Application: newApp,
			Upsert:      new(true),
		}
		app, err := appServer.Create(t.Context(), &createReq)
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, map[string]string{"update": "new", "added": "new"}, app.Annotations)
		assert.Equal(t, map[string]string{"update": "new", "added": "new"}, app.Labels)
	})
	t.Run("All labels and annotations can be removed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Annotations = map[string]string{"removed": "test-value"}
		testApp.Labels = map[string]string{"removed": "test-value"}
		appServer := newTestAppServer(t, testApp)

		newApp := newTestAppWithDestName()
		newApp.TypeMeta = testApp.TypeMeta
		createReq := application.ApplicationCreateRequest{
			Application: newApp,
			Upsert:      new(true),
		}
		app, err := appServer.Create(t.Context(), &createReq)
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Empty(t, app.Annotations)
		assert.Empty(t, app.Labels)
	})
	t.Run("Controller-managed annotations are preserved", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Annotations = map[string]string{
			"removed":                            "test-value",
			"notified.notifications.argoproj.io": `{"abc:on-deployed:[0]:slack:test":1617144615}`,
			v1alpha1.AnnotationKeyRefresh:        string(v1alpha1.RefreshTypeHard),
		}
		appServer := newTestAppServer(t, testApp)

		newApp := newTestAppWithDestName()
		newApp.TypeMeta = testApp.TypeMeta
		newApp.Annotations = map[string]string{"added": "new"}
		createReq := application.ApplicationCreateRequest{
			Application: newApp,
			Upsert:      new(true),
		}
		app, err := appServer.Create(t.Context(), &createReq)
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, map[string]string{
			"added":                              "new",
			"notified.notifications.argoproj.io": `{"abc:on-deployed:[0]:slack:test":1617144615}`,
			v1alpha1.AnnotationKeyRefresh:        string(v1alpha1.RefreshTypeHard),
		}, app.Annotations)
	})
	t.Run("Controller-managed annotations do not make specs differ", func(t *testing.T) {
		t.Parallel()
		appServer := newTestAppServer(t)
		testApp := newTestApp()
		testApp.Annotations = map[string]string{"user": "value"}
		created, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: testApp.DeepCopy()})
		require.NoError(t, err)

		// Simulate the notifications controller recording its state on the application.
		created.Annotations["notified.notifications.argoproj.io"] = "{}"
		_, err = appServer.appclientset.ArgoprojV1alpha1().Applications(created.Namespace).Update(t.Context(), created, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			existing, err := appServer.appLister.Applications(created.Namespace).Get(created.Name)
			require.NoError(c, err)
			assert.Contains(c, existing.Annotations, "notified.notifications.argoproj.io")
		}, 5*time.Second, 10*time.Millisecond)

		// Creating the same app again without upsert must succeed.
		app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: testApp.DeepCopy()})
		require.NoError(t, err)
		assert.Equal(t, "{}", app.Annotations["notified.notifications.argoproj.io"])
	})
}

func TestCreateAppUpsertTrackingMetadata(t *testing.T) {
	t.Parallel()

	const (
		customLabelKey = "example.com/instance"
		trackingID     = "parent:argoproj.io/Application:default/test-app"
	)
	trackingAnnotations := map[string]string{
		common.AnnotationKeyAppInstance: trackingID,
		common.AnnotationInstallationID: "my-installation",
	}
	existingLabels := map[string]string{
		"removed":                  "value",
		common.LabelKeyAppInstance: "parent",
		customLabelKey:             "custom-parent",
	}

	tests := []struct {
		name           string
		config         map[string]string
		requestLabels  map[string]string
		expectedLabels map[string]string
	}{
		{
			name:           "default tracking method replaces the instance label",
			requestLabels:  map[string]string{"added": "new"},
			expectedLabels: map[string]string{"added": "new"},
		},
		{
			name:           "annotation tracking replaces the instance label",
			config:         map[string]string{"application.resourceTrackingMethod": "annotation"},
			requestLabels:  map[string]string{"added": "new"},
			expectedLabels: map[string]string{"added": "new"},
		},
		{
			name:           "label tracking preserves the instance label",
			config:         map[string]string{"application.resourceTrackingMethod": "label"},
			requestLabels:  map[string]string{"added": "new"},
			expectedLabels: map[string]string{"added": "new", common.LabelKeyAppInstance: "parent"},
		},
		{
			name:           "annotation+label tracking preserves the instance label",
			config:         map[string]string{"application.resourceTrackingMethod": "annotation+label"},
			expectedLabels: map[string]string{common.LabelKeyAppInstance: "parent"},
		},
		{
			name: "custom instance label key is preserved instead of the default one",
			config: map[string]string{
				"application.resourceTrackingMethod": "label",
				"application.instanceLabelKey":       customLabelKey,
			},
			requestLabels:  map[string]string{"added": "new"},
			expectedLabels: map[string]string{"added": "new", customLabelKey: "custom-parent"},
		},
		{
			name:           "instance label in the request wins",
			config:         map[string]string{"application.resourceTrackingMethod": "label"},
			requestLabels:  map[string]string{common.LabelKeyAppInstance: "other"},
			expectedLabels: map[string]string{common.LabelKeyAppInstance: "other"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			testApp := newTestApp()
			testApp.Labels = maps.Clone(existingLabels)
			testApp.Annotations = maps.Clone(trackingAnnotations)
			testApp.Annotations["removed"] = "value"
			appServer := newTestAppServerWithEnforcerConfigure(t, func(enf *rbac.Enforcer) {
				_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
				enf.SetDefaultRole("role:admin")
			}, tt.config, testApp)

			newApp := newTestAppWithDestName()
			newApp.Labels = tt.requestLabels
			app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{
				Application: newApp,
				Upsert:      new(true),
			})
			require.NoError(t, err)
			assert.Equal(t, tt.expectedLabels, app.Labels)
			assert.Equal(t, trackingAnnotations, app.Annotations)
		})
	}

	t.Run("tracking metadata does not make specs differ", func(t *testing.T) {
		t.Parallel()
		appServer := newTestAppServerWithEnforcerConfigure(t, func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}, map[string]string{"application.resourceTrackingMethod": "annotation+label"})
		testApp := newTestApp()
		created, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: testApp.DeepCopy()})
		require.NoError(t, err)

		// Simulate the parent Application's sync writing its tracking metadata.
		created.Labels = map[string]string{common.LabelKeyAppInstance: "parent"}
		created.Annotations = maps.Clone(trackingAnnotations)
		_, err = appServer.appclientset.ArgoprojV1alpha1().Applications(created.Namespace).Update(t.Context(), created, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			existing, err := appServer.appLister.Applications(created.Namespace).Get(created.Name)
			require.NoError(c, err)
			assert.Contains(c, existing.Labels, common.LabelKeyAppInstance)
		}, 5*time.Second, 10*time.Millisecond)

		app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: testApp.DeepCopy()})
		require.NoError(t, err)
		assert.Equal(t, "parent", app.Labels[common.LabelKeyAppInstance])
		assert.Equal(t, trackingAnnotations, app.Annotations)
	})
}

// newTestAppServerWithPolicy returns a server on which every user has exactly the given permissions.
func newTestAppServerWithPolicy(t *testing.T, policy string, objects ...runtime.Object) *Server {
	t.Helper()
	return newTestAppServerWithEnforcerConfigure(t, func(enf *rbac.Enforcer) {
		require.NoError(t, enf.SetBuiltinPolicy(policy))
		enf.SetDefaultRole("role:test")
	}, map[string]string{}, objects...)
}

func TestCreateAppExistingRBAC(t *testing.T) {
	t.Parallel()

	const createOnly = "p, role:test, applications, create, default/*, allow\n"
	newStoredApp := func() *v1alpha1.Application {
		storedApp := newTestApp()
		storedApp.Spec = *argo.NormalizeApplicationSpec(&storedApp.Spec)
		storedApp.Labels = map[string]string{"user": "stored"}
		storedApp.Annotations = map[string]string{common.AnnotationKeyAppInstance: "parent:argoproj.io/Application:default/test-app"}
		storedApp.Status.Resources = []v1alpha1.ResourceStatus{{Kind: "Secret", Name: "hidden"}}
		return storedApp
	}
	newRequestedApp := func(label string) *v1alpha1.Application {
		requestedApp := newTestApp()
		requestedApp.Labels = map[string]string{"user": label}
		return requestedApp
	}

	for _, upsert := range []bool{false, true} {
		t.Run(fmt.Sprintf("equal app is not disclosed without get permission, upsert=%t", upsert), func(t *testing.T) {
			t.Parallel()
			appServer := newTestAppServerWithPolicy(t, createOnly, newStoredApp())

			app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: newRequestedApp("stored"), Upsert: &upsert})
			require.NoError(t, err)
			assert.Equal(t, "test-app", app.Name)
			assert.Equal(t, map[string]string{"user": "stored"}, app.Labels)
			assert.Empty(t, app.Annotations)
			assert.Empty(t, app.Status.Resources)
		})
	}

	t.Run("equal app is returned with get permission", func(t *testing.T) {
		t.Parallel()
		storedApp := newStoredApp()
		appServer := newTestAppServerWithPolicy(t, createOnly+"p, role:test, applications, get, default/*, allow\n", storedApp)

		app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: newRequestedApp("stored")})
		require.NoError(t, err)
		assert.Equal(t, storedApp.Annotations, app.Annotations)
		assert.Equal(t, storedApp.Status.Resources, app.Status.Resources)
	})

	t.Run("metadata upsert is denied without update permission", func(t *testing.T) {
		t.Parallel()
		storedApp := newStoredApp()
		appServer := newTestAppServerWithPolicy(t, createOnly, storedApp)

		requestedApp := newRequestedApp("changed")
		requestedApp.Annotations = map[string]string{"added": "new"}
		_, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: requestedApp, Upsert: new(true)})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))

		current, err := appServer.appclientset.ArgoprojV1alpha1().Applications(storedApp.Namespace).Get(t.Context(), storedApp.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, storedApp.Labels, current.Labels)
		assert.Equal(t, storedApp.Annotations, current.Annotations)
	})
}

func TestCreateAppUpsertProjectChangedConcurrently(t *testing.T) {
	t.Parallel()

	const defaultProjOnly = "p, role:test, applications, *, default/*, allow\n"
	tests := []struct {
		name    string
		policy  string
		allowed bool
	}{
		{"denied without update permission in the new project", defaultProjOnly, false},
		{"allowed with update permission in the new project", defaultProjOnly + "p, role:test, applications, update, my-proj/*, allow\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			storedApp := newTestApp()
			appServer := newTestAppServerWithPolicy(t, tt.policy, storedApp)
			fakeAppCs := appServer.appclientset.(*deepCopyAppClientset).GetUnderlyingClientSet().(*apps.Clientset)

			movedApp := storedApp.DeepCopy()
			movedApp.Spec.Project = "my-proj"
			movedApp.ResourceVersion = "2"
			moved := false
			var written []*v1alpha1.Application
			fakeAppCs.PrependReactor("get", "applications", func(kubetesting.Action) (bool, runtime.Object, error) {
				if !moved {
					return false, nil, nil
				}
				return true, movedApp.DeepCopy(), nil
			})
			fakeAppCs.PrependReactor("update", "applications", func(action kubetesting.Action) (bool, runtime.Object, error) {
				if !moved {
					moved = true
					return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "applications"}, storedApp.Name, errors.New("the object has been modified"))
				}
				obj := action.(kubetesting.UpdateAction).GetObject().(*v1alpha1.Application)
				written = append(written, obj)
				res := obj.DeepCopy()
				// An unparsable resourceVersion makes waitSync return quickly instead of waiting for the informer.
				res.ResourceVersion = ""
				return true, res, nil
			})

			requestedApp := newTestApp()
			requestedApp.Labels = map[string]string{"added": "new"}
			_, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{Application: requestedApp, Upsert: new(true)})
			require.True(t, moved, "the first update must have hit the conflict")
			if tt.allowed {
				require.NoError(t, err)
				assert.Len(t, written, 1)
				return
			}
			assert.Equal(t, codes.PermissionDenied, status.Code(err))
			assert.NotContains(t, err.Error(), "my-proj", "the new project must not be disclosed")
			assert.Empty(t, written)
		})
	}
}

func TestControllerManagedLabels_HidesSettingsError(t *testing.T) {
	t.Parallel()
	testApp := newTestApp()
	appServer := newTestAppServer(t, testApp)
	appServer.settingsMgr = settings.NewSettingsManager(t.Context(), fake.NewClientset(), testNamespace)

	_, err := appServer.controllerManagedLabels()
	require.EqualError(t, err, "rpc error: code = Internal desc = unable to load resource tracking settings")

	_, err = appServer.updateApp(t.Context(), testApp.DeepCopy(), testApp.DeepCopy(), true)
	require.EqualError(t, err, "rpc error: code = Internal desc = unable to load resource tracking settings")
}

func TestUpdateApp(t *testing.T) {
	t.Parallel()
	t.Run("Same spec", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		testApp.Spec.Project = ""
		app, err := appServer.Update(t.Context(), &application.ApplicationUpdateRequest{
			Application: testApp,
		})
		require.NoError(t, err)
		assert.Equal(t, "default", app.Spec.Project)
	})
	t.Run("Invalid existing app can be updated", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Spec.Destination.Server = "https://invalid-cluster"
		appServer := newTestAppServer(t, testApp)

		updateApp := newTestAppWithDestName()
		updateApp.TypeMeta = testApp.TypeMeta
		updateApp.Spec.Source.Name = "updated"
		app, err := appServer.Update(t.Context(), &application.ApplicationUpdateRequest{
			Application: updateApp,
		})
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, "updated", app.Spec.Source.Name)
	})
	t.Run("Can update application project from invalid", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		restrictedProj := &v1alpha1.AppProject{
			Name: "restricted-proj", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"not-your-repo"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "not-your-namespace"}},
			},
		}
		testApp.Spec.Project = restrictedProj.Name
		appServer := newTestAppServer(t, testApp, restrictedProj)

		updateApp := newTestAppWithDestName()
		updateApp.TypeMeta = testApp.TypeMeta
		updateApp.Spec.Project = "my-proj"
		app, err := appServer.Update(t.Context(), &application.ApplicationUpdateRequest{
			Application: updateApp,
		})
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, "my-proj", app.Spec.Project)
	})
	t.Run("Cannot update application project to invalid", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		restrictedProj := &v1alpha1.AppProject{
			Name: "restricted-proj", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"not-your-repo"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "not-your-namespace"}},
			},
		}
		appServer := newTestAppServer(t, testApp, restrictedProj)

		updateApp := newTestAppWithDestName()
		updateApp.TypeMeta = testApp.TypeMeta
		updateApp.Spec.Project = restrictedProj.Name
		_, err := appServer.Update(t.Context(), &application.ApplicationUpdateRequest{
			Application: updateApp,
		})
		require.Error(t, err)
		require.ErrorContains(t, err, "application repo https://github.com/argoproj/argocd-example-apps.git is not permitted in project 'restricted-proj'")
		require.ErrorContains(t, err, "application destination server 'fake-cluster' and namespace 'fake-dest-ns' do not match any of the allowed destinations in project 'restricted-proj'")
	})
	t.Run("Cannot update application project to inexisting", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)

		updateApp := newTestAppWithDestName()
		updateApp.TypeMeta = testApp.TypeMeta
		updateApp.Spec.Project = "i-do-not-exist"
		_, err := appServer.Update(t.Context(), &application.ApplicationUpdateRequest{
			Application: updateApp,
		})
		require.Error(t, err)
		require.ErrorContains(t, err, "app is not allowed in project \"i-do-not-exist\", or the project does not exist")
	})
	t.Run("Can update application project with project argument", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)

		updateApp := newTestAppWithDestName()
		updateApp.TypeMeta = testApp.TypeMeta
		updateApp.Spec.Project = "my-proj"
		app, err := appServer.Update(t.Context(), &application.ApplicationUpdateRequest{
			Application: updateApp,
			Project:     new("default"),
		})
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, "my-proj", app.Spec.Project)
	})
	t.Run("Existing label and annotations are replaced", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Annotations = map[string]string{"test": "test-value", "update": "old"}
		testApp.Labels = map[string]string{"test": "test-value", "update": "old"}
		appServer := newTestAppServer(t, testApp)

		updateApp := newTestAppWithDestName()
		updateApp.TypeMeta = testApp.TypeMeta
		updateApp.Annotations = map[string]string{"update": "new"}
		updateApp.Labels = map[string]string{"update": "new"}
		app, err := appServer.Update(t.Context(), &application.ApplicationUpdateRequest{
			Application: updateApp,
		})
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Len(t, app.Annotations, 1)
		assert.Equal(t, "new", app.GetAnnotations()["update"])
		assert.Len(t, app.Labels, 1)
		assert.Equal(t, "new", app.GetLabels()["update"])
	})
}

func TestUpdateAppSpec(t *testing.T) {
	testApp := newTestApp()
	appServer := newTestAppServer(t, testApp)
	testApp.Spec.Project = ""
	spec, err := appServer.UpdateSpec(t.Context(), &application.ApplicationUpdateSpecRequest{
		Name: &testApp.Name,
		Spec: &testApp.Spec,
	})
	require.NoError(t, err)
	assert.Equal(t, "default", spec.Project)
	app, err := appServer.Get(t.Context(), &application.ApplicationQuery{Name: &testApp.Name})
	require.NoError(t, err)
	assert.Equal(t, "default", app.Spec.Project)
}

func TestDeleteApp(t *testing.T) {
	ctx := t.Context()
	appServer := newTestAppServer(t)
	createReq := application.ApplicationCreateRequest{
		Application: newTestApp(),
	}
	app, err := appServer.Create(ctx, &createReq)
	require.NoError(t, err)

	app, err = appServer.Get(ctx, &application.ApplicationQuery{Name: &app.Name})
	require.NoError(t, err)
	assert.NotNil(t, app)

	fakeAppCs := appServer.appclientset.(*deepCopyAppClientset).GetUnderlyingClientSet().(*apps.Clientset)
	// this removes the default */* reactor so we can set our own patch/delete reactor
	fakeAppCs.ReactionChain = nil
	patched := false
	deleted := false
	fakeAppCs.AddReactor("patch", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		patched = true
		return true, nil, nil
	})
	fakeAppCs.AddReactor("delete", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		deleted = true
		return true, nil, nil
	})
	fakeAppCs.AddReactor("get", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, &v1alpha1.Application{Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{}}}, nil
	})
	appServer.appclientset = fakeAppCs

	trueVar := true
	_, err = appServer.Delete(ctx, &application.ApplicationDeleteRequest{Name: &app.Name, Cascade: &trueVar})
	require.NoError(t, err)
	assert.True(t, patched)
	assert.True(t, deleted)

	// now call delete with cascade=false. patch should not be called
	falseVar := false
	patched = false
	deleted = false
	_, err = appServer.Delete(ctx, &application.ApplicationDeleteRequest{Name: &app.Name, Cascade: &falseVar})
	require.NoError(t, err)
	assert.False(t, patched)
	assert.True(t, deleted)

	patched = false
	deleted = false
	revertValues := func() {
		patched = false
		deleted = false
	}

	t.Run("Delete with background propagation policy", func(t *testing.T) {
		policy := backgroundPropagationPolicy
		_, err = appServer.Delete(ctx, &application.ApplicationDeleteRequest{Name: &app.Name, PropagationPolicy: &policy})
		require.NoError(t, err)
		assert.True(t, patched)
		assert.True(t, deleted)
		t.Cleanup(revertValues)
	})

	t.Run("Delete with cascade disabled and background propagation policy", func(t *testing.T) {
		policy := backgroundPropagationPolicy
		_, err = appServer.Delete(ctx, &application.ApplicationDeleteRequest{Name: &app.Name, Cascade: &falseVar, PropagationPolicy: &policy})
		require.EqualError(t, err, "rpc error: code = InvalidArgument desc = cannot set propagation policy when cascading is disabled")
		assert.False(t, patched)
		assert.False(t, deleted)
		t.Cleanup(revertValues)
	})

	t.Run("Delete with invalid propagation policy", func(t *testing.T) {
		invalidPolicy := "invalid"
		_, err = appServer.Delete(ctx, &application.ApplicationDeleteRequest{Name: &app.Name, Cascade: &trueVar, PropagationPolicy: &invalidPolicy})
		require.EqualError(t, err, "rpc error: code = InvalidArgument desc = invalid propagation policy: invalid")
		assert.False(t, patched)
		assert.False(t, deleted)
		t.Cleanup(revertValues)
	})

	t.Run("Delete with foreground propagation policy", func(t *testing.T) {
		policy := foregroundPropagationPolicy
		_, err = appServer.Delete(ctx, &application.ApplicationDeleteRequest{Name: &app.Name, Cascade: &trueVar, PropagationPolicy: &policy})
		require.NoError(t, err)
		assert.True(t, patched)
		assert.True(t, deleted)
		t.Cleanup(revertValues)
	})
}

func TestDeleteAppAlreadyDeleting(t *testing.T) {
	ctx := t.Context()
	appServer := newTestAppServer(t)
	createReq := application.ApplicationCreateRequest{
		Application: newTestApp(),
	}
	app, err := appServer.Create(ctx, &createReq)
	require.NoError(t, err)

	fakeAppCs := appServer.appclientset.(*deepCopyAppClientset).GetUnderlyingClientSet().(*apps.Clientset)
	// Drop the default reactor so we can observe exactly which actions Delete issues.
	fakeAppCs.ReactionChain = nil
	patched := false
	deleted := false
	fakeAppCs.AddReactor("patch", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		patched = true
		return true, nil, nil
	})
	fakeAppCs.AddReactor("delete", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		deleted = true
		return true, nil, nil
	})
	now := metav1.Now()
	fakeAppCs.AddReactor("get", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, &v1alpha1.Application{
			DeletionTimestamp: &now,
			Spec:              v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{}},
		}, nil
	})
	appServer.appclientset = fakeAppCs

	trueVar := true
	_, err = appServer.Delete(ctx, &application.ApplicationDeleteRequest{Name: &app.Name, Cascade: &trueVar})
	require.NoError(t, err)
	assert.False(t, patched, "finalizer patch must not be attempted on an app already being deleted")
	assert.True(t, deleted, "delete call should still be issued so the RPC stays idempotent")
}

func TestDeleteResourcesRBAC(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	testApp := newTestApp()
	appServer := newTestAppServer(t, testApp)
	appServer.enf.SetDefaultRole("")

	argoCM := map[string]string{"server.rbac.disableApplicationFineGrainedRBACInheritance": "false"}
	appServerWithRBACInheritance := newTestAppServerWithEnforcerConfigure(t, func(_ *rbac.Enforcer) {}, argoCM, testApp)
	appServerWithRBACInheritance.enf.SetDefaultRole("")

	req := application.ApplicationResourceDeleteRequest{
		Name:         &testApp.Name,
		AppNamespace: &testApp.Namespace,
		Group:        new("fake.io"),
		Kind:         new("PodTest"),
		Namespace:    new("fake-ns"),
		ResourceName: new("my-pod-test"),
	}

	expectedErrorWhenDeleteAllowed := "rpc error: code = InvalidArgument desc = PodTest fake.io my-pod-test not found as part of application test-app"

	t.Run("delete with application permission", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, delete, default/test-app, allow
`)
		_, err := appServer.DeleteResource(ctx, &req)
		assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
	})

	t.Run("delete with application permission with inheritance", func(t *testing.T) {
		_ = appServerWithRBACInheritance.enf.SetBuiltinPolicy(`
p, test-user, applications, delete, default/test-app, allow
`)
		_, err := appServerWithRBACInheritance.DeleteResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenDeleteAllowed)
	})

	t.Run("delete with application permission but deny subresource", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, delete, default/test-app, allow
p, test-user, applications, delete/*, default/test-app, deny
`)
		_, err := appServer.DeleteResource(ctx, &req)
		assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
	})

	t.Run("delete with application permission but deny subresource with inheritance", func(t *testing.T) {
		_ = appServerWithRBACInheritance.enf.SetBuiltinPolicy(`
p, test-user, applications, delete, default/test-app, allow
p, test-user, applications, delete/*, default/test-app, deny
`)
		_, err := appServerWithRBACInheritance.DeleteResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenDeleteAllowed)
	})

	t.Run("delete with subresource", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, delete/*, default/test-app, allow
`)
		_, err := appServer.DeleteResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenDeleteAllowed)
	})

	t.Run("delete with subresource but deny applications", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, delete, default/test-app, deny
p, test-user, applications, delete/*, default/test-app, allow
`)
		_, err := appServer.DeleteResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenDeleteAllowed)
	})

	t.Run("delete with subresource but deny applications with inheritance", func(t *testing.T) {
		_ = appServerWithRBACInheritance.enf.SetBuiltinPolicy(`
p, test-user, applications, delete, default/test-app, deny
p, test-user, applications, delete/*, default/test-app, allow
`)
		_, err := appServerWithRBACInheritance.DeleteResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenDeleteAllowed)
	})

	t.Run("delete with specific subresource denied", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, delete/*, default/test-app, allow
p, test-user, applications, delete/fake.io/PodTest/*, default/test-app, deny
`)
		_, err := appServer.DeleteResource(ctx, &req)
		assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
	})
}

func TestPatchResourcesRBAC(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	testApp := newTestApp()
	appServer := newTestAppServer(t, testApp)
	appServer.enf.SetDefaultRole("")

	argoCM := map[string]string{"server.rbac.disableApplicationFineGrainedRBACInheritance": "false"}
	appServerWithRBACInheritance := newTestAppServerWithEnforcerConfigure(t, func(_ *rbac.Enforcer) {}, argoCM, testApp)
	appServerWithRBACInheritance.enf.SetDefaultRole("")

	req := application.ApplicationResourcePatchRequest{
		Name:         &testApp.Name,
		AppNamespace: &testApp.Namespace,
		Group:        new("fake.io"),
		Kind:         new("PodTest"),
		Namespace:    new("fake-ns"),
		ResourceName: new("my-pod-test"),
	}

	expectedErrorWhenUpdateAllowed := "rpc error: code = InvalidArgument desc = PodTest fake.io my-pod-test not found as part of application test-app"

	t.Run("patch with application permission", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, update, default/test-app, allow
`)
		_, err := appServer.PatchResource(ctx, &req)
		assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
	})

	t.Run("patch with application permission with inheritance", func(t *testing.T) {
		_ = appServerWithRBACInheritance.enf.SetBuiltinPolicy(`
p, test-user, applications, update, default/test-app, allow
`)
		_, err := appServerWithRBACInheritance.PatchResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenUpdateAllowed)
	})

	t.Run("patch with application permission but deny subresource", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, update, default/test-app, allow
p, test-user, applications, update/*, default/test-app, deny
`)
		_, err := appServer.PatchResource(ctx, &req)
		assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
	})

	t.Run("patch with application permission but deny subresource with inheritance", func(t *testing.T) {
		_ = appServerWithRBACInheritance.enf.SetBuiltinPolicy(`
p, test-user, applications, update, default/test-app, allow
p, test-user, applications, update/*, default/test-app, deny
`)
		_, err := appServerWithRBACInheritance.PatchResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenUpdateAllowed)
	})

	t.Run("patch with subresource", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, update/*, default/test-app, allow
`)
		_, err := appServer.PatchResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenUpdateAllowed)
	})

	t.Run("patch with subresource but deny applications", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, update, default/test-app, deny
p, test-user, applications, update/*, default/test-app, allow
`)
		_, err := appServer.PatchResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenUpdateAllowed)
	})

	t.Run("patch with subresource but deny applications with inheritance", func(t *testing.T) {
		_ = appServerWithRBACInheritance.enf.SetBuiltinPolicy(`
p, test-user, applications, update, default/test-app, deny
p, test-user, applications, update/*, default/test-app, allow
`)
		_, err := appServerWithRBACInheritance.PatchResource(ctx, &req)
		assert.EqualError(t, err, expectedErrorWhenUpdateAllowed)
	})

	t.Run("patch with specific subresource denied", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, test-user, applications, update/*, default/test-app, allow
p, test-user, applications, update/fake.io/PodTest/*, default/test-app, deny
`)
		_, err := appServer.PatchResource(ctx, &req)
		assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
	})
}

func TestSyncRBACOverrideRequired_DiffRevDenied(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})

	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}
	appServer := newTestAppServerWithEnforcerConfigure(t, f,
		map[string]string{"application.sync.requireOverridePrivilegeForRevisionSync": "true"})

	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, deny
    `)

	testApp := newTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("revisionbranch"),
	}
	_, err = appServer.Sync(ctx, syncReq)
	assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String(),
		"should not be able to sync to different revision without override permission")

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{1},
		Revisions:       []string{"revisionbranch1"},
	}
	_, err = appServer.Sync(ctx, syncReq)
	assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String(),
		"should not be able to sync to different revision without override permission, multi-source app")
}

func TestSyncRBACOverrideRequired_SameRevisionAllowed(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})

	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}
	appServer := newTestAppServerWithEnforcerConfigure(t, f,
		map[string]string{"application.sync.requireOverridePrivilegeForRevisionSync": "true"})
	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, deny
    `)

	// create an app and sync to the same revision
	testApp := newTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("HEAD"),
	}
	syncedApp, err := appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to the same revision without override permission")
	assert.NotNil(t, syncedApp)

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{1, 2},
		Revisions:       []string{"appbranch1", "appbranch2"},
	}
	syncedApp, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to the same revision without override permission, multi-source app")
	assert.NotNil(t, syncedApp)
}

func TestSyncRBACOverrideRequired_WithoutRevisionAllowed(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})

	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}
	appServer := newTestAppServerWithEnforcerConfigure(t, f,
		map[string]string{"application.sync.requireOverridePrivilegeForRevisionSync": "true"})

	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, deny
    `)

	testApp := newTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name: &app.Name,
	}
	syncedApp, err := appServer.Sync(ctx, syncReq)
	require.NoError(t, err)
	assert.NotNil(t, syncedApp)
	assert.Equal(t, app.Spec, testApp.Spec)

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name: &app.Name,
	}
	syncedApp, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err)
	assert.NotNil(t, syncedApp)
}

func TestSyncRBACOverrideGranted_DiffRevisionAllowed(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})

	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}
	appServer := newTestAppServerWithEnforcerConfigure(t, f,
		map[string]string{"application.sync.requireOverridePrivilegeForRevisionSync": "true"})

	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, allow
    `)

	testApp := newTestApp()

	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("revisionbranch"),
	}
	syncedApp, err := appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to different revision with override permission")
	assert.NotNil(t, syncedApp)
	assert.Equal(t, "HEAD", syncedApp.Spec.Source.TargetRevision)

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{1, 2},
		Revisions:       []string{"appbranch1", "appbranch2"},
	}
	syncedApp, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to different revision with override permission, multi-source app")
	assert.NotNil(t, syncedApp)
}

func TestSyncMultiSource_PosTooLarge(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)

	_ = appServer.enf.SetBuiltinPolicy(`
    p, test-user, applications, get, default/*, allow
    p, test-user, applications, create, default/*, allow
    p, test-user, applications, sync, default/*, allow
    `)
	// create a new app
	multiSourceApp := newMultiSourceTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	// sync with source position greater than the number of sources
	syncReq := &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{3, 2},
		Revisions:       []string{"appbranch1", "appbranch2"},
	}
	_, err = appServer.Sync(ctx, syncReq)
	require.EqualError(t, err, "source position is out of range",
		"should fail because source position is greater than the number of sources")
}

func TestSyncMultiSource_PosTooSmall(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)

	_ = appServer.enf.SetBuiltinPolicy(`
    p, test-user, applications, get, default/*, allow
    p, test-user, applications, create, default/*, allow
    p, test-user, applications, sync, default/*, allow
    `)
	// create a new app
	multiSourceApp := newMultiSourceTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	// sync with source position less than 1
	// this should fail because source positions are 1-based
	syncReq := &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{0, 2},
		Revisions:       []string{"appbranch1", "appbranch2"},
	}
	_, err = appServer.Sync(ctx, syncReq)
	require.EqualError(t, err, "source position is out of range",
		"should fail because source position is less than 1")
}

func TestSync_UsesSyncPolicyPruneDefault(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
	appServer := newTestAppServer(t)

	testApp := newTestApp()
	testApp.Name = "test-app-sync-prune-default"
	testApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{ManualDefaults: &v1alpha1.SyncPolicyManualDefaults{Prune: new(true)}}
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)

	syncedApp, err := appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name})
	require.NoError(t, err)
	require.NotNil(t, syncedApp.Operation)
	require.NotNil(t, syncedApp.Operation.Sync)
	assert.True(t, syncedApp.Operation.Sync.Prune, "nil sync request prune should use syncPolicy.manualDefaults.prune")

	// Clear in-progress operation so a second sync can be initiated.
	syncedApp.Operation = nil
	syncedApp.Status.OperationState = nil
	_, err = appServer.appclientset.ArgoprojV1alpha1().Applications(syncedApp.Namespace).Update(ctx, syncedApp, metav1.UpdateOptions{})
	require.NoError(t, err)

	explicitFalse := false
	syncedApp, err = appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name, Prune: &explicitFalse})
	require.NoError(t, err)
	require.NotNil(t, syncedApp.Operation)
	require.NotNil(t, syncedApp.Operation.Sync)
	assert.False(t, syncedApp.Operation.Sync.Prune, "explicit prune=false should override syncPolicy.manualDefaults.prune")
}

// TestSync_NoManualDefaults_OmittedPruneIsFalse ensures backwards compatibility:
// apps without syncPolicy.manualDefaults must not prune when the sync request
// omits prune (e.g. `argocd app sync myapp` without --prune).
func TestSync_NoManualDefaults_OmittedPruneIsFalse(t *testing.T) {
	cases := []struct {
		name       string
		syncPolicy *v1alpha1.SyncPolicy
	}{
		{name: "nil syncPolicy", syncPolicy: nil},
		// SyncPolicy without ManualDefaults: GetPrune() is false (legacy); Sync must not prune.
		{name: "syncPolicy without manualDefaults", syncPolicy: &v1alpha1.SyncPolicy{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			//nolint:staticcheck
			ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
			appServer := newTestAppServer(t)

			testApp := newTestApp()
			testApp.Name = "test-app-sync-prune-unset-" + strings.ReplaceAll(tc.name, " ", "-")
			testApp.Spec.SyncPolicy = tc.syncPolicy
			app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
			require.NoError(t, err)
			require.True(t, app.Spec.SyncPolicy == nil || app.Spec.SyncPolicy.ManualDefaults == nil)

			// Request without prune field (nil pointer), same as CLI/API omitting prune.
			syncedApp, err := appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name})
			require.NoError(t, err)
			require.NotNil(t, syncedApp.Operation)
			require.NotNil(t, syncedApp.Operation.Sync)
			assert.False(t, syncedApp.Operation.Sync.Prune, "no manualDefaults + request without prune → Prune == false")
			assert.False(t, syncedApp.Operation.Sync.DryRun, "without manualDefaults, omitted dryRun must keep legacy false")
			assert.Nil(t, syncedApp.Operation.Sync.SyncStrategy, "without manualDefaults, omitted strategy must stay nil")
		})
	}
}

func TestSync_EmptyManualDefaultsAppliesFieldDefaults(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
	appServer := newTestAppServer(t)

	testApp := newTestApp()
	testApp.Name = "test-app-sync-empty-manual-defaults"
	testApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{ManualDefaults: &v1alpha1.SyncPolicyManualDefaults{}}
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)

	syncedApp, err := appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name})
	require.NoError(t, err)
	require.NotNil(t, syncedApp.Operation)
	require.NotNil(t, syncedApp.Operation.Sync)
	assert.True(t, syncedApp.Operation.Sync.Prune, "empty manualDefaults should apply prune default true")
	assert.False(t, syncedApp.Operation.Sync.DryRun, "empty manualDefaults should apply dryRun default false")
	require.NotNil(t, syncedApp.Operation.Sync.SyncStrategy)
	require.NotNil(t, syncedApp.Operation.Sync.SyncStrategy.Hook, "empty manualDefaults should use hook strategy")
	assert.False(t, syncedApp.Operation.Sync.SyncStrategy.Force())
}

func TestSync_UsesSyncPolicyManualDefaults(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
	appServer := newTestAppServer(t)

	testApp := newTestApp()
	testApp.Name = "test-app-sync-manual-defaults"
	testApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{ManualDefaults: &v1alpha1.SyncPolicyManualDefaults{
		Prune:     new(false),
		DryRun:    new(true),
		ApplyOnly: new(true),
		Force:     new(true),
	}}
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)

	syncedApp, err := appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name})
	require.NoError(t, err)
	require.NotNil(t, syncedApp.Operation)
	require.NotNil(t, syncedApp.Operation.Sync)
	assert.False(t, syncedApp.Operation.Sync.Prune)
	assert.True(t, syncedApp.Operation.Sync.DryRun)
	require.NotNil(t, syncedApp.Operation.Sync.SyncStrategy)
	require.NotNil(t, syncedApp.Operation.Sync.SyncStrategy.Apply)
	assert.True(t, syncedApp.Operation.Sync.SyncStrategy.Force())
}

func TestSync_LocalManifestsWithAutomatedUsesManualDefaultsDryRun(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
	appServer := newTestAppServer(t)

	testApp := newTestApp()
	testApp.Name = "test-app-local-manual-defaults-dry-run"
	testApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
		Automated:      &v1alpha1.SyncPolicyAutomated{},
		ManualDefaults: &v1alpha1.SyncPolicyManualDefaults{DryRun: new(true)},
	}
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)

	manifests := []string{`apiVersion: v1
kind: ConfigMap
metadata:
  name: test
  namespace: default
data:
  foo: bar`}

	// Omit DryRun on the request so manualDefaults.dryRun applies; local sync must be allowed.
	syncedApp, err := appServer.Sync(ctx, &application.ApplicationSyncRequest{
		Name:      &app.Name,
		Manifests: manifests,
	})
	require.NoError(t, err)
	require.NotNil(t, syncedApp.Operation)
	require.NotNil(t, syncedApp.Operation.Sync)
	assert.True(t, syncedApp.Operation.Sync.DryRun)

	syncedApp.Operation = nil
	syncedApp.Status.OperationState = nil
	_, err = appServer.appclientset.ArgoprojV1alpha1().Applications(syncedApp.Namespace).Update(ctx, syncedApp, metav1.UpdateOptions{})
	require.NoError(t, err)

	explicitFalse := false
	_, err = appServer.Sync(ctx, &application.ApplicationSyncRequest{
		Name:      &app.Name,
		Manifests: manifests,
		DryRun:    &explicitFalse,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot use local sync when Automatic Sync Policy is enabled unless for dry run")
}

func TestEffectiveSyncRequestDryRun(t *testing.T) {
	t.Parallel()

	appWithDryRun := &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{
			SyncPolicy: &v1alpha1.SyncPolicy{
				ManualDefaults: &v1alpha1.SyncPolicyManualDefaults{DryRun: new(true)},
			},
		},
	}

	t.Run("request value wins when set", func(t *testing.T) {
		t.Parallel()
		assert.False(t, effectiveSyncRequestDryRun(appWithDryRun, &application.ApplicationSyncRequest{DryRun: new(false)}))
		assert.True(t, effectiveSyncRequestDryRun(appWithDryRun, &application.ApplicationSyncRequest{DryRun: new(true)}))
	})

	t.Run("falls back to manualDefaults when request omits dryRun", func(t *testing.T) {
		t.Parallel()
		assert.True(t, effectiveSyncRequestDryRun(appWithDryRun, &application.ApplicationSyncRequest{}))
	})

	t.Run("legacy false without manualDefaults", func(t *testing.T) {
		t.Parallel()
		assert.False(t, effectiveSyncRequestDryRun(&v1alpha1.Application{}, &application.ApplicationSyncRequest{}))
		assert.False(t, effectiveSyncRequestDryRun(nil, nil))
	})
}

func TestSync_SyncWithoutSyncPermissionShouldFail(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)
	_ = appServer.enf.SetBuiltinPolicy(`
		p, test-user, applications, get, default/*, allow
		p, test-user, applications, create, default/*, allow
		p, test-user, applications, sync, default/*, deny`)

	testApp := newTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name: &app.Name,
	}
	_, err = appServer.Sync(ctx, syncReq)
	assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name: &app.Name,
	}
	_, err = appServer.Sync(ctx, syncReq)
	assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
}

func TestSyncRBACSettingsError(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)
	_ = appServer.enf.SetBuiltinPolicy(`
		p, test-user, applications, get, default/*, allow
		p, test-user, applications, create, default/*, allow
		p, test-user, applications, sync, default/*, allow
		p, test-user, applications, override, default/*, deny
	`)

	// create a new app
	testApp := newTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)

	// override settings manager to return error
	brokenclientset := fake.NewClientset(&corev1.Secret{
		Name:      "argocd-secret",
		Namespace: testNamespace,
		Data: map[string][]byte{
			"admin.password":   []byte("test"),
			"server.secretkey": []byte("test"),
		},
	})
	appServer.settingsMgr = settings.NewSettingsManager(ctx, brokenclientset, testNamespace)
	// and sync to different revision
	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("revisionbranch"),
	}

	_, err2 := appServer.Sync(ctx, syncReq)
	require.Error(t, err2)
	require.ErrorContains(t, err2, "error getting setting")
}

func TestSyncRBACOverrideFalse_DiffRevNoOverrideAllowed(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)
	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, deny
    `)

	// create a new app
	testApp := newTestApp()
	app, err := appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	// and sync to different revision
	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("revisionbranch"),
	}

	syncedApp, err := appServer.Sync(ctx, syncReq)
	require.NoError(t, err)
	assert.NotNil(t, syncedApp)
	assert.Equal(t, "HEAD", syncedApp.Spec.Source.TargetRevision)

	// same for multi-source app

	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx,
		&application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{1},
		Revisions:       []string{"revisionbranch1"},
	}
	syncedApp, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err)
	assert.NotNil(t, syncedApp)
	// Sync to different revision must not change app spec
	assert.Equal(t, "appbranch1", syncedApp.Spec.Sources[0].TargetRevision)
	assert.Equal(t, "appbranch2", syncedApp.Spec.Sources[1].TargetRevision)
}

func TestSyncRBACOverrideNotRequired_SameRevisionAllowed(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)
	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, deny`)

	// create a new app
	testApp := newTestApp()
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("HEAD"),
	}

	syncedApp, err := appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to the same revision without override permission")
	assert.NotNil(t, syncedApp)

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx, &application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{1, 2},
		Revisions:       []string{"appbranch1", "appbranch2"},
	}
	syncedApp, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to the same revision without override permission, multi-source app")
	assert.NotNil(t, syncedApp)
}

func TestSyncRBACOverrideNotRequired_EmptyRevisionAllowed(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)
	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, deny
    `)

	// create a new app
	testApp := newTestApp()
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name: &app.Name,
	}

	syncedApp, err := appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync with empty revision without override permission")
	assert.NotNil(t, app)
	assert.Equal(t, "HEAD", syncedApp.Spec.Source.TargetRevision)

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx, &application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name: &app.Name,
	}
	syncedApp, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync with empty revision without override permission, multi-source app")
	assert.NotNil(t, syncedApp)
	assert.Equal(t, "appbranch1", syncedApp.Spec.Sources[0].TargetRevision)
	assert.Equal(t, "appbranch2", syncedApp.Spec.Sources[1].TargetRevision)
}

func TestSyncRBACOverrideNotRequired_DiffRevisionAllowed(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)
	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, allow
    `)
	// create a new app
	testApp := newTestApp()
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)

	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("revisionbranch"),
	}

	syncedApp, err := appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to different revision with override permission")
	assert.NotNil(t, syncedApp)
	// Sync must not change app spec
	assert.Equal(t, "HEAD", syncedApp.Spec.Source.TargetRevision)

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	app, err = appServer.Create(ctx, &application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name: &app.Name,
	}
	syncedApp, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err,
		"should be able to sync to different revision with override permission, multi-source app")
	assert.NotNil(t, syncedApp)
	assert.Equal(t, "appbranch1", syncedApp.Spec.Sources[0].TargetRevision)
	assert.Equal(t, "appbranch2", syncedApp.Spec.Sources[1].TargetRevision)
}

func TestSyncRBACOverrideNotRequired_DiffRevisionWithAutosyncPrevented(t *testing.T) {
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "test-user"})
	appServer := newTestAppServer(t)
	_ = appServer.enf.SetBuiltinPolicy(`
        p, test-user, applications, get, default/*, allow
        p, test-user, applications, create, default/*, allow
        p, test-user, applications, sync, default/*, allow
        p, test-user, applications, override, default/*, allow
    `)

	// create a new app
	testApp := newTestApp()
	testApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
		Automated: &v1alpha1.SyncPolicyAutomated{
			Prune:    new(true),
			SelfHeal: new(true),
		},
	}
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name:     &app.Name,
		Revision: new("revisionbranch"),
	}

	_, err = appServer.Sync(ctx, syncReq)
	require.EqualError(t, err, "rpc error: code = FailedPrecondition desc = Cannot sync to revisionbranch: auto-sync currently set to HEAD",
		"should not be able to sync to different revision with auto-sync enabled")

	// same for multi-source app
	multiSourceApp := newMultiSourceTestApp()
	multiSourceApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
		Automated: &v1alpha1.SyncPolicyAutomated{
			Prune:    new(true),
			SelfHeal: new(true),
		},
	}

	app, err = appServer.Create(ctx, &application.ApplicationCreateRequest{Application: multiSourceApp})
	require.NoError(t, err)
	syncReq = &application.ApplicationSyncRequest{
		Name:            &app.Name,
		SourcePositions: []int64{1},
		Revisions:       []string{"revisionbranch1"},
	}
	_, err = appServer.Sync(ctx, syncReq)
	assert.EqualError(t, err, "rpc error: code = FailedPrecondition desc = Cannot sync source https://github.com/argoproj/argocd-example-apps.git to revisionbranch1: auto-sync currently set to appbranch1",
		"should not be able to sync to different revision with auto-sync enabled, multi-source app")
}

func TestSyncAndTerminate(t *testing.T) {
	ctx := t.Context()
	appServer := newTestAppServer(t)
	testApp := newTestApp()
	testApp.Spec.Source.RepoURL = "https://github.com/argoproj/argo-cd.git"
	createReq := application.ApplicationCreateRequest{
		Application: testApp,
	}
	app, err := appServer.Create(ctx, &createReq)
	require.NoError(t, err)
	app, err = appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name})
	require.NoError(t, err)
	assert.NotNil(t, app)
	assert.NotNil(t, app.Operation)
	assert.Equal(t, testApp.Spec.GetSource(), *app.Operation.Sync.Source)

	events, err := appServer.kubeclientset.CoreV1().Events(appServer.ns).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	event := events.Items[1]

	assert.Regexp(t, ".*initiated sync to HEAD \\([0-9A-Fa-f]{40}\\).*", event.Message)

	// set status.operationState to pretend that an operation has started by controller
	app.Status.OperationState = &v1alpha1.OperationState{
		Operation: *app.Operation,
		Phase:     synccommon.OperationRunning,
		StartedAt: metav1.NewTime(time.Now()),
	}
	_, err = appServer.appclientset.ArgoprojV1alpha1().Applications(appServer.ns).Update(t.Context(), app, metav1.UpdateOptions{})
	require.NoError(t, err)

	resp, err := appServer.TerminateOperation(ctx, &application.OperationTerminateRequest{Name: &app.Name})
	require.NoError(t, err)
	assert.NotNil(t, resp)

	app, err = appServer.Get(ctx, &application.ApplicationQuery{Name: &app.Name})
	require.NoError(t, err)
	assert.NotNil(t, app)
	assert.Equal(t, synccommon.OperationTerminating, app.Status.OperationState.Phase)
}

func TestSyncHelm(t *testing.T) {
	ctx := t.Context()
	appServer := newTestAppServer(t)
	testApp := newTestApp()
	testApp.Spec.Source.RepoURL = "https://argoproj.github.io/argo-helm"
	testApp.Spec.Source.Path = ""
	testApp.Spec.Source.Chart = "argo-cd"
	testApp.Spec.Source.TargetRevision = "0.7.*"

	appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: fakeRepoServerClient(true)}

	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)

	app, err = appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name})
	require.NoError(t, err)
	assert.NotNil(t, app)
	assert.NotNil(t, app.Operation)

	events, err := appServer.kubeclientset.CoreV1().Events(appServer.ns).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, "Unknown user initiated sync to 0.7.* (0.7.2)", events.Items[1].Message)
}

func TestSyncGit(t *testing.T) {
	ctx := t.Context()
	appServer := newTestAppServer(t)
	testApp := newTestApp()
	testApp.Spec.Source.RepoURL = "https://github.com/org/test"
	testApp.Spec.Source.Path = "deploy"
	testApp.Spec.Source.TargetRevision = "0.7.*"
	app, err := appServer.Create(ctx, &application.ApplicationCreateRequest{Application: testApp})
	require.NoError(t, err)
	syncReq := &application.ApplicationSyncRequest{
		Name: &app.Name,
		Manifests: []string{
			`apiVersion: v1
			kind: ServiceAccount
			metadata:
			  name: test
			  namespace: test`,
		},
	}
	app, err = appServer.Sync(ctx, syncReq)
	require.NoError(t, err)
	assert.NotNil(t, app)
	assert.NotNil(t, app.Operation)
	events, err := appServer.kubeclientset.CoreV1().Events(appServer.ns).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, "Unknown user initiated sync locally", events.Items[1].Message)
}

func TestSync_WithRefresh(t *testing.T) {
	ctx := t.Context()
	appServer := newTestAppServer(t)
	testApp := newTestApp()
	testApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
		Retry: &v1alpha1.RetryStrategy{
			Refresh: true,
		},
	}
	testApp.Spec.Source.RepoURL = "https://github.com/argoproj/argo-cd.git"
	createReq := application.ApplicationCreateRequest{
		Application: testApp,
	}
	app, err := appServer.Create(ctx, &createReq)
	require.NoError(t, err)
	app, err = appServer.Sync(ctx, &application.ApplicationSyncRequest{Name: &app.Name})
	require.NoError(t, err)
	assert.NotNil(t, app)
	assert.NotNil(t, app.Operation)
	assert.True(t, app.Operation.Retry.Refresh)
}

func TestGetManifests_WithNoCache(t *testing.T) {
	testApp := newTestApp()
	appServer := newTestAppServer(t, testApp)

	mockRepoServiceClient := mocks.NewRepoServerServiceClient(t)
	mockRepoServiceClient.EXPECT().GenerateManifest(mock.Anything, mock.MatchedBy(func(mr *apiclient.ManifestRequest) bool {
		return mr.NoCache
	})).Return(&apiclient.ManifestResponse{}, nil)

	appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: mockRepoServiceClient}

	_, err := appServer.GetManifests(t.Context(), &application.ApplicationManifestQuery{
		Name:    &testApp.Name,
		NoCache: new(true),
	})
	require.NoError(t, err)
}

func TestGetManifests_SourceHydrator(t *testing.T) {
	testApp := newTestApp()
	testApp.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
		DrySource: v1alpha1.DrySource{
			RepoURL:        "https://github.com/org/dry-repo",
			Path:           "manifests/dry",
			TargetRevision: "main",
		},
		SyncSource: v1alpha1.SyncSource{
			Path: "manifests/sync",
		},
	}

	appServer := newTestAppServer(t, testApp)

	mockRepoServiceClient := mocks.RepoServerServiceClient{}

	mockRepoServiceClient.On("GenerateManifest", mock.Anything, mock.MatchedBy(func(mr *apiclient.ManifestRequest) bool {
		return mr.Repo.Repo == "https://github.com/org/dry-repo" &&
			mr.ApplicationSource.Path == "manifests/dry" &&
			mr.Revision == "some-revision"
	})).Return(&apiclient.ManifestResponse{}, nil)

	appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: &mockRepoServiceClient}

	_, err := appServer.GetManifests(t.Context(), &application.ApplicationManifestQuery{
		Name:     &testApp.Name,
		Revision: new("some-revision"),
	})
	require.NoError(t, err)
	mockRepoServiceClient.AssertExpectations(t)
}

func TestRevisionMetadata_SourceHydratorDrySource(t *testing.T) {
	testApp := newTestApp()
	testApp.Spec.Source = nil
	testApp.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
		DrySource: v1alpha1.DrySource{
			RepoURL:        "https://github.com/org/dry-repo",
			Path:           "manifests/dry",
			TargetRevision: "main",
		},
		SyncSource: v1alpha1.SyncSource{
			RepoURL:      "https://github.com/org/sync-repo",
			TargetBranch: "env/prod",
			Path:         "manifests/sync",
		},
	}
	testApp.Status.History = []v1alpha1.RevisionHistory{{
		ID:       1,
		Source:   testApp.Spec.SourceHydrator.GetSyncSource(),
		Revision: "sync-sha",
	}}

	for _, versionId := range []*int32{nil, new(int32(1))} {
		appServer := newTestAppServer(t, testApp)
		mockRepoServiceClient := mocks.RepoServerServiceClient{}
		mockRepoServiceClient.On("GetRevisionMetadata", mock.Anything, mock.MatchedBy(func(req *apiclient.RepoServerRevisionMetadataRequest) bool {
			return req.Repo.Repo == "https://github.com/org/dry-repo" && req.Revision == "dry-sha"
		})).Return(&v1alpha1.RevisionMetadata{}, nil)
		appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: &mockRepoServiceClient}

		_, err := appServer.RevisionMetadata(t.Context(), &application.RevisionMetadataQuery{
			Name:        &testApp.Name,
			Revision:    new("dry-sha"),
			SourceIndex: new(int32(-1)),
			VersionId:   versionId,
		})
		require.NoError(t, err)
		mockRepoServiceClient.AssertExpectations(t)
	}
}

func TestRevisionMetadata_NegativeSourceIndexWithoutHydrator(t *testing.T) {
	testApp := newTestApp()
	appServer := newTestAppServer(t, testApp)

	_, err := appServer.RevisionMetadata(t.Context(), &application.RevisionMetadataQuery{
		Name:        &testApp.Name,
		Revision:    new("HEAD"),
		SourceIndex: new(int32(-1)),
	})
	require.ErrorContains(t, err, "source index -1 is only valid for applications using the source hydrator")
}

func TestGetManifestsWithFiles_SendsInstallationID(t *testing.T) {
	const installationID = "test-installation-id"
	testApp := newTestApp()
	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}
	appServer := newTestAppServerWithEnforcerConfigure(t, f, map[string]string{"installationID": installationID}, testApp)

	var sentRequest *apiclient.ManifestRequest
	mockWithFilesClient := mocks.NewRepoServerService_GenerateManifestWithFilesClient(t)
	mockWithFilesClient.EXPECT().Send(mock.Anything).Run(func(part *apiclient.ManifestRequestWithFiles) {
		if req := part.GetRequest(); req != nil {
			sentRequest = req
		}
	}).Return(nil)
	mockWithFilesClient.EXPECT().CloseAndRecv().Return(&apiclient.ManifestResponse{}, nil)

	mockRepoServiceClient := mocks.NewRepoServerServiceClient(t)
	mockRepoServiceClient.EXPECT().GenerateManifestWithFiles(mock.Anything).Return(mockWithFilesClient, nil)
	appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: mockRepoServiceClient}

	err := appServer.GetManifestsWithFiles(&TestServerStream{ctx: t.Context(), appName: testApp.Name})
	require.NoError(t, err)
	require.NotNil(t, sentRequest, "the manifest request must be sent to the repo server")
	assert.Equal(t, installationID, sentRequest.InstallationID)
}

func TestRollbackApp(t *testing.T) {
	testApp := newTestApp()
	testApp.Status.History = []v1alpha1.RevisionHistory{{
		ID:        1,
		Revision:  "abc",
		Revisions: []string{"abc"},
		Source:    *testApp.Spec.Source.DeepCopy(),
		Sources:   []v1alpha1.ApplicationSource{*testApp.Spec.Source.DeepCopy()},
	}}
	appServer := newTestAppServer(t, testApp)

	updatedApp, err := appServer.Rollback(t.Context(), &application.ApplicationRollbackRequest{
		Name: &testApp.Name,
		Id:   new(int64(1)),
	})

	require.NoError(t, err)

	assert.NotNil(t, updatedApp.Operation)
	assert.NotNil(t, updatedApp.Operation.Sync)
	assert.NotNil(t, updatedApp.Operation.Sync.Source)
	assert.Equal(t, testApp.Status.History[0].Source, *updatedApp.Operation.Sync.Source)
	assert.Equal(t, testApp.Status.History[0].Sources, updatedApp.Operation.Sync.Sources)
	assert.Equal(t, testApp.Status.History[0].Revision, updatedApp.Operation.Sync.Revision)
	assert.Equal(t, testApp.Status.History[0].Revisions, updatedApp.Operation.Sync.Revisions)
}

func TestRollbackApp_WithRefresh(t *testing.T) {
	testApp := newTestApp()
	testApp.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
		Retry: &v1alpha1.RetryStrategy{
			Refresh: true,
		},
	}

	testApp.Status.History = []v1alpha1.RevisionHistory{{
		ID:       1,
		Revision: "abc",
		Source:   *testApp.Spec.Source.DeepCopy(),
	}}
	appServer := newTestAppServer(t, testApp)

	updatedApp, err := appServer.Rollback(t.Context(), &application.ApplicationRollbackRequest{
		Name: &testApp.Name,
		Id:   new(int64(1)),
	})

	require.NoError(t, err)

	assert.NotNil(t, updatedApp.Operation)
	assert.NotNil(t, updatedApp.Operation.Retry)
	assert.False(t, updatedApp.Operation.Retry.Refresh, "refresh should never be set on rollback")
}

func TestRollbackApp_RollbackAwareAutoSync(t *testing.T) {
	const deployedRevision = "bad"
	const targetRevision = "abc"
	const newerRevision = "def"
	newAppWithHistory := func() *v1alpha1.Application {
		app := newTestApp()
		app.Spec.SyncPolicy = &v1alpha1.SyncPolicy{Automated: &v1alpha1.SyncPolicyAutomated{}}
		app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revision: deployedRevision}
		app.Status.History = []v1alpha1.RevisionHistory{
			{ID: 1, Revision: targetRevision, Source: *app.Spec.Source.DeepCopy()},
			{ID: 2, Revision: deployedRevision, Source: *app.Spec.Source.DeepCopy()},
		}
		return app
	}
	newMultiSourceAppWithHistory := func() *v1alpha1.Application {
		app := newMultiSourceTestApp()
		app.Spec.SyncPolicy = &v1alpha1.SyncPolicy{Automated: &v1alpha1.SyncPolicyAutomated{}}
		app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revisions: []string{"bad1", "bad2"}}
		app.Status.History = []v1alpha1.RevisionHistory{
			{ID: 1, Revisions: []string{"good1", "good2"}, Sources: app.Spec.Sources.DeepCopy()},
			{ID: 2, Revisions: []string{"bad1", "bad2"}, Sources: app.Spec.Sources.DeepCopy()},
		}
		return app
	}
	newServer := func(t *testing.T, app *v1alpha1.Application, globalEnabled bool) *Server {
		t.Helper()
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}
		config := map[string]string{}
		if globalEnabled {
			config["application.rollbackAwareAutoSyncEnabled"] = "true"
		}
		return newTestAppServerWithEnforcerConfigure(t, f, config, app)
	}
	newServerWithRawSetting := func(t *testing.T, app *v1alpha1.Application, value string) *Server {
		t.Helper()
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}
		config := map[string]string{"application.rollbackAwareAutoSyncEnabled": value}
		return newTestAppServerWithEnforcerConfigure(t, f, config, app)
	}
	rollbackTo := func(t *testing.T, s *Server, app *v1alpha1.Application, id int64) (*v1alpha1.Application, error) {
		t.Helper()
		return s.Rollback(t.Context(), &application.ApplicationRollbackRequest{Name: &app.Name, Id: &id})
	}
	rollback := func(t *testing.T, s *Server, app *v1alpha1.Application) (*v1alpha1.Application, error) {
		t.Helper()
		return rollbackTo(t, s, app, 1)
	}

	t.Run("rejected when auto-sync is enabled and the feature is off", func(t *testing.T) {
		app := newAppWithHistory()
		_, err := rollback(t, newServer(t, app, false), app)
		require.Error(t, err)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Contains(t, err.Error(), "rollback cannot be initiated when auto-sync is enabled")
	})

	t.Run("allowed by the instance-wide setting and records the deployed revision", func(t *testing.T) {
		app := newAppWithHistory()
		updated, err := rollback(t, newServer(t, app, true), app)
		require.NoError(t, err)
		require.NotNil(t, updated.Operation)
		assert.Equal(t, targetRevision, updated.Operation.Sync.Revision)
		assert.Equal(t, deployedRevision, updated.Operation.Sync.RolledBackFromRevision)
		assert.Empty(t, updated.Operation.Sync.RolledBackFromRevisions)
	})

	t.Run("allowed by the per-application setting", func(t *testing.T) {
		app := newAppWithHistory()
		app.Spec.SyncPolicy.Automated.RollbackAware = new(true)
		updated, err := rollback(t, newServer(t, app, false), app)
		require.NoError(t, err)
		assert.Equal(t, deployedRevision, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("per-application opt-out overrides the instance-wide setting", func(t *testing.T) {
		app := newAppWithHistory()
		app.Spec.SyncPolicy.Automated.RollbackAware = new(false)
		_, err := rollback(t, newServer(t, app, true), app)
		require.Error(t, err)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	})

	t.Run("a malformed instance-wide setting does not block an application without auto-sync", func(t *testing.T) {
		app := newAppWithHistory()
		app.Spec.SyncPolicy.Automated = nil
		updated, err := rollback(t, newServerWithRawSetting(t, app, "not-a-bool"), app)
		require.NoError(t, err)
		assert.Equal(t, targetRevision, updated.Operation.Sync.Revision)
	})

	t.Run("a malformed instance-wide setting honours an explicit per-application opt-in", func(t *testing.T) {
		app := newAppWithHistory()
		app.Spec.SyncPolicy.Automated.RollbackAware = new(true)
		updated, err := rollback(t, newServerWithRawSetting(t, app, "not-a-bool"), app)
		require.NoError(t, err)
		assert.Equal(t, deployedRevision, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("a malformed instance-wide setting rejects an explicit per-application opt-out as before", func(t *testing.T) {
		app := newAppWithHistory()
		app.Spec.SyncPolicy.Automated.RollbackAware = new(false)
		_, err := rollback(t, newServerWithRawSetting(t, app, "not-a-bool"), app)
		require.Error(t, err)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Contains(t, err.Error(), "rollback cannot be initiated when auto-sync is enabled")
	})

	t.Run("a malformed instance-wide setting fails closed when nothing is explicit", func(t *testing.T) {
		app := newAppWithHistory()
		_, err := rollback(t, newServerWithRawSetting(t, app, "not-a-bool"), app)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "application.rollbackAwareAutoSyncEnabled")
	})

	t.Run("records the deployed revision, not a newer one that was never deployed", func(t *testing.T) {
		app := newAppWithHistory()
		app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: newerRevision}
		updated, err := rollback(t, newServer(t, app, true), app)
		require.NoError(t, err)
		assert.Equal(t, deployedRevision, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("records the deployed revision even when the comparison reported no revision", func(t *testing.T) {
		app := newAppWithHistory()
		app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeUnknown}
		updated, err := rollback(t, newServer(t, app, true), app)
		require.NoError(t, err)
		assert.Equal(t, deployedRevision, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("records nothing when rolling back to the currently deployed revision", func(t *testing.T) {
		app := newAppWithHistory()
		updated, err := rollbackTo(t, newServer(t, app, true), app, 2)
		require.NoError(t, err)
		assert.Empty(t, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("records nothing when the feature is off and auto-sync is disabled", func(t *testing.T) {
		app := newAppWithHistory()
		app.Spec.SyncPolicy = nil
		updated, err := rollback(t, newServer(t, app, false), app)
		require.NoError(t, err)
		assert.Empty(t, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("records the revision even when auto-sync is currently disabled", func(t *testing.T) {
		// Re-enabling auto-sync later must not re-deploy the rolled-back revision.
		app := newAppWithHistory()
		app.Spec.SyncPolicy.Automated.Enabled = new(false)
		updated, err := rollback(t, newServer(t, app, true), app)
		require.NoError(t, err)
		assert.Equal(t, deployedRevision, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("multi-source records the deployed revisions", func(t *testing.T) {
		app := newMultiSourceAppWithHistory()
		updated, err := rollback(t, newServer(t, app, true), app)
		require.NoError(t, err)
		assert.Empty(t, updated.Operation.Sync.RolledBackFromRevision)
		assert.Equal(t, []string{"bad1", "bad2"}, updated.Operation.Sync.RolledBackFromRevisions)
	})

	t.Run("multi-source records the deployed revisions, not newer ones", func(t *testing.T) {
		app := newMultiSourceAppWithHistory()
		app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{"new1", "new2"}}
		updated, err := rollback(t, newServer(t, app, true), app)
		require.NoError(t, err)
		assert.Equal(t, []string{"bad1", "bad2"}, updated.Operation.Sync.RolledBackFromRevisions)
	})

	t.Run("multi-source records nothing when rolling back to the deployed revisions", func(t *testing.T) {
		app := newMultiSourceAppWithHistory()
		updated, err := rollbackTo(t, newServer(t, app, true), app, 2)
		require.NoError(t, err)
		assert.Empty(t, updated.Operation.Sync.RolledBackFromRevisions)
	})

	t.Run("a repeat rollback to the deployed revision keeps the existing record", func(t *testing.T) {
		app := newAppWithHistory()
		app.Status.History = append(app.Status.History, v1alpha1.RevisionHistory{ID: 3, Revision: targetRevision, Source: *app.Spec.Source.DeepCopy()})
		app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: deployedRevision}
		app.Status.RolledBackRevision = deployedRevision

		updated, err := rollbackTo(t, newServer(t, app, true), app, 3)
		require.NoError(t, err)
		assert.Equal(t, deployedRevision, updated.Operation.Sync.RolledBackFromRevision)
	})

	t.Run("multi-source repeat rollback to the deployed revisions keeps the existing record", func(t *testing.T) {
		app := newMultiSourceAppWithHistory()
		app.Status.History = append(app.Status.History, v1alpha1.RevisionHistory{ID: 3, Revisions: []string{"good1", "good2"}, Sources: app.Spec.Sources.DeepCopy()})
		app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revisions: []string{"bad1", "bad2"}}
		app.Status.RolledBackRevisions = []string{"bad1", "bad2"}

		updated, err := rollbackTo(t, newServer(t, app, true), app, 3)
		require.NoError(t, err)
		assert.Empty(t, updated.Operation.Sync.RolledBackFromRevision)
		assert.Equal(t, []string{"bad1", "bad2"}, updated.Operation.Sync.RolledBackFromRevisions)
	})
}

func TestUpdateAppProject(t *testing.T) {
	testApp := newTestApp()
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
	appServer := newTestAppServer(t, testApp)
	appServer.enf.SetDefaultRole("")

	t.Run("update without changing project", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`p, admin, applications, update, default/test-app, allow`)
		_, err := appServer.Update(ctx, &application.ApplicationUpdateRequest{Application: testApp})
		require.NoError(t, err)
	})

	t.Run("cannot update to another project", func(t *testing.T) {
		testApp.Spec.Project = "my-proj"
		_, err := appServer.Update(ctx, &application.ApplicationUpdateRequest{Application: testApp})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	t.Run("cannot change projects without create privileges", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, admin, applications, update, default/test-app, allow
p, admin, applications, update, my-proj/test-app, allow
`)
		_, err := appServer.Update(ctx, &application.ApplicationUpdateRequest{Application: testApp})
		statusErr := grpc.UnwrapGRPCStatus(err)
		assert.NotNil(t, statusErr)
		assert.Equal(t, codes.PermissionDenied, statusErr.Code())
	})

	t.Run("cannot change projects without update privileges in new project", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, admin, applications, update, default/test-app, allow
p, admin, applications, create, my-proj/test-app, allow
`)
		_, err := appServer.Update(ctx, &application.ApplicationUpdateRequest{Application: testApp})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	t.Run("cannot change projects without update privileges in old project", func(t *testing.T) {
		_ = appServer.enf.SetBuiltinPolicy(`
p, admin, applications, create, my-proj/test-app, allow
p, admin, applications, update, my-proj/test-app, allow
`)
		_, err := appServer.Update(ctx, &application.ApplicationUpdateRequest{Application: testApp})
		statusErr := grpc.UnwrapGRPCStatus(err)
		assert.NotNil(t, statusErr)
		assert.Equal(t, codes.PermissionDenied, statusErr.Code())
	})

	t.Run("can update project with proper permissions", func(t *testing.T) {
		// Verify can update project with proper permissions
		_ = appServer.enf.SetBuiltinPolicy(`
p, admin, applications, update, default/test-app, allow
p, admin, applications, create, my-proj/test-app, allow
p, admin, applications, update, my-proj/test-app, allow
`)
		updatedApp, err := appServer.Update(ctx, &application.ApplicationUpdateRequest{Application: testApp})
		require.NoError(t, err)
		assert.Equal(t, "my-proj", updatedApp.Spec.Project)
	})
}

func TestAppJsonPatch(t *testing.T) {
	testApp := newTestAppWithAnnotations()
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
	appServer := newTestAppServer(t, testApp)
	appServer.enf.SetDefaultRole("")

	app, err := appServer.Patch(ctx, &application.ApplicationPatchRequest{Name: &testApp.Name, Patch: new("garbage")})
	require.Error(t, err)
	assert.Nil(t, app)

	app, err = appServer.Patch(ctx, &application.ApplicationPatchRequest{Name: &testApp.Name, Patch: new("[]")})
	require.NoError(t, err)
	assert.NotNil(t, app)

	app, err = appServer.Patch(ctx, &application.ApplicationPatchRequest{Name: &testApp.Name, Patch: new(`[{"op": "replace", "path": "/spec/source/path", "value": "foo"}]`)})
	require.NoError(t, err)
	assert.Equal(t, "foo", app.Spec.Source.Path)

	app, err = appServer.Patch(ctx, &application.ApplicationPatchRequest{Name: &testApp.Name, Patch: new(`[{"op": "remove", "path": "/metadata/annotations/test.annotation"}]`)})
	require.NoError(t, err)
	assert.NotContains(t, app.Annotations, "test.annotation")
}

func TestAppMergePatch(t *testing.T) {
	testApp := newTestApp()
	ctx := t.Context()
	//nolint:staticcheck
	ctx = context.WithValue(ctx, "claims", &jwt.RegisteredClaims{Subject: "admin"})
	appServer := newTestAppServer(t, testApp)
	appServer.enf.SetDefaultRole("")

	app, err := appServer.Patch(ctx, &application.ApplicationPatchRequest{
		Name: &testApp.Name, Patch: new(`{"spec": { "source": { "path": "foo" } }}`), PatchType: new("merge"),
	})
	require.NoError(t, err)
	assert.Equal(t, "foo", app.Spec.Source.Path)
}

func TestServer_GetApplicationSyncWindowsState(t *testing.T) {
	t.Run("Active", func(t *testing.T) {
		testApp := newTestApp()
		testApp.Spec.Project = "proj-maint"
		appServer := newTestAppServer(t, testApp)

		active, err := appServer.GetApplicationSyncWindows(t.Context(), &application.ApplicationSyncWindowsQuery{Name: &testApp.Name})
		require.NoError(t, err)
		assert.Len(t, active.ActiveWindows, 1)
	})
	t.Run("WindowFields", func(t *testing.T) {
		testApp := newTestApp()
		testApp.Spec.Project = "proj-tz"
		proj := &v1alpha1.AppProject{
			Name: "proj-tz", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SyncWindows: v1alpha1.SyncWindows{
					{Kind: "allow", Schedule: "* * * * *", Duration: "1h", Applications: []string{"*"}, TimeZone: "Asia/Seoul", SyncOverrun: true, Description: "daily maintenance"},
					{Kind: "deny", Schedule: "* * * * *", Duration: "1h", Applications: []string{"*"}},
				},
			},
		}
		appServer := newTestAppServer(t, testApp, proj)

		windows, err := appServer.GetApplicationSyncWindows(t.Context(), &application.ApplicationSyncWindowsQuery{Name: &testApp.Name})
		require.NoError(t, err)

		for name, list := range map[string][]*application.ApplicationSyncWindow{
			"assignedWindows": windows.AssignedWindows,
			"activeWindows":   windows.ActiveWindows,
		} {
			t.Run(name, func(t *testing.T) {
				require.Len(t, list, 2)

				zoned := list[0]
				assert.Equal(t, "Asia/Seoul", zoned.GetTimeZone())
				assert.True(t, zoned.GetSyncOverrun())
				assert.Equal(t, "daily maintenance", zoned.GetDescription())

				unzoned := list[1]
				require.NotNil(t, unzoned.TimeZone, "an unset time zone must be sent as an empty string, not omitted")
				assert.Empty(t, unzoned.GetTimeZone())
				require.NotNil(t, unzoned.SyncOverrun)
				assert.False(t, unzoned.GetSyncOverrun())
			})
		}
	})
	t.Run("Inactive", func(t *testing.T) {
		testApp := newTestApp()
		testApp.Spec.Project = "default"
		appServer := newTestAppServer(t, testApp)

		active, err := appServer.GetApplicationSyncWindows(t.Context(), &application.ApplicationSyncWindowsQuery{Name: &testApp.Name})
		require.NoError(t, err)
		assert.Empty(t, active.ActiveWindows)
	})
	t.Run("ProjectDoesNotExist", func(t *testing.T) {
		testApp := newTestApp()
		testApp.Spec.Project = "none"
		appServer := newTestAppServer(t, testApp)

		active, err := appServer.GetApplicationSyncWindows(t.Context(), &application.ApplicationSyncWindowsQuery{Name: &testApp.Name})
		require.ErrorContains(t, err, "not exist")
		assert.Nil(t, active)
	})
}

func TestGetCachedAppState(t *testing.T) {
	testApp := newTestApp()
	testApp.ResourceVersion = "1"
	testApp.Spec.Project = "test-proj"
	testProj := &v1alpha1.AppProject{
		Name:      "test-proj",
		Namespace: testNamespace,
	}
	appServer := newTestAppServer(t, testApp, testProj)
	fakeClientSet := appServer.appclientset.(*deepCopyAppClientset).GetUnderlyingClientSet().(*apps.Clientset)
	fakeClientSet.AddReactor("get", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, &v1alpha1.Application{Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{}}}, nil
	})
	t.Run("NoError", func(t *testing.T) {
		err := appServer.getCachedAppState(t.Context(), testApp, func() error {
			return nil
		})
		require.NoError(t, err)
	})
	t.Run("CacheMissErrorTriggersRefresh", func(t *testing.T) {
		retryCount := 0
		patched := false
		watcher := watch.NewFakeWithChanSize(1, true)

		// Configure fakeClientSet within lock, before requesting cached app state, to avoid data race
		fakeClientSet.Lock()
		fakeClientSet.ReactionChain = nil
		fakeClientSet.WatchReactionChain = nil
		fakeClientSet.AddReactor("patch", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			patched = true
			updated := testApp.DeepCopy()
			updated.ResourceVersion = "2"
			appServer.appBroadcaster.OnUpdate(testApp, updated)
			return true, testApp, nil
		})
		fakeClientSet.AddReactor("get", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
			return true, &v1alpha1.Application{Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{}}}, nil
		})
		fakeClientSet.Unlock()
		fakeClientSet.AddWatchReactor("applications", func(_ kubetesting.Action) (handled bool, ret watch.Interface, err error) {
			return true, watcher, nil
		})

		err := appServer.getCachedAppState(t.Context(), testApp, func() error {
			res := cache.ErrCacheMiss
			if retryCount == 1 {
				res = nil
			}
			retryCount++
			return res
		})
		require.NoError(t, err)
		assert.Equal(t, 2, retryCount)
		assert.True(t, patched)
	})

	t.Run("NonCacheErrorDoesNotTriggerRefresh", func(t *testing.T) {
		randomError := errors.New("random error")
		err := appServer.getCachedAppState(t.Context(), testApp, func() error {
			return randomError
		})
		assert.Equal(t, randomError, err)
	})
}

func TestSplitStatusPatch(t *testing.T) {
	specPatch := `{"spec":{"aaa":"bbb"}}`
	statusPatch := `{"status":{"ccc":"ddd"}}`
	{
		nonStatus, status, err := splitStatusPatch([]byte(specPatch))
		require.NoError(t, err)
		assert.Equal(t, specPatch, string(nonStatus))
		assert.Nil(t, status)
	}
	{
		nonStatus, status, err := splitStatusPatch([]byte(statusPatch))
		require.NoError(t, err)
		assert.Nil(t, nonStatus)
		assert.Equal(t, statusPatch, string(status))
	}
	{
		bothPatch := `{"spec":{"aaa":"bbb"},"status":{"ccc":"ddd"}}`
		nonStatus, status, err := splitStatusPatch([]byte(bothPatch))
		require.NoError(t, err)
		assert.Equal(t, specPatch, string(nonStatus))
		assert.Equal(t, statusPatch, string(status))
	}
	{
		otherFields := `{"operation":{"eee":"fff"},"spec":{"aaa":"bbb"},"status":{"ccc":"ddd"}}`
		nonStatus, status, err := splitStatusPatch([]byte(otherFields))
		require.NoError(t, err)
		assert.JSONEq(t, `{"operation":{"eee":"fff"},"spec":{"aaa":"bbb"}}`, string(nonStatus))
		assert.Equal(t, statusPatch, string(status))
	}
}

func TestLogsGetSelectedPod(t *testing.T) {
	deployment := v1alpha1.ResourceRef{Group: "", Version: "v1", Kind: "Deployment", Name: "deployment", UID: "1"}
	rs := v1alpha1.ResourceRef{Group: "", Version: "v1", Kind: "ReplicaSet", Name: "rs", UID: "2"}
	podRS := v1alpha1.ResourceRef{Group: "", Version: "v1", Kind: "Pod", Name: "podrs", UID: "3"}
	pod := v1alpha1.ResourceRef{Group: "", Version: "v1", Kind: "Pod", Name: "pod", UID: "4"}
	treeNodes := []v1alpha1.ResourceNode{
		{ResourceRef: deployment, ParentRefs: nil},
		{ResourceRef: rs, ParentRefs: []v1alpha1.ResourceRef{deployment}},
		{ResourceRef: podRS, ParentRefs: []v1alpha1.ResourceRef{rs}},
		{ResourceRef: pod, ParentRefs: nil},
	}
	appName := "appName"

	t.Run("GetAllPods", func(t *testing.T) {
		podQuery := application.ApplicationPodLogsQuery{
			Name: &appName,
		}
		pods := getSelectedPods(treeNodes, &podQuery)
		assert.Len(t, pods, 2)
	})

	t.Run("GetRSPods", func(t *testing.T) {
		group := ""
		kind := "ReplicaSet"
		name := "rs"
		podQuery := application.ApplicationPodLogsQuery{
			Name:         &appName,
			Group:        &group,
			Kind:         &kind,
			ResourceName: &name,
		}
		pods := getSelectedPods(treeNodes, &podQuery)
		assert.Len(t, pods, 1)
	})

	t.Run("GetDeploymentPods", func(t *testing.T) {
		group := ""
		kind := "Deployment"
		name := "deployment"
		podQuery := application.ApplicationPodLogsQuery{
			Name:         &appName,
			Group:        &group,
			Kind:         &kind,
			ResourceName: &name,
		}
		pods := getSelectedPods(treeNodes, &podQuery)
		assert.Len(t, pods, 1)
	})

	t.Run("NoMatchingPods", func(t *testing.T) {
		group := ""
		kind := "Service"
		name := "service"
		podQuery := application.ApplicationPodLogsQuery{
			Name:         &appName,
			Group:        &group,
			Kind:         &kind,
			ResourceName: &name,
		}
		pods := getSelectedPods(treeNodes, &podQuery)
		assert.Empty(t, pods)
	})
}

func podNames(pods []v1alpha1.ResourceNode) []string {
	names := make([]string, 0, len(pods))
	for _, p := range pods {
		names = append(names, p.Name)
	}
	return names
}

func podLogsQuery(appName, group, kind, name string) *application.ApplicationPodLogsQuery {
	return &application.ApplicationPodLogsQuery{Name: &appName, Group: &group, Kind: &kind, ResourceName: &name}
}

// Regression test: a cycle in parentRefs (for example a resource that lists itself in
// metadata.ownerReferences) must not cause unbounded recursion in getSelectedPods.
func TestLogsGetSelectedPodWithCyclicParentRefs(t *testing.T) {
	// Fail fast with a stack overflow instead of growing the stack to 1 GB if the recursion is unbounded.
	defer debug.SetMaxStack(debug.SetMaxStack(64 << 20))

	t.Run("SelfOwnedAncestor", func(t *testing.T) {
		cr := v1alpha1.ResourceRef{Group: "example.com", Version: "v1", Kind: "Widget", Namespace: "ns", Name: "widget", UID: "cr"}
		deploy := v1alpha1.ResourceRef{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "ns", Name: "deploy", UID: "d"}
		rs := v1alpha1.ResourceRef{Group: "apps", Version: "v1", Kind: "ReplicaSet", Namespace: "ns", Name: "rs", UID: "rs"}
		pod := v1alpha1.ResourceRef{Version: "v1", Kind: "Pod", Namespace: "ns", Name: "pod", UID: "p"}
		treeNodes := []v1alpha1.ResourceNode{
			{ResourceRef: cr, ParentRefs: []v1alpha1.ResourceRef{cr}}, // self-ownerReference
			{ResourceRef: deploy, ParentRefs: []v1alpha1.ResourceRef{cr}},
			{ResourceRef: rs, ParentRefs: []v1alpha1.ResourceRef{deploy}},
			{ResourceRef: pod, ParentRefs: []v1alpha1.ResourceRef{rs}},
		}

		assert.Empty(t, getSelectedPods(treeNodes, podLogsQuery("app", "", "Pod", "some-other-pod")))
		assert.Equal(t, []string{"pod"}, podNames(getSelectedPods(treeNodes, podLogsQuery("app", "example.com", "Widget", "widget"))))
		assert.Equal(t, []string{"pod"}, podNames(getSelectedPods(treeNodes, podLogsQuery("app", "apps", "Deployment", "deploy"))))
		assert.Equal(t, []string{"pod"}, podNames(getSelectedPods(treeNodes, podLogsQuery("app", "", "Pod", "pod"))))
	})

	t.Run("TwoNodeCycle", func(t *testing.T) {
		a := v1alpha1.ResourceRef{Group: "example.com", Kind: "A", Namespace: "ns", Name: "a", UID: "a"}
		b := v1alpha1.ResourceRef{Group: "example.com", Kind: "B", Namespace: "ns", Name: "b", UID: "b"}
		pod := v1alpha1.ResourceRef{Version: "v1", Kind: "Pod", Namespace: "ns", Name: "pod", UID: "p"}
		treeNodes := []v1alpha1.ResourceNode{
			{ResourceRef: a, ParentRefs: []v1alpha1.ResourceRef{b}},
			{ResourceRef: b, ParentRefs: []v1alpha1.ResourceRef{a}},
			{ResourceRef: pod, ParentRefs: []v1alpha1.ResourceRef{b}},
		}

		assert.Empty(t, getSelectedPods(treeNodes, podLogsQuery("app", "", "Service", "svc")))
		assert.Equal(t, []string{"pod"}, podNames(getSelectedPods(treeNodes, podLogsQuery("app", "example.com", "A", "a"))))
	})

	t.Run("MatchReachedThroughCycle", func(t *testing.T) {
		// A has parents [D, C], D has parent A, and only C matches the query. Both A and D
		// descend from C, so the pods under both must be selected regardless of walk order.
		a := v1alpha1.ResourceRef{Group: "example.com", Kind: "A", Namespace: "ns", Name: "a", UID: "a"}
		c := v1alpha1.ResourceRef{Group: "example.com", Kind: "C", Namespace: "ns", Name: "c", UID: "c"}
		d := v1alpha1.ResourceRef{Group: "example.com", Kind: "D", Namespace: "ns", Name: "d", UID: "d"}
		podA := v1alpha1.ResourceRef{Version: "v1", Kind: "Pod", Namespace: "ns", Name: "pod-a", UID: "pa"}
		podD := v1alpha1.ResourceRef{Version: "v1", Kind: "Pod", Namespace: "ns", Name: "pod-d", UID: "pd"}
		treeNodes := []v1alpha1.ResourceNode{
			{ResourceRef: podA, ParentRefs: []v1alpha1.ResourceRef{a}},
			{ResourceRef: podD, ParentRefs: []v1alpha1.ResourceRef{d}},
			{ResourceRef: a, ParentRefs: []v1alpha1.ResourceRef{d, c}},
			{ResourceRef: c},
			{ResourceRef: d, ParentRefs: []v1alpha1.ResourceRef{a}},
		}

		assert.Equal(t, []string{"pod-a", "pod-d"}, podNames(getSelectedPods(treeNodes, podLogsQuery("app", "example.com", "C", "c"))))
	})

	t.Run("ParentsWithoutUID", func(t *testing.T) {
		// Parent lookup matches on group/kind/namespace/name, so the memo must not conflate
		// distinct nodes that share an empty UID. pod-x must come before pod-y: once x is
		// cached as matching under the empty UID, an implementation keyed on UID wrongly
		// selects pod-y too.
		x := v1alpha1.ResourceRef{Group: "apps", Kind: "Deployment", Namespace: "ns", Name: "x"}
		y := v1alpha1.ResourceRef{Group: "apps", Kind: "Deployment", Namespace: "ns", Name: "y"}
		podX := v1alpha1.ResourceRef{Version: "v1", Kind: "Pod", Namespace: "ns", Name: "pod-x", UID: "px"}
		podY := v1alpha1.ResourceRef{Version: "v1", Kind: "Pod", Namespace: "ns", Name: "pod-y", UID: "py"}
		treeNodes := []v1alpha1.ResourceNode{
			{ResourceRef: x},
			{ResourceRef: y},
			{ResourceRef: podX, ParentRefs: []v1alpha1.ResourceRef{x}},
			{ResourceRef: podY, ParentRefs: []v1alpha1.ResourceRef{y}},
		}

		assert.Equal(t, []string{"pod-x"}, podNames(getSelectedPods(treeNodes, podLogsQuery("app", "apps", "Deployment", "x"))))
	})
}

func TestMaxPodLogsRender(t *testing.T) {
	defaultMaxPodLogsToRender, _ := newTestAppServer(t).settingsMgr.GetMaxPodLogsToRender()

	// Case: number of pods to view logs is less than defaultMaxPodLogsToRender
	podNumber := int(defaultMaxPodLogsToRender - 1)
	appServer, adminCtx := createAppServerWithMaxLodLogs(t, podNumber)

	t.Run("PodLogs", func(t *testing.T) {
		err := appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("test")}, &TestPodLogsServer{ctx: adminCtx})
		statusCode, _ := status.FromError(err)
		assert.Equal(t, codes.OK, statusCode.Code())
	})

	// Case: number of pods higher than defaultMaxPodLogsToRender
	podNumber = int(defaultMaxPodLogsToRender + 1)
	appServer, adminCtx = createAppServerWithMaxLodLogs(t, podNumber)

	t.Run("PodLogs", func(t *testing.T) {
		err := appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("test")}, &TestPodLogsServer{ctx: adminCtx})
		require.Error(t, err)
		statusCode, _ := status.FromError(err)
		assert.Equal(t, codes.InvalidArgument, statusCode.Code())
		assert.EqualError(t, err, "rpc error: code = InvalidArgument desc = max pods to view logs are reached. Please provide more granular query")
	})

	// Case: number of pods to view logs is less than customMaxPodLogsToRender
	customMaxPodLogsToRender := int64(15)
	podNumber = int(customMaxPodLogsToRender - 1)
	appServer, adminCtx = createAppServerWithMaxLodLogs(t, podNumber, customMaxPodLogsToRender)

	t.Run("PodLogs", func(t *testing.T) {
		err := appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("test")}, &TestPodLogsServer{ctx: adminCtx})
		statusCode, _ := status.FromError(err)
		assert.Equal(t, codes.OK, statusCode.Code())
	})

	// Case: number of pods higher than customMaxPodLogsToRender
	customMaxPodLogsToRender = int64(15)
	podNumber = int(customMaxPodLogsToRender + 1)
	appServer, adminCtx = createAppServerWithMaxLodLogs(t, podNumber, customMaxPodLogsToRender)

	t.Run("PodLogs", func(t *testing.T) {
		err := appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("test")}, &TestPodLogsServer{ctx: adminCtx})
		require.Error(t, err)
		statusCode, _ := status.FromError(err)
		assert.Equal(t, codes.InvalidArgument, statusCode.Code())
		assert.EqualError(t, err, "rpc error: code = InvalidArgument desc = max pods to view logs are reached. Please provide more granular query")
	})
}

// disconnectingPodLogsServer simulates a client that disconnects mid-stream: Send cancels the
// stream context and fails only after PodLogs has returned, so nothing reads done anymore.
type disconnectingPodLogsServer struct {
	TestPodLogsServer
	cancel          context.CancelFunc
	podLogsReturned chan struct{}
}

func (s *disconnectingPodLogsServer) Send(_ *application.LogEntry) error {
	s.cancel()
	<-s.podLogsReturned
	return errors.New("client disconnected")
}

func TestPodLogsNoGoroutineLeakOnSendError(t *testing.T) {
	appServer, adminCtx := createAppServerWithMaxLodLogs(t, 1)
	ctx, cancel := context.WithCancel(adminCtx)
	defer cancel()
	ws := &disconnectingPodLogsServer{TestPodLogsServer{ctx: ctx}, cancel, make(chan struct{})}

	// Send blocks until podLogsReturned is closed, so PodLogs can only return via ctx.Done().
	err := appServer.PodLogs(&application.ApplicationPodLogsQuery{Name: new("test")}, ws)
	close(ws.podLogsReturned)
	require.NoError(t, err)

	// The log-sending goroutine must exit once its Send fails, even though nobody reads done anymore.
	podLogsGoroutines := func() []string {
		buf := make([]byte, 1<<22)
		n := goruntime.Stack(buf, true)
		var found []string
		for g := range strings.SplitSeq(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "(*Server).PodLogs.func") {
				found = append(found, g)
			}
		}
		return found
	}
	assert.Eventually(t, func() bool { return len(podLogsGoroutines()) == 0 }, 5*time.Second, 50*time.Millisecond,
		"PodLogs goroutines still running after PodLogs returned: %v", podLogsGoroutines())
}

// createAppServerWithMaxLodLogs creates a new app server with given number of pods and resources
func createAppServerWithMaxLodLogs(t *testing.T, podNumber int, maxPodLogsToRender ...int64) (*Server, context.Context) {
	t.Helper()
	runtimeObjects := make([]runtime.Object, podNumber+1)
	resources := make([]v1alpha1.ResourceStatus, podNumber)

	for i := range podNumber {
		pod := corev1.Pod{
			APIVersion: "v1",
			Kind:       "Pod",
			Name:       fmt.Sprintf("pod-%d", i),
			Namespace:  "test",
		}
		resources[i] = v1alpha1.ResourceStatus{
			Group:     pod.GroupVersionKind().Group,
			Kind:      pod.GroupVersionKind().Kind,
			Version:   pod.GroupVersionKind().Version,
			Name:      pod.Name,
			Namespace: pod.Namespace,
			Status:    "Synced",
		}
		runtimeObjects[i] = kube.MustToUnstructured(&pod)
	}

	testApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "test"
		app.Status.Resources = resources
	})
	runtimeObjects[podNumber] = testApp

	noRoleCtx := t.Context()
	//nolint:staticcheck
	adminCtx := context.WithValue(noRoleCtx, "claims", &jwt.MapClaims{"groups": []string{"admin"}})

	if len(maxPodLogsToRender) > 0 {
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}
		formatInt := strconv.FormatInt(maxPodLogsToRender[0], 10)
		appServer := newTestAppServerWithEnforcerConfigure(t, f, map[string]string{"server.maxPodLogsToRender": formatInt}, runtimeObjects...)
		return appServer, adminCtx
	}
	appServer := newTestAppServer(t, runtimeObjects...)
	return appServer, adminCtx
}

// refreshAnnotationRemover runs an infinite loop until it detects and removes refresh annotation or given context is done
func refreshAnnotationRemover(t *testing.T, ctx context.Context, patched *int32, appServer *Server, appName string, ch chan string) {
	t.Helper()
	for ctx.Err() == nil {
		aName, appNs := argo.ParseFromQualifiedName(appName, appServer.ns)
		a, err := appServer.appLister.Applications(appNs).Get(aName)
		require.NoError(t, err)
		if a.GetAnnotations() != nil && a.GetAnnotations()[v1alpha1.AnnotationKeyRefresh] != "" {
			a.SetAnnotations(map[string]string{})
			a.SetResourceVersion("999")
			_, err = appServer.appclientset.ArgoprojV1alpha1().Applications(a.Namespace).Update(
				t.Context(), a, metav1.UpdateOptions{})
			require.NoError(t, err)
			atomic.AddInt32(patched, 1)
			ch <- ""
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestGetAppRefresh_NormalRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	testApp := newTestApp()
	testApp.ResourceVersion = "1"
	appServer := newTestAppServer(t, testApp)

	var patched int32

	ch := make(chan string, 1)

	go refreshAnnotationRemover(t, ctx, &patched, appServer, testApp.Name, ch)

	_, err := appServer.Get(t.Context(), &application.ApplicationQuery{
		Name:    &testApp.Name,
		Refresh: new(string(v1alpha1.RefreshTypeNormal)),
	})
	require.NoError(t, err)

	select {
	case <-ch:
		assert.Equal(t, int32(1), atomic.LoadInt32(&patched))
	case <-time.After(10 * time.Second):
		assert.Fail(t, "Out of time ( 10 seconds )")
	}
}

func TestGetAppRefresh_HardRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	testApp := newTestApp()
	testApp.ResourceVersion = "1"
	appServer := newTestAppServer(t, testApp)

	var getAppDetailsQuery *apiclient.RepoServerAppDetailsQuery
	mockRepoServiceClient := &mocks.RepoServerServiceClient{}
	mockRepoServiceClient.EXPECT().GetAppDetails(mock.Anything, mock.MatchedBy(func(q *apiclient.RepoServerAppDetailsQuery) bool {
		getAppDetailsQuery = q
		return true
	})).Return(&apiclient.RepoAppDetailsResponse{}, nil)
	appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: mockRepoServiceClient}

	var patched int32

	ch := make(chan string, 1)

	go refreshAnnotationRemover(t, ctx, &patched, appServer, testApp.Name, ch)

	_, err := appServer.Get(t.Context(), &application.ApplicationQuery{
		Name:    &testApp.Name,
		Refresh: new(string(v1alpha1.RefreshTypeHard)),
	})
	require.NoError(t, err)
	require.NotNil(t, getAppDetailsQuery)
	assert.True(t, getAppDetailsQuery.NoCache)
	assert.Equal(t, testApp.Spec.Source, getAppDetailsQuery.Source)

	require.NoError(t, err)
	select {
	case <-ch:
		assert.Equal(t, int32(1), atomic.LoadInt32(&patched))
	case <-time.After(10 * time.Second):
		assert.Fail(t, "Out of time ( 10 seconds )")
	}
}

// refreshAnnotationCapturer waits until the refresh annotation shows up on the app, sends the annotations it found
// to ch and removes them, like the application controller would.
func refreshAnnotationCapturer(t *testing.T, ctx context.Context, appServer *Server, appName string, ch chan map[string]string) {
	t.Helper()
	for ctx.Err() == nil {
		aName, appNs := argo.ParseFromQualifiedName(appName, appServer.ns)
		a, err := appServer.appLister.Applications(appNs).Get(aName)
		require.NoError(t, err)
		if a.GetAnnotations()[v1alpha1.AnnotationKeyRefresh] != "" {
			found := maps.Clone(a.GetAnnotations())
			a = a.DeepCopy()
			a.SetAnnotations(map[string]string{})
			a.SetResourceVersion("999")
			_, err = appServer.appclientset.ArgoprojV1alpha1().Applications(a.Namespace).Update(
				t.Context(), a, metav1.UpdateOptions{})
			require.NoError(t, err)
			ch <- found
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestGetAppRefresh_HydrateAnnotations(t *testing.T) {
	sourceHydrator := &v1alpha1.SourceHydrator{
		DrySource: v1alpha1.DrySource{
			RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
			Path:           "guestbook",
			TargetRevision: "HEAD",
		},
		SyncSource: v1alpha1.SyncSource{
			TargetBranch: "env/test",
			Path:         "guestbook",
		},
	}

	testCases := []struct {
		name            string
		sourceHydrator  *v1alpha1.SourceHydrator
		refreshType     v1alpha1.RefreshType
		expectedHydrate string
	}{
		{name: "normal refresh without source hydrator", refreshType: v1alpha1.RefreshTypeNormal},
		{name: "hard refresh without source hydrator", refreshType: v1alpha1.RefreshTypeHard},
		{name: "normal refresh with source hydrator", sourceHydrator: sourceHydrator, refreshType: v1alpha1.RefreshTypeNormal, expectedHydrate: string(v1alpha1.HydrateTypeNormal)},
		{name: "hard refresh with source hydrator", sourceHydrator: sourceHydrator, refreshType: v1alpha1.RefreshTypeHard, expectedHydrate: string(v1alpha1.HydrateTypeHard)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			testApp := newTestApp()
			testApp.ResourceVersion = "1"
			testApp.Spec.SourceHydrator = tc.sourceHydrator
			appServer := newTestAppServer(t, testApp)

			mockRepoServiceClient := &mocks.RepoServerServiceClient{}
			mockRepoServiceClient.EXPECT().GetAppDetails(mock.Anything, mock.Anything).Return(&apiclient.RepoAppDetailsResponse{}, nil).Maybe()
			appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: mockRepoServiceClient}

			ch := make(chan map[string]string, 1)
			go refreshAnnotationCapturer(t, ctx, appServer, testApp.Name, ch)

			_, err := appServer.Get(t.Context(), &application.ApplicationQuery{
				Name:    &testApp.Name,
				Refresh: new(string(tc.refreshType)),
			})
			require.NoError(t, err)

			select {
			case annotations := <-ch:
				assert.Equal(t, string(tc.refreshType), annotations[v1alpha1.AnnotationKeyRefresh])
				assert.NotEmpty(t, annotations[v1alpha1.AnnotationKeyRefreshTimestamp])
				if tc.expectedHydrate == "" {
					assert.NotContains(t, annotations, v1alpha1.AnnotationKeyHydrate)
					assert.NotContains(t, annotations, v1alpha1.AnnotationKeyHydrateTimestamp)
				} else {
					assert.Equal(t, tc.expectedHydrate, annotations[v1alpha1.AnnotationKeyHydrate])
					assert.NotEmpty(t, annotations[v1alpha1.AnnotationKeyHydrateTimestamp])
				}
			case <-time.After(10 * time.Second):
				assert.Fail(t, "Out of time ( 10 seconds )")
			}
		})
	}
}

func TestGetApp_HealthStatusPropagation(t *testing.T) {
	newServerWithTree := func(t *testing.T) (*Server, *v1alpha1.Application) {
		t.Helper()
		cacheClient := cache.NewCache(cache.NewInMemoryCache(1 * time.Hour))

		testApp := newTestApp()
		testApp.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
		testApp.Status.Resources = []v1alpha1.ResourceStatus{
			{
				Group:     "apps",
				Kind:      "Deployment",
				Name:      "guestbook",
				Namespace: "default",
			},
		}

		appServer := newTestAppServer(t, testApp)

		appStateCache := appstate.NewCache(cacheClient, time.Minute)
		appInstanceName := testApp.InstanceName(appServer.appNamespaceOrDefault(testApp.Namespace))
		err := appStateCache.SetAppResourcesTree(appInstanceName, &v1alpha1.ApplicationTree{
			Nodes: []v1alpha1.ResourceNode{{
				Group:     "apps",
				Kind:      "Deployment",
				Name:      "guestbook",
				Namespace: "default",
				Health:    &v1alpha1.HealthStatus{Status: health.HealthStatusDegraded},
			}},
		})
		require.NoError(t, err)
		appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

		return appServer, testApp
	}

	t.Run("propagated health status on get with no refresh", func(t *testing.T) {
		appServer, testApp := newServerWithTree(t)
		fetchedApp, err := appServer.Get(t.Context(), &application.ApplicationQuery{
			Name: &testApp.Name,
		})
		require.NoError(t, err)
		assert.Equal(t, health.HealthStatusDegraded, fetchedApp.Status.Resources[0].Health.Status)
	})

	t.Run("propagated health status on normal refresh", func(t *testing.T) {
		appServer, testApp := newServerWithTree(t)
		var patched int32
		ch := make(chan string, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go refreshAnnotationRemover(t, ctx, &patched, appServer, testApp.Name, ch)

		fetchedApp, err := appServer.Get(t.Context(), &application.ApplicationQuery{
			Name:    &testApp.Name,
			Refresh: new(string(v1alpha1.RefreshTypeNormal)),
		})
		require.NoError(t, err)

		select {
		case <-ch:
			assert.Equal(t, int32(1), atomic.LoadInt32(&patched))
		case <-time.After(10 * time.Second):
			assert.Fail(t, "Out of time ( 10 seconds )")
		}
		assert.Equal(t, health.HealthStatusDegraded, fetchedApp.Status.Resources[0].Health.Status)
	})

	t.Run("propagated health status on hard refresh", func(t *testing.T) {
		appServer, testApp := newServerWithTree(t)
		var patched int32
		ch := make(chan string, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go refreshAnnotationRemover(t, ctx, &patched, appServer, testApp.Name, ch)

		fetchedApp, err := appServer.Get(t.Context(), &application.ApplicationQuery{
			Name:    &testApp.Name,
			Refresh: new(string(v1alpha1.RefreshTypeHard)),
		})
		require.NoError(t, err)

		select {
		case <-ch:
			assert.Equal(t, int32(1), atomic.LoadInt32(&patched))
		case <-time.After(10 * time.Second):
			assert.Fail(t, "Out of time ( 10 seconds )")
		}
		assert.Equal(t, health.HealthStatusDegraded, fetchedApp.Status.Resources[0].Health.Status)
	})
}

func TestInferResourcesStatusHealth(t *testing.T) {
	cacheClient := cache.NewCache(cache.NewInMemoryCache(1 * time.Hour))

	testApp := newTestApp()
	testApp.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
	testApp.Status.Resources = []v1alpha1.ResourceStatus{{
		Group:     "apps",
		Kind:      "Deployment",
		Name:      "guestbook",
		Namespace: "default",
	}, {
		Group:     "apps",
		Kind:      "StatefulSet",
		Name:      "guestbook-stateful",
		Namespace: "default",
	}}
	appServer := newTestAppServer(t, testApp)
	appStateCache := appstate.NewCache(cacheClient, time.Minute)
	err := appStateCache.SetAppResourcesTree(testApp.Name, &v1alpha1.ApplicationTree{Nodes: []v1alpha1.ResourceNode{{
		Group:     "apps",
		Kind:      "Deployment",
		Name:      "guestbook",
		Namespace: "default",
		Health: &v1alpha1.HealthStatus{
			Status: health.HealthStatusDegraded,
		},
	}}})

	require.NoError(t, err)

	appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

	resources := appServer.resourcesWithInferredHealth(testApp)

	// The application it was given is left alone, so it is safe to call with the informer's object.
	assert.Nil(t, testApp.Status.Resources[0].Health)
	assert.Equal(t, health.HealthStatusDegraded, resources[0].Health.Status)
	assert.Nil(t, resources[1].Health)
}

func TestInferResourcesStatusHealthWithAppInAnyNamespace(t *testing.T) {
	cacheClient := cache.NewCache(cache.NewInMemoryCache(1 * time.Hour))

	testApp := newTestApp()
	testApp.Namespace = "otherNamespace"
	testApp.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
	testApp.Status.Resources = []v1alpha1.ResourceStatus{{
		Group:     "apps",
		Kind:      "Deployment",
		Name:      "guestbook",
		Namespace: "otherNamespace",
	}, {
		Group:     "apps",
		Kind:      "StatefulSet",
		Name:      "guestbook-stateful",
		Namespace: "otherNamespace",
	}}
	appServer := newTestAppServer(t, testApp)
	appStateCache := appstate.NewCache(cacheClient, time.Minute)
	err := appStateCache.SetAppResourcesTree("otherNamespace"+"_"+testApp.Name, &v1alpha1.ApplicationTree{Nodes: []v1alpha1.ResourceNode{{
		Group:     "apps",
		Kind:      "Deployment",
		Name:      "guestbook",
		Namespace: "otherNamespace",
		Health: &v1alpha1.HealthStatus{
			Status: health.HealthStatusDegraded,
		},
	}}})

	require.NoError(t, err)

	appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

	testApp.Status.Resources = appServer.resourcesWithInferredHealth(testApp)

	assert.Equal(t, health.HealthStatusDegraded, testApp.Status.Resources[0].Health.Status)
	assert.Nil(t, testApp.Status.Resources[1].Health)
}

func TestRunNewStyleResourceAction(t *testing.T) {
	cacheClient := cache.NewCache(cache.NewInMemoryCache(1 * time.Hour))

	group := "batch"
	kind := "CronJob"
	version := "v1"
	resourceName := "my-cron-job"
	namespace := testNamespace
	action := "create-job"
	uid := "1"

	resources := []v1alpha1.ResourceStatus{{
		Group:     group,
		Kind:      kind,
		Name:      resourceName,
		Namespace: testNamespace,
		Version:   version,
	}}

	appStateCache := appstate.NewCache(cacheClient, time.Minute)

	nodes := []v1alpha1.ResourceNode{{
		Group:     group,
		Kind:      kind,
		Version:   version,
		Name:      resourceName,
		Namespace: testNamespace,
		UID:       uid,
	}}

	createJobDenyingProj := &v1alpha1.AppProject{
		Name: "createJobDenyingProj", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:                []string{"*"},
			Destinations:               []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			NamespaceResourceWhitelist: []metav1.GroupKind{{Group: "never", Kind: "mind"}},
		},
	}

	cronJob := k8sbatchv1.CronJob{
		APIVersion: "batch/v1",
		Kind:       "CronJob",
		Name:       "my-cron-job",
		Namespace:  testNamespace,
		Labels: map[string]string{
			"some": "label",
		},
		Spec: k8sbatchv1.CronJobSpec{
			Schedule: "* * * * *",
			JobTemplate: k8sbatchv1.JobTemplateSpec{
				Spec: k8sbatchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:            "hello",
									Image:           "busybox:1.28",
									ImagePullPolicy: "IfNotPresent",
									Command:         []string{"/bin/sh", "-c", "date; echo Hello from the Kubernetes cluster"},
								},
							},
							RestartPolicy: corev1.RestartPolicyOnFailure,
						},
					},
				},
			},
		},
	}

	t.Run("CreateOperationNotPermitted", func(t *testing.T) {
		testApp := newTestApp()
		testApp.Spec.Project = "createJobDenyingProj"
		testApp.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
		testApp.Status.Resources = resources

		appServer := newTestAppServer(t, testApp, createJobDenyingProj, kube.MustToUnstructured(&cronJob))
		appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

		err := appStateCache.SetAppResourcesTree(testApp.Name, &v1alpha1.ApplicationTree{Nodes: nodes})
		require.NoError(t, err)

		appResponse, runErr := appServer.RunResourceActionV2(t.Context(), &application.ResourceActionRunRequestV2{
			Name:         &testApp.Name,
			Namespace:    &namespace,
			Action:       &action,
			AppNamespace: &testApp.Namespace,
			ResourceName: &resourceName,
			Version:      &version,
			Group:        &group,
			Kind:         &kind,
		})

		require.ErrorContains(t, runErr, "is not permitted to manage")
		assert.Nil(t, appResponse)
	})

	t.Run("CreateOperationPermitted", func(t *testing.T) {
		testApp := newTestApp()
		testApp.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
		testApp.Status.Resources = resources

		appServer := newTestAppServer(t, testApp, kube.MustToUnstructured(&cronJob))
		appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

		err := appStateCache.SetAppResourcesTree(testApp.Name, &v1alpha1.ApplicationTree{Nodes: nodes})
		require.NoError(t, err)

		appResponse, runErr := appServer.RunResourceActionV2(t.Context(), &application.ResourceActionRunRequestV2{
			Name:         &testApp.Name,
			Namespace:    &namespace,
			Action:       &action,
			AppNamespace: &testApp.Namespace,
			ResourceName: &resourceName,
			Version:      &version,
			Group:        &group,
			Kind:         &kind,
		})

		require.NoError(t, runErr)
		assert.NotNil(t, appResponse)
	})
}

func TestRunOldStyleResourceAction(t *testing.T) {
	cacheClient := cache.NewCache(cache.NewInMemoryCache(1 * time.Hour))

	group := "apps"
	kind := "Deployment"
	version := "v1"
	resourceName := "nginx-deploy"
	namespace := testNamespace
	action := "pause"
	uid := "2"

	resources := []v1alpha1.ResourceStatus{{
		Group:     group,
		Kind:      kind,
		Name:      resourceName,
		Namespace: testNamespace,
		Version:   version,
	}}

	appStateCache := appstate.NewCache(cacheClient, time.Minute)

	nodes := []v1alpha1.ResourceNode{{
		Group:     group,
		Kind:      kind,
		Version:   version,
		Name:      resourceName,
		Namespace: testNamespace,
		UID:       uid,
	}}

	deployment := appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "nginx-deploy",
		Namespace:  testNamespace,
	}

	t.Run("DefaultPatchOperation", func(t *testing.T) {
		testApp := newTestApp()
		testApp.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
		testApp.Status.Resources = resources

		// appServer := newTestAppServer(t, testApp, returnDeployment())
		appServer := newTestAppServer(t, testApp, kube.MustToUnstructured(&deployment))
		appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

		err := appStateCache.SetAppResourcesTree(testApp.Name, &v1alpha1.ApplicationTree{Nodes: nodes})
		require.NoError(t, err)

		appResponse, runErr := appServer.RunResourceActionV2(t.Context(), &application.ResourceActionRunRequestV2{
			Name:         &testApp.Name,
			Namespace:    &namespace,
			Action:       &action,
			AppNamespace: &testApp.Namespace,
			ResourceName: &resourceName,
			Version:      &version,
			Group:        &group,
			Kind:         &kind,
		})

		require.NoError(t, runErr)
		assert.NotNil(t, appResponse)
	})
}

func TestIsApplicationPermitted(t *testing.T) {
	t.Run("Incorrect project", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		projects := map[string]bool{"test-app": false}
		permitted := appServer.isApplicationPermitted(labels.Everything(), 0, nil, "test", "default", projects, nil, *testApp)
		assert.False(t, permitted)
	})

	t.Run("Application name not in names filter", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		names := map[string]bool{"some-other-app": true}
		permitted := appServer.isApplicationPermitted(labels.Everything(), 0, nil, testApp.Name, testApp.Namespace, nil, names, *testApp)
		assert.False(t, permitted)
	})

	t.Run("Application name in names filter", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		names := map[string]bool{testApp.Name: true}
		permitted := appServer.isApplicationPermitted(labels.Everything(), 0, nil, testApp.Name, testApp.Namespace, nil, names, *testApp)
		assert.True(t, permitted)
	})

	t.Run("Version is incorrect", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		minVersion := 100000
		testApp.ResourceVersion = strconv.Itoa(minVersion - 1)
		permitted := appServer.isApplicationPermitted(labels.Everything(), minVersion, nil, "test", "default", nil, nil, *testApp)
		assert.False(t, permitted)
	})

	t.Run("Application name is incorrect", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		appName := "test"
		permitted := appServer.isApplicationPermitted(labels.Everything(), 0, nil, appName, "default", nil, nil, *testApp)
		assert.False(t, permitted)
	})

	t.Run("Application namespace is incorrect", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		permitted := appServer.isApplicationPermitted(labels.Everything(), 0, nil, testApp.Name, "demo", nil, nil, *testApp)
		assert.False(t, permitted)
	})

	t.Run("Application is not part of enabled namespace", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		appServer.ns = "server-ns"
		appServer.enabledNamespaces = []string{"demo"}
		permitted := appServer.isApplicationPermitted(labels.Everything(), 0, nil, testApp.Name, testApp.Namespace, nil, nil, *testApp)
		assert.False(t, permitted)
	})

	t.Run("Application is part of enabled namespace", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		appServer.ns = "server-ns"
		appServer.enabledNamespaces = []string{testApp.Namespace}
		permitted := appServer.isApplicationPermitted(labels.Everything(), 0, nil, testApp.Name, testApp.Namespace, nil, nil, *testApp)
		assert.True(t, permitted)
	})
}

func TestAppNamespaceRestrictions(t *testing.T) {
	t.Parallel()

	t.Run("List applications in controller namespace", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		apps, err := appServer.List(t.Context(), &application.ApplicationQuery{})
		require.NoError(t, err)
		require.Len(t, apps.Items, 1)
	})

	t.Run("List applications with non-allowed apps existing", func(t *testing.T) {
		t.Parallel()
		testApp1 := newTestApp()
		testApp1.Namespace = "argocd-1"
		appServer := newTestAppServer(t, testApp1)
		apps, err := appServer.List(t.Context(), &application.ApplicationQuery{})
		require.NoError(t, err)
		require.Empty(t, apps.Items)
	})

	t.Run("List applications with non-allowed apps existing and explicit ns request", func(t *testing.T) {
		t.Parallel()
		testApp1 := newTestApp()
		testApp2 := newTestApp()
		testApp2.Namespace = "argocd-1"
		appServer := newTestAppServer(t, testApp1, testApp2)
		apps, err := appServer.List(t.Context(), &application.ApplicationQuery{AppNamespace: new("argocd-1")})
		require.NoError(t, err)
		require.Empty(t, apps.Items)
	})

	t.Run("List applications with allowed apps in other namespaces", func(t *testing.T) {
		t.Parallel()
		testApp1 := newTestApp()
		testApp1.Namespace = "argocd-1"
		appServer := newTestAppServer(t, testApp1)
		appServer.enabledNamespaces = []string{"argocd-1"}
		apps, err := appServer.List(t.Context(), &application.ApplicationQuery{})
		require.NoError(t, err)
		require.Len(t, apps.Items, 1)
	})

	t.Run("Get application in control plane namespace", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		app, err := appServer.Get(t.Context(), &application.ApplicationQuery{
			Name: new("test-app"),
		})
		require.NoError(t, err)
		assert.Equal(t, "test-app", app.GetName())
	})
	t.Run("Get application in other namespace when forbidden", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		appServer := newTestAppServer(t, testApp)
		app, err := appServer.Get(t.Context(), &application.ApplicationQuery{
			Name:         new("test-app"),
			AppNamespace: new("argocd-1"),
		})
		require.ErrorContains(t, err, "permission denied")
		require.Nil(t, app)
	})
	t.Run("Get application in other namespace when allowed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-1"},
			},
		}
		appServer := newTestAppServer(t, testApp, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		app, err := appServer.Get(t.Context(), &application.ApplicationQuery{
			Name:         new("test-app"),
			AppNamespace: new("argocd-1"),
		})
		require.NoError(t, err)
		require.NotNil(t, app)
		require.Equal(t, "argocd-1", app.Namespace)
		require.Equal(t, "test-app", app.Name)
	})
	t.Run("Get application in other namespace when project is not allowed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-2"},
			},
		}
		appServer := newTestAppServer(t, testApp, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		app, err := appServer.Get(t.Context(), &application.ApplicationQuery{
			Name:         new("test-app"),
			AppNamespace: new("argocd-1"),
		})
		require.Error(t, err)
		require.Nil(t, app)
		require.ErrorContains(t, err, "app is not allowed in project")
	})
	t.Run("Create application in other namespace when allowed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-1"},
			},
		}
		appServer := newTestAppServer(t, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{
			Application: testApp,
		})
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.Equal(t, "test-app", app.Name)
		assert.Equal(t, "argocd-1", app.Namespace)
	})

	t.Run("Create application in other namespace when not allowed by project", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{},
			},
		}
		appServer := newTestAppServer(t, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{
			Application: testApp,
		})
		require.Error(t, err)
		require.Nil(t, app)
		require.ErrorContains(t, err, "app is not allowed in project")
	})

	t.Run("Create application in other namespace when not allowed by configuration", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-1"},
			},
		}
		appServer := newTestAppServer(t, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-2"}
		app, err := appServer.Create(t.Context(), &application.ApplicationCreateRequest{
			Application: testApp,
		})
		require.Error(t, err)
		require.Nil(t, app)
		require.ErrorContains(t, err, "namespace 'argocd-1' is not permitted")
	})
	t.Run("Get application sync window in other namespace when project is allowed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-1"},
			},
		}
		appServer := newTestAppServer(t, testApp, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		active, err := appServer.GetApplicationSyncWindows(t.Context(), &application.ApplicationSyncWindowsQuery{Name: &testApp.Name, AppNamespace: &testApp.Namespace})
		require.NoError(t, err)
		assert.Empty(t, active.ActiveWindows)
	})
	t.Run("Get application sync window in other namespace when project is not allowed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-2"},
			},
		}
		appServer := newTestAppServer(t, testApp, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		active, err := appServer.GetApplicationSyncWindows(t.Context(), &application.ApplicationSyncWindowsQuery{Name: &testApp.Name, AppNamespace: &testApp.Namespace})
		require.Error(t, err)
		require.Nil(t, active)
		require.ErrorContains(t, err, "app is not allowed in project")
	})
	t.Run("Get list of links in other namespace when project is not allowed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-2"},
			},
		}
		appServer := newTestAppServer(t, testApp, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		links, err := appServer.ListLinks(t.Context(), &application.ListAppLinksRequest{
			Name:      new("test-app"),
			Namespace: new("argocd-1"),
		})
		require.Error(t, err)
		require.Nil(t, links)
		require.ErrorContains(t, err, "app is not allowed in project")
	})
	t.Run("Get list of links in other namespace when project is allowed", func(t *testing.T) {
		t.Parallel()
		testApp := newTestApp()
		testApp.Namespace = "argocd-1"
		testApp.Spec.Project = "other-ns"
		otherNsProj := &v1alpha1.AppProject{
			Name: "other-ns", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				Destinations:     []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				SourceNamespaces: []string{"argocd-1"},
			},
		}
		appServer := newTestAppServer(t, testApp, otherNsProj)
		appServer.enabledNamespaces = []string{"argocd-1"}
		links, err := appServer.ListLinks(t.Context(), &application.ListAppLinksRequest{
			Name:      new("test-app"),
			Namespace: new("argocd-1"),
		})
		require.NoError(t, err)
		assert.Empty(t, links.Items)
	})
}

func TestGetAmbiguousRevision_MultiSource(t *testing.T) {
	app := &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{
			Sources: []v1alpha1.ApplicationSource{
				{
					TargetRevision: "revision1",
				},
				{
					TargetRevision: "revision2",
				},
			},
		},
	}
	syncReq := &application.ApplicationSyncRequest{
		SourcePositions: []int64{1, 2},
		Revisions:       []string{"rev1", "rev2"},
	}

	sourceIndex := 0
	expected := "rev1"
	result := getAmbiguousRevision(app, syncReq, sourceIndex)
	assert.Equalf(t, expected, result, "Expected ambiguous revision to be %s, but got %s", expected, result)

	sourceIndex = 1
	expected = "rev2"
	result = getAmbiguousRevision(app, syncReq, sourceIndex)
	assert.Equal(t, expected, result, "Expected ambiguous revision to be %s, but got %s", expected, result)

	// Test when app.Spec.HasMultipleSources() is false
	app.Spec = v1alpha1.ApplicationSpec{
		Source: &v1alpha1.ApplicationSource{
			TargetRevision: "revision3",
		},
		Sources: nil,
	}
	syncReq = &application.ApplicationSyncRequest{
		Revision: new("revision3"),
	}
	expected = "revision3"
	result = getAmbiguousRevision(app, syncReq, sourceIndex)
	assert.Equal(t, expected, result, "Expected ambiguous revision to be %s, but got %s", expected, result)
}

func TestGetAmbiguousRevision_SingleSource(t *testing.T) {
	app := &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				TargetRevision: "revision1",
			},
		},
	}
	syncReq := &application.ApplicationSyncRequest{
		Revision: new("rev1"),
	}

	// Test when app.Spec.HasMultipleSources() is true
	sourceIndex := 1
	expected := "rev1"
	result := getAmbiguousRevision(app, syncReq, sourceIndex)
	assert.Equalf(t, expected, result, "Expected ambiguous revision to be %s, but got %s", expected, result)
}

func TestServer_ResolveSourceRevisions_MultiSource(t *testing.T) {
	s := newTestAppServer(t)

	ctx := t.Context()
	a := &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{
			Sources: []v1alpha1.ApplicationSource{
				{
					RepoURL: "https://github.com/example/repo.git",
				},
			},
		},
	}

	syncReq := &application.ApplicationSyncRequest{
		SourcePositions: []int64{1},
		Revisions:       []string{"HEAD"},
	}

	revision, displayRevision, sourceRevisions, displayRevisions, err := s.resolveSourceRevisions(ctx, a, syncReq)

	require.NoError(t, err)
	assert.Empty(t, revision)
	assert.Empty(t, displayRevision)
	assert.Equal(t, []string{fakeResolveRevisionResponse().Revision}, sourceRevisions)
	assert.Equal(t, []string{fakeResolveRevisionResponse().AmbiguousRevision}, displayRevisions)
}

func TestServer_ResolveSourceRevisions_SingleSource(t *testing.T) {
	s := newTestAppServer(t)

	ctx := t.Context()
	a := &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/example/repo.git",
			},
		},
	}

	syncReq := &application.ApplicationSyncRequest{
		Revision: new("HEAD"),
	}

	revision, displayRevision, sourceRevisions, displayRevisions, err := s.resolveSourceRevisions(ctx, a, syncReq)

	require.NoError(t, err)
	assert.Equal(t, fakeResolveRevisionResponse().Revision, revision)
	assert.Equal(t, fakeResolveRevisionResponse().AmbiguousRevision, displayRevision)
	assert.Equal(t, []string(nil), sourceRevisions)
	assert.Equal(t, []string(nil), displayRevisions)
}

func Test_RevisionMetadata(t *testing.T) {
	t.Parallel()

	singleSourceApp := newTestApp()
	singleSourceApp.Name = "single-source-app"
	singleSourceApp.Spec = v1alpha1.ApplicationSpec{
		Source: &v1alpha1.ApplicationSource{
			RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
			Path:           "helm-guestbook",
			TargetRevision: "HEAD",
		},
	}

	multiSourceApp := newTestApp()
	multiSourceApp.Name = "multi-source-app"
	multiSourceApp.Spec = v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
				Path:           "helm-guestbook",
				TargetRevision: "HEAD",
			},
			{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
				Path:           "kustomize-guestbook",
				TargetRevision: "HEAD",
			},
		},
	}

	singleSourceHistory := []v1alpha1.RevisionHistory{
		{
			ID:       1,
			Source:   singleSourceApp.Spec.GetSource(),
			Revision: "a",
		},
	}
	multiSourceHistory := []v1alpha1.RevisionHistory{
		{
			ID:        1,
			Sources:   multiSourceApp.Spec.GetSources(),
			Revisions: []string{"a", "b"},
		},
	}

	testCases := []struct {
		name        string
		multiSource bool
		history     *struct {
			matchesSourceType bool
		}
		sourceIndex         *int32
		versionId           *int32
		expectErrorContains *string
	}{
		{
			name:        "single-source app without history, no source index, no version ID",
			multiSource: false,
		},
		{
			name:                "single-source app without history, no source index, missing version ID",
			multiSource:         false,
			versionId:           new(int32(999)),
			expectErrorContains: new("the app has no history"),
		},
		{
			name:        "single source app without history, present source index, no version ID",
			multiSource: false,
			sourceIndex: new(int32(0)),
		},
		{
			name:                "single source app without history, invalid source index, no version ID",
			multiSource:         false,
			sourceIndex:         new(int32(999)),
			expectErrorContains: new("source index 999 not found"),
		},
		{
			name:        "single source app with matching history, no source index, no version ID",
			multiSource: false,
			history:     &struct{ matchesSourceType bool }{true},
		},
		{
			name:                "single source app with matching history, no source index, missing version ID",
			multiSource:         false,
			history:             &struct{ matchesSourceType bool }{true},
			versionId:           new(int32(999)),
			expectErrorContains: new("history not found for version ID 999"),
		},
		{
			name:        "single source app with matching history, no source index, present version ID",
			multiSource: false,
			history:     &struct{ matchesSourceType bool }{true},
			versionId:   new(int32(1)),
		},
		{
			name:        "single source app with multi-source history, no source index, no version ID",
			multiSource: false,
			history:     &struct{ matchesSourceType bool }{false},
		},
		{
			name:                "single source app with multi-source history, no source index, missing version ID",
			multiSource:         false,
			history:             &struct{ matchesSourceType bool }{false},
			versionId:           new(int32(999)),
			expectErrorContains: new("history not found for version ID 999"),
		},
		{
			name:        "single source app with multi-source history, no source index, present version ID",
			multiSource: false,
			history:     &struct{ matchesSourceType bool }{false},
			versionId:   new(int32(1)),
		},
		{
			name:        "single-source app with multi-source history, source index 1, no version ID",
			multiSource: false,
			sourceIndex: new(int32(1)),
			history:     &struct{ matchesSourceType bool }{false},
			// Since the user requested source index 1, but no version ID, we'll get an error when looking at the live
			// source, because the live source is single-source.
			expectErrorContains: new("there is only 1 source"),
		},
		{
			name:                "single-source app with multi-source history, invalid source index, no version ID",
			multiSource:         false,
			sourceIndex:         new(int32(999)),
			history:             &struct{ matchesSourceType bool }{false},
			expectErrorContains: new("source index 999 not found"),
		},
		{
			name:        "single-source app with multi-source history, valid source index, present version ID",
			multiSource: false,
			sourceIndex: new(int32(1)),
			history:     &struct{ matchesSourceType bool }{false},
			versionId:   new(int32(1)),
		},
		{
			name:        "multi-source app without history, no source index, no version ID",
			multiSource: true,
		},
		{
			name:                "multi-source app without history, no source index, missing version ID",
			multiSource:         true,
			versionId:           new(int32(999)),
			expectErrorContains: new("the app has no history"),
		},
		{
			name:        "multi-source app without history, present source index, no version ID",
			multiSource: true,
			sourceIndex: new(int32(1)),
		},
		{
			name:                "multi-source app without history, invalid source index, no version ID",
			multiSource:         true,
			sourceIndex:         new(int32(999)),
			expectErrorContains: new("source index 999 not found"),
		},
		{
			name:        "multi-source app with matching history, no source index, no version ID",
			multiSource: true,
			history:     &struct{ matchesSourceType bool }{true},
		},
		{
			name:                "multi-source app with matching history, no source index, missing version ID",
			multiSource:         true,
			history:             &struct{ matchesSourceType bool }{true},
			versionId:           new(int32(999)),
			expectErrorContains: new("history not found for version ID 999"),
		},
		{
			name:        "multi-source app with matching history, no source index, present version ID",
			multiSource: true,
			history:     &struct{ matchesSourceType bool }{true},
			versionId:   new(int32(1)),
		},
		{
			name:        "multi-source app with single-source history, no source index, no version ID",
			multiSource: true,
			history:     &struct{ matchesSourceType bool }{false},
		},
		{
			name:                "multi-source app with single-source history, no source index, missing version ID",
			multiSource:         true,
			history:             &struct{ matchesSourceType bool }{false},
			versionId:           new(int32(999)),
			expectErrorContains: new("history not found for version ID 999"),
		},
		{
			name:        "multi-source app with single-source history, no source index, present version ID",
			multiSource: true,
			history:     &struct{ matchesSourceType bool }{false},
			versionId:   new(int32(1)),
		},
		{
			name:        "multi-source app with single-source history, source index 1, no version ID",
			multiSource: true,
			sourceIndex: new(int32(1)),
			history:     &struct{ matchesSourceType bool }{false},
		},
		{
			name:                "multi-source app with single-source history, invalid source index, no version ID",
			multiSource:         true,
			sourceIndex:         new(int32(999)),
			history:             &struct{ matchesSourceType bool }{false},
			expectErrorContains: new("source index 999 not found"),
		},
		{
			name:        "multi-source app with single-source history, valid source index, present version ID",
			multiSource: true,
			sourceIndex: new(int32(0)),
			history:     &struct{ matchesSourceType bool }{false},
			versionId:   new(int32(1)),
		},
		{
			name:                "multi-source app with single-source history, source index 1, present version ID",
			multiSource:         true,
			sourceIndex:         new(int32(1)),
			history:             &struct{ matchesSourceType bool }{false},
			versionId:           new(int32(1)),
			expectErrorContains: new("source index 1 not found"),
		},
	}

	for _, tc := range testCases {
		tcc := tc
		t.Run(tcc.name, func(t *testing.T) {
			t.Parallel()

			app := singleSourceApp.DeepCopy()
			if tcc.multiSource {
				app = multiSourceApp.DeepCopy()
			}
			if tcc.history != nil {
				if tcc.history.matchesSourceType {
					if tcc.multiSource {
						app.Status.History = multiSourceHistory
					} else {
						app.Status.History = singleSourceHistory
					}
				} else {
					if tcc.multiSource {
						app.Status.History = singleSourceHistory
					} else {
						app.Status.History = multiSourceHistory
					}
				}
			}

			s := newTestAppServer(t, app)

			request := &application.RevisionMetadataQuery{
				Name:        new(app.Name),
				Revision:    new("HEAD"),
				SourceIndex: tcc.sourceIndex,
				VersionId:   tcc.versionId,
			}

			_, err := s.RevisionMetadata(t.Context(), request)
			if tcc.expectErrorContains != nil {
				require.ErrorContains(t, err, *tcc.expectErrorContains)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func Test_DeepCopyInformers(t *testing.T) {
	t.Parallel()

	namespace := "test-namespace"
	var ro []runtime.Object
	appOne := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "appOne"
		app.Namespace = namespace
		app.Spec = v1alpha1.ApplicationSpec{}
	})
	appTwo := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "appTwo"
		app.Namespace = namespace
		app.Spec = v1alpha1.ApplicationSpec{}
	})
	appThree := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "appThree"
		app.Namespace = namespace
		app.Spec = v1alpha1.ApplicationSpec{}
	})
	ro = append(ro, appOne, appTwo, appThree)
	appls := []v1alpha1.Application{*appOne, *appTwo, *appThree}

	appSetOne := &v1alpha1.ApplicationSet{
		Name: "appSetOne", Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{},
	}
	appSetTwo := &v1alpha1.ApplicationSet{
		Name: "appSetTwo", Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{},
	}
	appSetThree := &v1alpha1.ApplicationSet{
		Name: "appSetThree", Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{},
	}
	ro = append(ro, appSetOne, appSetTwo, appSetThree)
	appSets := []v1alpha1.ApplicationSet{*appSetOne, *appSetTwo, *appSetThree}

	appProjects := createAppProject("projOne", "projTwo", "projThree")
	for i := range appProjects {
		ro = append(ro, &appProjects[i])
	}

	s := newTestAppServer(t, ro...)

	appList, err := s.appclientset.ArgoprojV1alpha1().Applications(namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, appls, appList.Items)
	sAppList := appList.Items
	slices.SortFunc(sAppList, func(a, b v1alpha1.Application) int {
		return strings.Compare(a.Name, b.Name)
	})
	slices.SortFunc(appls, func(a, b v1alpha1.Application) int {
		return strings.Compare(a.Name, b.Name)
	})
	// ensure there is a deep copy
	for i := range appls {
		assert.NotSame(t, &appls[i], &sAppList[i])
		assert.NotSame(t, &appls[i].Spec, &sAppList[i].Spec)
		a, err := s.appclientset.ArgoprojV1alpha1().Applications(namespace).Get(t.Context(), sAppList[i].Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotSame(t, a, &sAppList[i])
	}

	appSetList, err := s.appclientset.ArgoprojV1alpha1().ApplicationSets(namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, appSets, appSetList.Items)
	sAppSetList := appSetList.Items
	slices.SortFunc(sAppSetList, func(a, b v1alpha1.ApplicationSet) int {
		return strings.Compare(a.Name, b.Name)
	})
	slices.SortFunc(appSets, func(a, b v1alpha1.ApplicationSet) int {
		return strings.Compare(a.Name, b.Name)
	})
	for i := range appSets {
		assert.NotSame(t, &appSets[i], &sAppSetList[i])
		assert.NotSame(t, &appSets[i].Spec, &sAppSetList[i].Spec)
		a, err := s.appclientset.ArgoprojV1alpha1().ApplicationSets(namespace).Get(t.Context(),
			sAppSetList[i].Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotSame(t, a, &sAppSetList[i])
	}

	projList, err := s.appclientset.ArgoprojV1alpha1().AppProjects("deep-copy-ns").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, appProjects, projList.Items)
	spList := projList.Items
	slices.SortFunc(spList, func(a, b v1alpha1.AppProject) int {
		return strings.Compare(a.Name, b.Name)
	})
	slices.SortFunc(appProjects, func(a, b v1alpha1.AppProject) int {
		return strings.Compare(a.Name, b.Name)
	})
	for i := range appProjects {
		assert.NotSame(t, &appProjects[i], &spList[i])
		assert.NotSame(t, &appProjects[i].Spec, &spList[i].Spec)
		p, err := s.appclientset.ArgoprojV1alpha1().AppProjects("deep-copy-ns").Get(t.Context(),
			spList[i].Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotSame(t, p, &spList[i])
	}
}

func TestServerSideDiff(t *testing.T) {
	// Create test projects (avoid "default" which is already created by newTestAppServerWithEnforcerConfigure)
	testProj := &v1alpha1.AppProject{
		Name: "test-project", Namespace: testNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
		},
	}

	forbiddenProj := &v1alpha1.AppProject{
		Name: "forbidden-project", Namespace: testNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
		},
	}

	// Create test applications that will exist in the server
	testApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "test-app"
		app.Namespace = testNamespace
		app.Spec.Project = "test-project"
	})

	forbiddenApp := newTestApp(func(app *v1alpha1.Application) {
		app.Name = "forbidden-app"
		app.Namespace = testNamespace
		app.Spec.Project = "forbidden-project"
	})

	appServer := newTestAppServer(t, testProj, forbiddenProj, testApp, forbiddenApp)

	t.Run("InputValidation", func(t *testing.T) {
		// Test missing application name
		query := &application.ApplicationServerSideDiffQuery{
			AppName:         new(""), // Empty name instead of nil
			AppNamespace:    new(testNamespace),
			Project:         new("test-project"),
			LiveResources:   []*v1alpha1.ResourceDiff{},
			TargetManifests: []string{},
		}

		_, err := appServer.ServerSideDiff(t.Context(), query)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")

		// Test nil application name
		queryNil := &application.ApplicationServerSideDiffQuery{
			AppName:         nil,
			AppNamespace:    new(testNamespace),
			Project:         new("test-project"),
			LiveResources:   []*v1alpha1.ResourceDiff{},
			TargetManifests: []string{},
		}

		_, err = appServer.ServerSideDiff(t.Context(), queryNil)
		assert.Error(t, err)
		// Should get an error when name is nil
	})

	t.Run("InvalidManifest", func(t *testing.T) {
		// Test error handling for malformed JSON in target manifests
		query := &application.ApplicationServerSideDiffQuery{
			AppName:         new("test-app"),
			AppNamespace:    new(testNamespace),
			Project:         new("test-project"),
			LiveResources:   []*v1alpha1.ResourceDiff{},
			TargetManifests: []string{`invalid json`},
		}

		_, err := appServer.ServerSideDiff(t.Context(), query)

		// Should return error for invalid JSON
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error unmarshaling target manifest")
	})

	t.Run("InvalidLiveState", func(t *testing.T) {
		// Test error handling for malformed JSON in live state
		liveResource := &v1alpha1.ResourceDiff{
			Group:       "apps",
			Kind:        "Deployment",
			Namespace:   "default",
			Name:        "test-deployment",
			LiveState:   `invalid json`,
			TargetState: "",
			Modified:    true,
		}

		query := &application.ApplicationServerSideDiffQuery{
			AppName:         new("test-app"),
			AppNamespace:    new(testNamespace),
			Project:         new("test-project"),
			LiveResources:   []*v1alpha1.ResourceDiff{liveResource},
			TargetManifests: []string{`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"test"}}`},
		}

		_, err := appServer.ServerSideDiff(t.Context(), query)

		// Should return error for invalid JSON in live state
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error unmarshaling live state")
	})

	t.Run("EmptyRequest", func(t *testing.T) {
		// Test with empty resources - should succeed without errors but no diffs
		query := &application.ApplicationServerSideDiffQuery{
			AppName:         new("test-app"),
			AppNamespace:    new(testNamespace),
			Project:         new("test-project"),
			LiveResources:   []*v1alpha1.ResourceDiff{},
			TargetManifests: []string{},
		}

		resp, err := appServer.ServerSideDiff(t.Context(), query)

		// Should succeed with empty response
		require.NoError(t, err)
		assert.NotNil(t, resp)
		assert.False(t, *resp.Modified)
		assert.Empty(t, resp.Items)
	})

	t.Run("MissingAppPermission", func(t *testing.T) {
		// Test RBAC enforcement
		query := &application.ApplicationServerSideDiffQuery{
			AppName:         new("nonexistent-app"),
			AppNamespace:    new(testNamespace),
			Project:         new("nonexistent-project"),
			LiveResources:   []*v1alpha1.ResourceDiff{},
			TargetManifests: []string{},
		}

		_, err := appServer.ServerSideDiff(t.Context(), query)

		// Should fail with permission error since nonexistent-app doesn't exist
		require.Error(t, err)
		assert.Contains(t, err.Error(), "application")
	})

	t.Run("LiveObjectPermissions", func(t *testing.T) {
		// Test that ServerSideDiff validates that live resources in the request
		// are part of the application's managed resources
		// Create an authorized ConfigMap that will be registered as managed
		authorizedConfigMap := &corev1.ConfigMap{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       "authorized-config",
			Namespace:  "default",
			Data: map[string]string{
				"key": "value",
			},
		}

		// Create app server with the authorized ConfigMap in managed resources
		appServerWithManagedResources := newTestAppServer(t, testProj, testApp)
		appServerWithManagedResources.cache = newCachedManagedResources(
			t,
			appServerWithManagedResources,
			testApp,
			kube.MustToUnstructured(authorizedConfigMap),
		)

		// Test 1: Attempt to diff with an unauthorized ConfigMap (different name)
		unauthorizedConfigMap := &corev1.ConfigMap{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       "unauthorized-config",
			Namespace:  "default",
			Data: map[string]string{
				"key": "value",
			},
		}

		unauthorizedJSON, err := json.Marshal(unauthorizedConfigMap)
		require.NoError(t, err)

		unauthorizedQuery := &application.ApplicationServerSideDiffQuery{
			AppName:      new(testApp.Name),
			AppNamespace: new(testApp.Namespace),
			Project:      new(testApp.Spec.Project),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "ConfigMap",
					Namespace: "default",
					Name:      "unauthorized-config",
					LiveState: string(unauthorizedJSON),
				},
			},
			TargetManifests: []string{string(unauthorizedJSON)},
		}

		_, err = appServerWithManagedResources.ServerSideDiff(t.Context(), unauthorizedQuery)

		// Should fail with PermissionDenied error
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied.String(), status.Code(err).String())
		assert.Equal(t, "/ConfigMap unauthorized-config not found as part of application test-app", status.Convert(err).Message())
	})

	t.Run("NewObjectsAreAllowed", func(t *testing.T) {
		// Test that ServerSideDiff does not check permissions for new objects (LiveState is empty/null)

		// Create an applier that will fail if called
		applierCalled := false
		mockApplier := &kubetest.MockKubeApplier{
			ApplyResourceFunc: func(_ context.Context, _ *unstructured.Unstructured, _ cmdutil.DryRunStrategy, _, _, _ bool, _ string) (string, error) {
				applierCalled = true
				return "", errors.New("applier should not be called for new objects")
			},
		}

		// Create mock kubectl that returns our custom applier
		mockKubectl := &kubetest.MockKubectlCmd{}
		mockKubectl.WithManageServerSideDiffDryRunFunc(func(_ *rest.Config) (diff.KubeApplier, func(), error) {
			return mockApplier, func() {}, nil
		})

		appServerWithMock := newTestAppServer(t, testProj, testApp)
		appServerWithMock.kubectl = mockKubectl

		// Create a new ConfigMap (no LiveState)
		newConfigMap := &corev1.ConfigMap{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       "new-config",
			Namespace:  "default",
			Data: map[string]string{
				"key": "value",
			},
		}
		newConfigJSON, err := json.Marshal(newConfigMap)
		require.NoError(t, err)

		// Query with new object (no LiveState)
		queryNewObjectEmpty := &application.ApplicationServerSideDiffQuery{
			AppName:      new(testApp.Name),
			AppNamespace: new(testApp.Namespace),
			Project:      new(testApp.Spec.Project),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "ConfigMap",
					Namespace: "default",
					Name:      "new-config",
					LiveState: "", // Empty LiveState indicates new object
				},
			},
			TargetManifests: []string{string(newConfigJSON)},
		}

		applierCalled = false
		resp, err := appServerWithMock.ServerSideDiff(t.Context(), queryNewObjectEmpty)

		// Should succeed without calling the applier
		require.NoError(t, err)
		assert.NotNil(t, resp)
		assert.False(t, applierCalled, "applier should not be called for new objects")

		// Also test with "null" LiveState
		queryNewObjectNull := &application.ApplicationServerSideDiffQuery{
			AppName:      new(testApp.Name),
			AppNamespace: new(testApp.Namespace),
			Project:      new(testApp.Spec.Project),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "ConfigMap",
					Namespace: "default",
					Name:      "new-config",
					LiveState: "null", // "null" also indicates new object
				},
			},
			TargetManifests: []string{string(newConfigJSON)},
		}

		applierCalled = false
		resp, err = appServerWithMock.ServerSideDiff(t.Context(), queryNewObjectNull)

		// Should succeed without calling the applier
		require.NoError(t, err)
		assert.NotNil(t, resp)
		// This MUST validate that the applier is NOT called for new objects during diff as well
		// Calling the applier for new objects would allow the caller to discover existing objects in the
		// clusters that are not part of the application's managed resources.
		assert.False(t, applierCalled, "applier should not be called for new objects with null LiveState")
	})

	t.Run("SecretMaskingNotBypassedBySpoofedLiveKind", func(t *testing.T) {
		// A caller with get access to the app must not be able to bypass Secret
		// data masking by pairing a spoofed non-Secret liveResources[i].Kind with a
		// Secret target manifest. The masking decision must key off the server's own
		// parsed target/live objects, not the caller-supplied kind/group envelope.

		// Register a decoy ConfigMap as managed so the spoofed live entry passes the
		// managed-resources membership check.
		decoyConfigMap := &corev1.ConfigMap{
			APIVersion: "v1", Kind: "ConfigMap",
			Name: "decoy-config", Namespace: "default",
			Data: map[string]string{"key": "value"},
		}
		decoyJSON, err := json.Marshal(decoyConfigMap)
		require.NoError(t, err)

		// The dry-run returns a real Secret (with sensitive data) as the predicted
		// live state, simulating a server-side apply of the Secret target manifest.
		const leakedSecret = "czNjcjN0LWxlYWtlZA==" // base64("s3cr3t-leaked")
		predictedSecret := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"real-secret","namespace":"default"},"type":"Opaque","data":{"password":"` + leakedSecret + `"}}`
		mockApplier := &kubetest.MockKubeApplier{
			ApplyResourceFunc: func(_ context.Context, _ *unstructured.Unstructured, _ cmdutil.DryRunStrategy, _, _, _ bool, _ string) (string, error) {
				return predictedSecret, nil
			},
		}
		mockKubectl := &kubetest.MockKubectlCmd{}
		mockKubectl.WithManageServerSideDiffDryRunFunc(func(_ *rest.Config) (diff.KubeApplier, func(), error) {
			return mockApplier, func() {}, nil
		})

		// Skip webhook-mutation removal (which would require managedFields on the
		// mock dry-run result); this test is about masking, not webhook handling.
		spoofApp := newTestApp(func(app *v1alpha1.Application) {
			app.Name = "spoof-app"
			app.Namespace = testNamespace
			app.Spec.Project = "test-project"
			app.Annotations = map[string]string{
				"argocd.argoproj.io/compare-options": "IncludeMutationWebhook=true",
			}
		})

		appServerSpoof := newTestAppServer(t, testProj, spoofApp)
		appServerSpoof.kubectl = mockKubectl
		appServerSpoof.cache = newCachedManagedResources(t, appServerSpoof, spoofApp, kube.MustToUnstructured(decoyConfigMap))

		// Target manifest is a real Secret, but liveResources[0].Kind is spoofed as
		// ConfigMap to try to skip Secret masking.
		targetSecret := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"real-secret","namespace":"default"},"type":"Opaque","data":{"password":"` + leakedSecret + `"}}`
		query := &application.ApplicationServerSideDiffQuery{
			AppName:      new(spoofApp.Name),
			AppNamespace: new(spoofApp.Namespace),
			Project:      new(spoofApp.Spec.Project),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "ConfigMap", // spoofed - target is actually a Secret
					Namespace: "default",
					Name:      "decoy-config",
					LiveState: string(decoyJSON),
				},
			},
			TargetManifests: []string{targetSecret},
		}

		resp, err := appServerSpoof.ServerSideDiff(t.Context(), query)
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)

		assert.NotContains(t, resp.Items[0].TargetState, leakedSecret,
			"raw secret data from the dry-run must not leak into TargetState even when liveResources[i].Kind is spoofed")
		assert.NotContains(t, resp.Items[0].LiveState, leakedSecret,
			"raw secret data from the dry-run must not leak into LiveState even when liveResources[i].Kind is spoofed")
	})

	t.Run("NonSecretIsNotMasked", func(t *testing.T) {
		// Guard against over-masking: a genuine ConfigMap on both sides must have its
		// data returned unmasked. The fix keys masking off the real parsed GVK, so
		// non-Secret resources must be unaffected.
		configMap := &corev1.ConfigMap{
			APIVersion: "v1", Kind: "ConfigMap",
			Name: "plain-config", Namespace: "default",
			Data: map[string]string{"key": "not-a-secret"},
		}
		configJSON, err := json.Marshal(configMap)
		require.NoError(t, err)

		predictedConfig := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"plain-config","namespace":"default"},"data":{"key":"not-a-secret"}}`
		mockApplier := &kubetest.MockKubeApplier{
			ApplyResourceFunc: func(_ context.Context, _ *unstructured.Unstructured, _ cmdutil.DryRunStrategy, _, _, _ bool, _ string) (string, error) {
				return predictedConfig, nil
			},
		}
		mockKubectl := &kubetest.MockKubectlCmd{}
		mockKubectl.WithManageServerSideDiffDryRunFunc(func(_ *rest.Config) (diff.KubeApplier, func(), error) {
			return mockApplier, func() {}, nil
		})

		plainApp := newTestApp(func(app *v1alpha1.Application) {
			app.Name = "plain-app"
			app.Namespace = testNamespace
			app.Spec.Project = "test-project"
			app.Annotations = map[string]string{
				"argocd.argoproj.io/compare-options": "IncludeMutationWebhook=true",
			}
		})

		appServerPlain := newTestAppServer(t, testProj, plainApp)
		appServerPlain.kubectl = mockKubectl
		appServerPlain.cache = newCachedManagedResources(t, appServerPlain, plainApp, kube.MustToUnstructured(configMap))

		query := &application.ApplicationServerSideDiffQuery{
			AppName:      new(plainApp.Name),
			AppNamespace: new(plainApp.Namespace),
			Project:      new(plainApp.Spec.Project),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "ConfigMap",
					Namespace: "default",
					Name:      "plain-config",
					LiveState: string(configJSON),
				},
			},
			TargetManifests: []string{predictedConfig},
		}

		resp, err := appServerPlain.ServerSideDiff(t.Context(), query)
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)

		assert.Contains(t, resp.Items[0].TargetState, "not-a-secret",
			"ConfigMap data must not be masked")
	})

	t.Run("LiveObjectConsistency", func(t *testing.T) {
		// Test that ServerSideDiff validates that the JSON object in LiveState
		// matches the Group, Kind, Namespace, Name fields of the ResourceDiff

		// Test 1: Name mismatch
		configMapCorrect := &corev1.ConfigMap{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       "correct-name",
			Namespace:  "default",
			Data: map[string]string{
				"key": "value",
			},
		}
		correctJSON, err := json.Marshal(configMapCorrect)
		require.NoError(t, err)

		queryNameMismatch := &application.ApplicationServerSideDiffQuery{
			AppName:      new("test-app"),
			AppNamespace: new(testNamespace),
			Project:      new("test-project"),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "ConfigMap",
					Namespace: "default",
					Name:      "wrong-name", // Name doesn't match JSON
					LiveState: string(correctJSON),
				},
			},
			TargetManifests: []string{string(correctJSON)},
		}

		_, err = appServer.ServerSideDiff(t.Context(), queryNameMismatch)
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, "name mismatch: expected wrong-name, got correct-name for live resource /ConfigMap/wrong-name", status.Convert(err).Message())

		// Test 2: Namespace mismatch
		queryNamespaceMismatch := &application.ApplicationServerSideDiffQuery{
			AppName:      new("test-app"),
			AppNamespace: new(testNamespace),
			Project:      new("test-project"),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "ConfigMap",
					Namespace: "kube-system", // Namespace doesn't match JSON
					Name:      "correct-name",
					LiveState: string(correctJSON),
				},
			},
			TargetManifests: []string{string(correctJSON)},
		}

		_, err = appServer.ServerSideDiff(t.Context(), queryNamespaceMismatch)
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, "namespace mismatch: expected kube-system, got default for live resource /ConfigMap/correct-name", status.Convert(err).Message())

		// Test 3: Kind mismatch
		queryKindMismatch := &application.ApplicationServerSideDiffQuery{
			AppName:      new("test-app"),
			AppNamespace: new(testNamespace),
			Project:      new("test-project"),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "",
					Kind:      "Secret", // Kind doesn't match JSON (ConfigMap)
					Namespace: "default",
					Name:      "correct-name",
					LiveState: string(correctJSON),
				},
			},
			TargetManifests: []string{string(correctJSON)},
		}

		_, err = appServer.ServerSideDiff(t.Context(), queryKindMismatch)
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, "kind mismatch: expected Secret, got ConfigMap for live resource /Secret/correct-name", status.Convert(err).Message())

		// Test 4: Group mismatch
		deploymentCorrect := &appsv1.Deployment{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
			Name:       "test-deployment",
			Namespace:  "default",
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": "test"},
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{"app": "test"},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test",
								Image: "nginx",
							},
						},
					},
				},
			},
		}
		deploymentJSON, err := json.Marshal(deploymentCorrect)
		require.NoError(t, err)

		queryGroupMismatch := &application.ApplicationServerSideDiffQuery{
			AppName:      new("test-app"),
			AppNamespace: new(testNamespace),
			Project:      new("test-project"),
			LiveResources: []*v1alpha1.ResourceDiff{
				{
					Group:     "batch", // Group doesn't match JSON (apps)
					Kind:      "Deployment",
					Namespace: "default",
					Name:      "test-deployment",
					LiveState: string(deploymentJSON),
				},
			},
			TargetManifests: []string{string(deploymentJSON)},
		}

		_, err = appServer.ServerSideDiff(t.Context(), queryGroupMismatch)
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, "group mismatch: expected batch, got apps for live resource batch/Deployment/test-deployment", status.Convert(err).Message())
	})
}

// TestTerminateOperationWithConflicts tests that TerminateOperation properly handles
// concurrent update conflicts by retrying with the fresh application object.
//
// This test reproduces a bug where the retry loop discards the fresh app object
// fetched from Get(), causing all retries to fail with stale resource versions.
func TestTerminateOperationWithConflicts(t *testing.T) {
	testApp := newTestApp()
	testApp.ResourceVersion = "1"
	testApp.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{},
	}
	testApp.Status.OperationState = &v1alpha1.OperationState{
		Operation: *testApp.Operation,
		Phase:     synccommon.OperationRunning,
	}

	appServer := newTestAppServer(t, testApp)
	ctx := t.Context()

	// Get the fake clientset from the deepCopy wrapper
	fakeAppCs := appServer.appclientset.(*deepCopyAppClientset).GetUnderlyingClientSet().(*apps.Clientset)

	getCallCount := 0
	updateCallCount := 0

	// Remove default reactors and add our custom ones
	fakeAppCs.ReactionChain = nil

	// Mock Get to return original version first, then fresh version
	fakeAppCs.AddReactor("get", "applications", func(_ kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		getCallCount++
		freshApp := testApp.DeepCopy()
		if getCallCount == 1 {
			// First Get (for initialization) returns original version
			freshApp.ResourceVersion = "1"
		} else {
			// Subsequent Gets (during retry) return fresh version
			freshApp.ResourceVersion = "2"
		}
		return true, freshApp, nil
	})

	// Mock Update to return conflict on first call, success on second
	fakeAppCs.AddReactor("update", "applications", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		updateCallCount++
		updateAction := action.(kubetesting.UpdateAction)
		app := updateAction.GetObject().(*v1alpha1.Application)

		// First call (with original resource version): return conflict
		if app.ResourceVersion == "1" {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: "argoproj.io", Resource: "applications"},
				app.Name,
				errors.New("the object has been modified"),
			)
		}

		// Second call (with refreshed resource version from Get): return success
		updatedApp := app.DeepCopy()
		return true, updatedApp, nil
	})

	// Attempt to terminate the operation
	_, err := appServer.TerminateOperation(ctx, &application.OperationTerminateRequest{
		Name: new(testApp.Name),
	})

	// Should succeed after retrying with the fresh app
	require.NoError(t, err)
	assert.GreaterOrEqual(t, updateCallCount, 2, "Update should be called at least twice (once with conflict, once with success)")
}

// conflictReactors replaces the fake Application clientset's reactors so that Update fails with a conflict for the
// first `conflicts` calls (or always, if conflicts < 0), and then fails with updateErr (if set) or succeeds.
type conflictReactors struct {
	getCalls int
	// updatedVersions records the resourceVersion of each object passed to Update.
	updatedVersions []string
}

func installConflictReactors(t *testing.T, appServer *Server, testApp *v1alpha1.Application, conflicts int, updateErr error) *conflictReactors {
	t.Helper()
	r := &conflictReactors{}
	fakeAppCs := appServer.appclientset.(*deepCopyAppClientset).GetUnderlyingClientSet().(*apps.Clientset)
	fakeAppCs.ReactionChain = nil
	fakeAppCs.AddReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
		r.getCalls++
		fresh := testApp.DeepCopy()
		// Every Get returns a newer version than the one before.
		fresh.ResourceVersion = strconv.Itoa(r.getCalls + 1)
		return true, fresh, nil
	})
	fakeAppCs.AddReactor("update", "applications", func(action kubetesting.Action) (bool, runtime.Object, error) {
		obj := action.(kubetesting.UpdateAction).GetObject().(*v1alpha1.Application)
		r.updatedVersions = append(r.updatedVersions, obj.ResourceVersion)
		if conflicts < 0 || len(r.updatedVersions) <= conflicts {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "applications"}, obj.Name, errors.New("the object has been modified"))
		}
		if updateErr != nil {
			return true, nil, updateErr
		}
		res := obj.DeepCopy()
		// An unparsable resourceVersion makes waitSync return quickly instead of waiting for the informer.
		res.ResourceVersion = ""
		return true, res, nil
	})
	return r
}

func TestUpdateAppRetryOnConflict(t *testing.T) {
	newTestAppWithVersion := func() *v1alpha1.Application {
		a := newTestApp()
		a.ResourceVersion = "1"
		a.Labels = map[string]string{"existing": "label"}
		return a
	}
	newDesiredApp := func(base *v1alpha1.Application) *v1alpha1.Application {
		desired := base.DeepCopy()
		desired.Spec.Destination.Namespace = "updated-namespace"
		desired.Labels = map[string]string{"new": "label"}
		return desired
	}

	t.Run("no conflict does not refetch", func(t *testing.T) {
		testApp := newTestAppWithVersion()
		appServer := newTestAppServer(t, testApp)
		r := installConflictReactors(t, appServer, testApp, 0, nil)

		res, err := appServer.updateApp(t.Context(), testApp.DeepCopy(), newDesiredApp(testApp), true)
		require.NoError(t, err)
		assert.Equal(t, 0, r.getCalls, "the first attempt should use the application passed in by the caller")
		assert.Equal(t, []string{"1"}, r.updatedVersions)
		assert.Equal(t, "updated-namespace", res.Spec.Destination.Namespace)
		assert.Equal(t, map[string]string{"new": "label"}, res.Labels)
	})

	t.Run("conflict retries with fresh application", func(t *testing.T) {
		testApp := newTestAppWithVersion()
		appServer := newTestAppServer(t, testApp)
		r := installConflictReactors(t, appServer, testApp, 2, nil)

		res, err := appServer.updateApp(t.Context(), testApp.DeepCopy(), newDesiredApp(testApp), false)
		require.NoError(t, err)
		assert.Equal(t, 2, r.getCalls)
		assert.Equal(t, []string{"1", "2", "3"}, r.updatedVersions, "each retry should update the most recently fetched version")
		assert.Equal(t, "updated-namespace", res.Spec.Destination.Namespace)
		assert.Equal(t, map[string]string{"new": "label"}, res.Labels)
	})

	t.Run("too many conflicts", func(t *testing.T) {
		testApp := newTestAppWithVersion()
		appServer := newTestAppServer(t, testApp)
		r := installConflictReactors(t, appServer, testApp, -1, nil)

		_, err := appServer.updateApp(t.Context(), testApp.DeepCopy(), newDesiredApp(testApp), true)
		require.Error(t, err)
		assert.Equal(t, codes.Internal, status.Code(err))
		assert.Equal(t, "Failed to update application. Too many conflicts", status.Convert(err).Message())
		assert.Len(t, r.updatedVersions, appUpdateBackoff.Steps)
	})

	t.Run("non-conflict error is not retried", func(t *testing.T) {
		testApp := newTestAppWithVersion()
		appServer := newTestAppServer(t, testApp)
		forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "argoproj.io", Resource: "applications"}, testApp.Name, errors.New("nope"))
		r := installConflictReactors(t, appServer, testApp, 0, forbidden)

		_, err := appServer.updateApp(t.Context(), testApp.DeepCopy(), newDesiredApp(testApp), true)
		require.Error(t, err)
		assert.True(t, apierrors.IsForbidden(err), "the Kubernetes error should remain detectable after wrapping: %v", err)
		assert.Contains(t, err.Error(), "error updating application")
		assert.Len(t, r.updatedVersions, 1)
		assert.Equal(t, 0, r.getCalls)
	})
}

func TestTerminateOperationRetryOnConflict(t *testing.T) {
	newRunningApp := func() *v1alpha1.Application {
		a := newTestApp()
		a.Operation = &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}
		a.Status.OperationState = &v1alpha1.OperationState{Operation: *a.Operation, Phase: synccommon.OperationRunning}
		return a
	}

	t.Run("conflict retries with fresh application", func(t *testing.T) {
		testApp := newRunningApp()
		appServer := newTestAppServer(t, testApp)
		r := installConflictReactors(t, appServer, testApp, 1, nil)

		_, err := appServer.TerminateOperation(t.Context(), &application.OperationTerminateRequest{Name: new(testApp.Name)})
		require.NoError(t, err)
		// The first Get is the initial lookup (resourceVersion 2); the second is the refetch after the conflict.
		assert.Equal(t, 2, r.getCalls)
		assert.Equal(t, []string{"2", "3"}, r.updatedVersions)
	})

	t.Run("too many conflicts", func(t *testing.T) {
		testApp := newRunningApp()
		appServer := newTestAppServer(t, testApp)
		r := installConflictReactors(t, appServer, testApp, -1, nil)

		_, err := appServer.TerminateOperation(t.Context(), &application.OperationTerminateRequest{Name: new(testApp.Name)})
		require.Error(t, err)
		assert.Equal(t, codes.Internal, status.Code(err))
		assert.Equal(t, "Failed to terminate app. Too many conflicts", status.Convert(err).Message())
		assert.Len(t, r.updatedVersions, appUpdateBackoff.Steps)
	})

	t.Run("no operation in progress", func(t *testing.T) {
		testApp := newTestApp()
		appServer := newTestAppServer(t, testApp)
		r := installConflictReactors(t, appServer, testApp, 0, nil)

		_, err := appServer.TerminateOperation(t.Context(), &application.OperationTerminateRequest{Name: new(testApp.Name)})
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, "Unable to terminate operation. No operation is in progress", status.Convert(err).Message())
		assert.Empty(t, r.updatedVersions)
	})

	t.Run("operation finishes while retrying", func(t *testing.T) {
		testApp := newRunningApp()
		appServer := newTestAppServer(t, testApp)
		r := installConflictReactors(t, appServer, testApp, 1, nil)
		// After the initial lookup, the controller has completed the operation.
		fakeAppCs := appServer.appclientset.(*deepCopyAppClientset).GetUnderlyingClientSet().(*apps.Clientset)
		fakeAppCs.PrependReactor("get", "applications", func(_ kubetesting.Action) (bool, runtime.Object, error) {
			if r.getCalls == 0 {
				return false, nil, nil // fall through to the default reactor for the initial lookup
			}
			r.getCalls++
			done := testApp.DeepCopy()
			done.ResourceVersion = "99"
			done.Operation = nil
			return true, done, nil
		})

		_, err := appServer.TerminateOperation(t.Context(), &application.OperationTerminateRequest{Name: new(testApp.Name)})
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, "Unable to terminate operation. No operation is in progress", status.Convert(err).Message())
		assert.Len(t, r.updatedVersions, 1)
	})
}

func TestGetApplicationClusterConfig(t *testing.T) {
	t.Run("ImpersonationDisabled", func(t *testing.T) {
		app := newTestApp()
		appServer := newTestAppServer(t, app)

		project := &v1alpha1.AppProject{
			Name: "default", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			},
		}

		config, err := appServer.getApplicationClusterConfig(t.Context(), app, project)
		require.NoError(t, err)
		assert.Empty(t, config.Impersonate.UserName)
	})

	t.Run("ImpersonationEnabledWithMatch", func(t *testing.T) {
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}

		projWithSA := &v1alpha1.AppProject{
			Name: "proj-impersonate", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				DestinationServiceAccounts: []v1alpha1.ApplicationDestinationServiceAccount{
					{
						Server:                "https://cluster-api.example.com",
						Namespace:             test.FakeDestNamespace,
						DefaultServiceAccount: "test-sa",
					},
				},
			},
		}

		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Project = "proj-impersonate"
		})

		appServer := newTestAppServerWithEnforcerConfigure(t, f,
			map[string]string{"application.sync.impersonation.enabled": "true"},
			app, projWithSA,
		)

		config, err := appServer.getApplicationClusterConfig(t.Context(), app, projWithSA)
		require.NoError(t, err)
		assert.Equal(t, "system:serviceaccount:"+test.FakeDestNamespace+":test-sa", config.Impersonate.UserName)
	})

	t.Run("ImpersonationEnabledWithNoMatch", func(t *testing.T) {
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}

		app := newTestApp()
		appServer := newTestAppServerWithEnforcerConfigure(t, f,
			map[string]string{"application.sync.impersonation.enabled": "true"},
			app,
		)

		// "default" project has no DestinationServiceAccounts
		project := &v1alpha1.AppProject{
			Name: "default", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			},
		}

		config, err := appServer.getApplicationClusterConfig(t.Context(), app, project)
		assert.Nil(t, config)
		assert.ErrorContains(t, err, "no matching service account found")
	})

	t.Run("ImpersonationEnabledWithNoMatchEnforcementDisabled", func(t *testing.T) {
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}

		app := newTestApp()
		appServer := newTestAppServerWithEnforcerConfigure(t, f,
			map[string]string{
				"application.sync.impersonation.enabled":  "true",
				"application.sync.impersonation.enforced": "false",
			},
			app,
		)

		// "default" project has no DestinationServiceAccounts
		project := &v1alpha1.AppProject{
			Name: "default", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			},
		}

		config, err := appServer.getApplicationClusterConfig(t.Context(), app, project)
		require.NoError(t, err)
		assert.NotNil(t, config)
		// Should not have impersonation set (uses controller SA)
		assert.Empty(t, config.Impersonate.UserName)
	})

	t.Run("ImpersonationEnabledWithMatchEnforcementDisabled", func(t *testing.T) {
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:admin")
		}

		projWithSA := &v1alpha1.AppProject{
			Name: "proj-impersonate", Namespace: "default",
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				DestinationServiceAccounts: []v1alpha1.ApplicationDestinationServiceAccount{
					{
						Server:                "https://cluster-api.example.com",
						Namespace:             test.FakeDestNamespace,
						DefaultServiceAccount: "test-sa",
					},
				},
			},
		}

		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Project = "proj-impersonate"
		})

		appServer := newTestAppServerWithEnforcerConfigure(t, f,
			map[string]string{
				"application.sync.impersonation.enabled":  "true",
				"application.sync.impersonation.enforced": "false",
			},
			app, projWithSA,
		)

		config, err := appServer.getApplicationClusterConfig(t.Context(), app, projWithSA)
		require.NoError(t, err)
		// Should use impersonation since SA is configured
		assert.Equal(t, "system:serviceaccount:"+test.FakeDestNamespace+":test-sa", config.Impersonate.UserName)
	})
}

func TestGetUnstructuredLiveResourceOrAppWithImpersonation(t *testing.T) {
	f := func(enf *rbac.Enforcer) {
		_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
		enf.SetDefaultRole("role:admin")
	}

	projWithSA := &v1alpha1.AppProject{
		Name: "proj-impersonate", Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			DestinationServiceAccounts: []v1alpha1.ApplicationDestinationServiceAccount{
				{
					Server:                "https://cluster-api.example.com",
					Namespace:             test.FakeDestNamespace,
					DefaultServiceAccount: "test-sa",
				},
			},
		},
	}

	app := newTestApp(func(a *v1alpha1.Application) {
		a.Spec.Project = "proj-impersonate"
	})

	appServer := newTestAppServerWithEnforcerConfigure(t, f,
		map[string]string{"application.sync.impersonation.enabled": "true"},
		app, projWithSA,
	)

	appName := app.Name
	group := "argoproj.io"
	kind := "Application"
	project := "proj-impersonate"

	_, _, _, config, err := appServer.getUnstructuredLiveResourceOrApp(t.Context(), rbac.ActionGet, &application.ApplicationResourceRequest{
		Name:         &appName,
		ResourceName: &appName,
		Group:        &group,
		Kind:         &kind,
		Project:      &project,
	})
	require.NoError(t, err)
	assert.Equal(t, "system:serviceaccount:"+test.FakeDestNamespace+":test-sa", config.Impersonate.UserName)
}

func TestRollbackRBACPermissions(t *testing.T) {
	newTestAppWithRollbackHistory := func() *v1alpha1.Application {
		app := newTestApp()
		app.Spec.Project = "default"
		app.Status.History = []v1alpha1.RevisionHistory{{
			ID:        1,
			Revision:  "abc",
			Revisions: []string{"abc"},
			Source:    *app.Spec.Source.DeepCopy(),
			Sources:   []v1alpha1.ApplicationSource{*app.Spec.Source.DeepCopy()},
		}}
		return app
	}

	setupServer := func(t *testing.T, testApp *v1alpha1.Application, rollbackEnforce bool) *Server {
		t.Helper()
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:readonly")
		}
		additionalConfig := map[string]string{}
		if rollbackEnforce {
			additionalConfig["server.rbac.rollback.enforce.enable"] = "true"
		}
		return newTestAppServerWithEnforcerConfigure(t, f, additionalConfig, testApp)
	}

	t.Run("rollback permission allows rollback when feature flag enabled", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		appServer := setupServer(t, testApp, true)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "user1"})
		require.NoError(t, appServer.enf.SetUserPolicy("p, user1, applications, rollback, default/test-app, allow"))

		updatedApp, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.NoError(t, err)
		assert.NotNil(t, updatedApp.Operation)
	})

	t.Run("rollback permission denied without sync when feature flag disabled", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		appServer := setupServer(t, testApp, false)
		// flag=false (default): server checks sync, not rollback

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "user1"})
		require.NoError(t, appServer.enf.SetUserPolicy("p, user1, applications, rollback, default/test-app, allow"))

		_, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
	})

	t.Run("sync permission allows rollback for backwards compatibility", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		appServer := setupServer(t, testApp, false)
		// flag=false (default): sync permission is sufficient for rollback

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "user1"})
		require.NoError(t, appServer.enf.SetUserPolicy("p, user1, applications, sync, default/test-app, allow"))

		updatedApp, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.NoError(t, err)
		assert.NotNil(t, updatedApp.Operation)
	})

	t.Run("rollback denied when feature flag enabled and only sync granted", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		appServer := setupServer(t, testApp, true)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "user1"})
		// user has sync but NOT rollback — with flag enabled, rollback is required
		require.NoError(t, appServer.enf.SetUserPolicy("p, user1, applications, sync, default/test-app, allow"))

		_, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
	})

	t.Run("no rollback or sync permission is denied", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		appServer := setupServer(t, testApp, true)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "user1"})
		require.NoError(t, appServer.enf.SetUserPolicy("p, user1, applications, get, default/test-app, allow"))

		_, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
	})
}

func TestRollbackRBACPermissions_ProjectScoped(t *testing.T) {
	const projName = "rollback-proj"

	newTestAppWithRollbackHistory := func() *v1alpha1.Application {
		app := newTestApp()
		app.Spec.Project = projName
		app.Status.History = []v1alpha1.RevisionHistory{{
			ID:        1,
			Revision:  "abc",
			Revisions: []string{"abc"},
			Source:    *app.Spec.Source.DeepCopy(),
			Sources:   []v1alpha1.ApplicationSource{*app.Spec.Source.DeepCopy()},
		}}
		return app
	}

	newProjectWithRole := func(roleName string, policies []string) *v1alpha1.AppProject {
		return &v1alpha1.AppProject{
			Name: projName, Namespace: testNamespace,
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:  []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				Roles: []v1alpha1.ProjectRole{
					{Name: roleName, Policies: policies},
				},
			},
		}
	}

	setupServer := func(t *testing.T, testApp *v1alpha1.Application, proj *v1alpha1.AppProject, rollbackEnforce bool) *Server {
		t.Helper()
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:readonly")
		}
		additionalConfig := map[string]string{}
		if rollbackEnforce {
			additionalConfig["server.rbac.rollback.enforce.enable"] = "true"
		}
		return newTestAppServerWithEnforcerConfigure(t, f, additionalConfig, testApp, proj)
	}

	t.Run("project-scoped rollback policy allows rollback when feature flag enabled", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		proj := newProjectWithRole("rollback-role", []string{
			"p, proj:rollback-proj:rollback-role, applications, rollback, rollback-proj/test-app, allow",
		})
		appServer := setupServer(t, testApp, proj, true)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "proj:rollback-proj:rollback-role"})

		updatedApp, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.NoError(t, err)
		assert.NotNil(t, updatedApp.Operation)
	})

	t.Run("project-scoped rollback policy denied without sync when feature flag disabled", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		proj := newProjectWithRole("rollback-role", []string{
			"p, proj:rollback-proj:rollback-role, applications, rollback, rollback-proj/test-app, allow",
		})
		appServer := setupServer(t, testApp, proj, false)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "proj:rollback-proj:rollback-role"})

		_, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
	})

	t.Run("project-scoped sync policy allows rollback for backwards compatibility", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		proj := newProjectWithRole("sync-role", []string{
			"p, proj:rollback-proj:sync-role, applications, sync, rollback-proj/test-app, allow",
		})
		appServer := setupServer(t, testApp, proj, false)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "proj:rollback-proj:sync-role"})

		updatedApp, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.NoError(t, err)
		assert.NotNil(t, updatedApp.Operation)
	})

	t.Run("project-scoped rollback denied when feature flag enabled and only sync granted", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		proj := newProjectWithRole("sync-role", []string{
			"p, proj:rollback-proj:sync-role, applications, sync, rollback-proj/test-app, allow",
		})
		appServer := setupServer(t, testApp, proj, true)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "proj:rollback-proj:sync-role"})

		_, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
	})

	t.Run("project-scoped no rollback or sync permission is denied", func(t *testing.T) {
		testApp := newTestAppWithRollbackHistory()
		proj := newProjectWithRole("readonly-role", []string{
			"p, proj:rollback-proj:readonly-role, applications, get, rollback-proj/test-app, allow",
		})
		appServer := setupServer(t, testApp, proj, true)

		//nolint:staticcheck
		userCtx := context.WithValue(t.Context(), "claims", &jwt.MapClaims{"sub": "proj:rollback-proj:readonly-role"})

		_, err := appServer.Rollback(userCtx, &application.ApplicationRollbackRequest{
			Name: &testApp.Name,
			Id:   new(int64(1)),
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
	})
}

// Watch infers the health of the application's resources from the resource tree only when the
// caller's field selection keeps status.resources.
func TestWatchInfersResourceHealthOnlyWhenResourcesSelected(t *testing.T) {
	testApp := newTestApp(func(app *v1alpha1.Application) {
		app.Status.ResourceHealthSource = v1alpha1.ResourceHealthLocationAppTree
		app.Status.Resources = []v1alpha1.ResourceStatus{{Group: "apps", Kind: "Deployment", Name: "guestbook", Namespace: "default"}}
	})
	appServer := newTestAppServer(t, testApp)
	// Only the initial listing should send an event, whichever of it and the cancellation Watch sees first.
	appServer.appBroadcaster = broadcasterMock{}
	cacheClient := &countingCacheClient{InMemoryCache: cache.NewInMemoryCache(time.Hour)}
	appStateCache := appstate.NewCache(cache.NewCache(cacheClient), time.Minute)
	require.NoError(t, appStateCache.SetAppResourcesTree(testApp.Name, &v1alpha1.ApplicationTree{Nodes: []v1alpha1.ResourceNode{{
		Group: "apps", Kind: "Deployment", Name: "guestbook", Namespace: "default",
		Health: &v1alpha1.HealthStatus{Status: health.HealthStatusDegraded},
	}}}))
	appServer.cache = servercache.NewCache(appStateCache, time.Minute, time.Minute)

	watch := func(fields *string) v1alpha1.Application {
		t.Helper()
		cacheClient.gets = 0
		ctx, cancel := context.WithCancel(context.Background())
		// Cancel immediately so Watch returns after the initial ADDED events.
		cancel()
		ws := &mockApplicationWatchServer{ctx: ctx}
		require.NoError(t, appServer.Watch(&application.ApplicationQuery{Fields: fields}, ws))
		require.Len(t, ws.sent, 1)
		return ws.sent[0].Application
	}

	for _, fields := range []*string{
		nil,
		ptr.To("result.type,result.application.metadata.name,result.application.status.resources"),
		ptr.To("result.type,result.application.status"),
	} {
		app := watch(fields)
		require.Len(t, app.Status.Resources, 1)
		require.NotNil(t, app.Status.Resources[0].Health, fields)
		assert.Equal(t, health.HealthStatusDegraded, app.Status.Resources[0].Health.Status)
	}
	app := watch(ptr.To("result.type,result.application.metadata.name,result.application.status.health"))
	assert.Empty(t, app.Status.Resources)
	assert.Zero(t, cacheClient.gets, "Watch read the resource tree for a selection without status.resources")
}

// countingCacheClient counts the reads of an in-memory cache.
type countingCacheClient struct {
	*cache.InMemoryCache
	gets int
}

func (c *countingCacheClient) Get(key string, obj any) error {
	c.gets++
	return c.InMemoryCache.Get(key, obj)
}

const secondGitRepoURL = "https://github.com/other/repo.git"

type repositoryFailingDB struct {
	db.ArgoDB
	err error
}

func (d *repositoryFailingDB) GetRepository(_ context.Context, _, _ string) (*v1alpha1.Repository, error) {
	return nil, d.err
}

func getBaseInspectAppProject(name string) *v1alpha1.AppProject {
	return &v1alpha1.AppProject{
		Name:      name,
		Namespace: testNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
		},
	}
}

func getGpgAppProject(name string, policies ...*v1alpha1.SourceIntegrityGitPolicy) *v1alpha1.AppProject {
	proj := getBaseInspectAppProject(name)
	proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{
		Git: &v1alpha1.SourceIntegrityGit{Policies: policies},
	}
	return proj
}

func getGpgGitPolicy(repoGlob string, mode v1alpha1.SourceIntegrityGitPolicyGPGMode, keys ...string) *v1alpha1.SourceIntegrityGitPolicy {
	return &v1alpha1.SourceIntegrityGitPolicy{
		Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: repoGlob}},
		GPG:   &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: mode, Keys: keys},
	}
}

func getGitInspectApplicationSource(repoURL, revision string) v1alpha1.ApplicationSource {
	return v1alpha1.ApplicationSource{
		RepoURL:        repoURL,
		Path:           "some/path",
		TargetRevision: revision,
	}
}

func getInspectGitQuery(app *v1alpha1.Application) *application.InspectGitSourceIntegrityQuery {
	return &application.InspectGitSourceIntegrityQuery{
		Name:    &app.Name,
		Project: &app.Spec.Project,
	}
}

func newInspectGitAppServer(t *testing.T, proj *v1alpha1.AppProject, app *v1alpha1.Application, mockRepo apiclient.RepoServerServiceClient) *Server {
	t.Helper()
	app.Spec.Project = proj.Name
	appServer := newTestAppServer(t, app, proj)
	if mockRepo != nil {
		appServer.repoClientset = &mocks.Clientset{RepoServerServiceClient: mockRepo}
	}
	return appServer
}

func getSampleInspectGitRepoResponse() *apiclient.InspectGitSourceIntegrityResponse {
	return &apiclient.InspectGitSourceIntegrityResponse{
		ResolvedRevision: "resolved-sha-123",
		Commits: []*apiclient.GitCommitInfo{{
			Revision:           "bad-commit-sha",
			Author:             "Jane Doe <jdoe@example.com>",
			Date:               "Fri Oct 31 14:42:39 2025 +0100",
			Subject:            "bad commit",
			KeyId:              "EXPIRED",
			VerificationResult: "signed with expired key (key_id=EXPIRED)",
		}},
	}
}

func TestInspectGitSourceIntegrity(t *testing.T) {
	t.Run("rbac permission denied", func(t *testing.T) {
		f := func(enf *rbac.Enforcer) {
			_ = enf.SetBuiltinPolicy(assets.BuiltinPolicyCSV)
			enf.SetDefaultRole("role:none")
		}
		app := newTestApp()
		appServer := newTestAppServerWithEnforcerConfigure(t, f, nil, app)

		_, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
	})

	t.Run("repo server client creation fail", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-client-fail", getGpgGitPolicy("*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"))
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source.RepoURL = fakeRepoURL
		})
		appServer := newInspectGitAppServer(t, proj, app, nil)
		appServer.repoClientset = &mocks.FailingRepoClientset{Err: errors.New("boom")}

		_, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.ErrorContains(t, err, "error creating repo server client")
		require.ErrorContains(t, err, "boom")
	})

	t.Run("proj SourceIntegrity nil", func(t *testing.T) {
		proj := getBaseInspectAppProject("gpg-proj-no-si")
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source.RepoURL = fakeRepoURL
		})
		appServer := newInspectGitAppServer(t, proj, app, mocks.NewRepoServerServiceClient(t))

		_, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.ErrorContains(t, err, "no git source integrity configured for project gpg-proj-no-si")
	})

	t.Run("proj SourceIntegrity Git nil", func(t *testing.T) {
		proj := getBaseInspectAppProject("gpg-proj-no-git")
		proj.Spec.SourceIntegrity = &v1alpha1.SourceIntegrity{}
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source.RepoURL = fakeRepoURL
		})
		appServer := newInspectGitAppServer(t, proj, app, mocks.NewRepoServerServiceClient(t))

		_, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.ErrorContains(t, err, "no git source integrity configured for project gpg-proj-no-git")
	})

	t.Run("single source non-git empty resp", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-nongit", getGpgGitPolicy("*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"))

		tests := []struct {
			name string
			app  *v1alpha1.Application
		}{
			{
				name: "helm",
				app: newTestApp(func(a *v1alpha1.Application) {
					a.Spec.Source.RepoURL = "https://argoproj.github.io/argo-helm"
					a.Spec.Source.Path = ""
					a.Spec.Source.Chart = "argo-cd"
				}),
			},
			{
				name: "oci",
				app: newTestApp(func(a *v1alpha1.Application) {
					a.Spec.Source.RepoURL = "oci://example.com/charts"
					a.Spec.Source.Path = ""
					a.Spec.Source.Chart = "my-chart"
				}),
			},
			{
				name: "zero source",
				app: newTestApp(func(a *v1alpha1.Application) {
					a.Spec.Source = nil
					a.Spec.Sources = []v1alpha1.ApplicationSource{{}}
				}),
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				appServer := newInspectGitAppServer(t, proj, tt.app, mocks.NewRepoServerServiceClient(t))
				resp, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(tt.app))
				require.NoError(t, err)
				assert.Empty(t, resp.Items)
			})
		}
	})

	t.Run("git gpg policy selection errors", func(t *testing.T) {
		tests := []struct {
			name        string
			proj        *v1alpha1.AppProject
			repoURL     string
			errContains string
		}{
			{
				name:        "no matching policy",
				proj:        getGpgAppProject("gpg-proj-no-policy", getGpgGitPolicy("https://other.com/*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1")),
				repoURL:     fakeRepoURL,
				errContains: "no matching git policy found for source " + fakeRepoURL,
			},
			{
				name: "multiple matching policies",
				proj: getGpgAppProject("gpg-proj-multi-policy",
					getGpgGitPolicy("*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"),
					getGpgGitPolicy("https://git.com/*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key2"),
				),
				repoURL:     fakeRepoURL,
				errContains: fmt.Sprintf("multiple (2) git policies found for source %s, invalid configuration", fakeRepoURL),
			},
			{
				name: "not gpg policy",
				proj: getGpgAppProject("gpg-proj-not-gpg", &v1alpha1.SourceIntegrityGitPolicy{
					Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "*"}},
				}),
				repoURL:     fakeRepoURL,
				errContains: fmt.Sprintf("the git policy for source %s is not a gpg policy", fakeRepoURL),
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				app := newTestApp(func(a *v1alpha1.Application) {
					a.Spec.Source.RepoURL = tt.repoURL
				})
				appServer := newInspectGitAppServer(t, tt.proj, app, mocks.NewRepoServerServiceClient(t))

				resp, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				require.NotNil(t, resp.Items[0].ErrorMessage)
				assert.Contains(t, *resp.Items[0].ErrorMessage, tt.errContains)
			})
		}
	})

	t.Run("db get repository fails", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-no-repo", getGpgGitPolicy("*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"))
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source.RepoURL = fakeRepoURL
		})
		mockRepo := mocks.NewRepoServerServiceClient(t)
		appServer := newInspectGitAppServer(t, proj, app, mockRepo)
		appServer.db = &repositoryFailingDB{ArgoDB: appServer.db, err: errors.New("db lookup failed")}

		_, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.ErrorContains(t, err, "error getting repository by URL for source")
		require.ErrorContains(t, err, "db lookup failed")
	})

	t.Run("repoClient call fails", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-repo-fail", getGpgGitPolicy("*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"))
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source.RepoURL = fakeRepoURL
		})
		mockRepo := mocks.NewRepoServerServiceClient(t)
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.Anything).
			Return(nil, errors.New("inspect failed"))
		appServer := newInspectGitAppServer(t, proj, app, mockRepo)

		_, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.ErrorContains(t, err, "failed to inspect git source integrity for source")
		require.ErrorContains(t, err, "inspect failed")
	})

	t.Run("single source valid", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-valid", getGpgGitPolicy("*", v1alpha1.SourceIntegrityGitPolicyGPGModeHead, "key1"))
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source.RepoURL = fakeRepoURL
			a.Spec.Source.TargetRevision = "HEAD"
		})
		repoResp := getSampleInspectGitRepoResponse()
		mockRepo := mocks.NewRepoServerServiceClient(t)
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
				return req.Repo.Repo == fakeRepoURL &&
					req.Revision == "HEAD" &&
					req.Policy != nil &&
					req.Policy.GPG != nil &&
					req.Policy.GPG.Mode == v1alpha1.SourceIntegrityGitPolicyGPGModeStrict &&
					len(req.Policy.GPG.Keys) == 1 &&
					req.Policy.GPG.Keys[0] == "key1"
			})).
			Return(repoResp, nil)
		appServer := newInspectGitAppServer(t, proj, app, mockRepo)

		resp, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		item := resp.Items[0]
		require.Nil(t, item.ErrorMessage)
		assert.Equal(t, fakeRepoURL, *item.RepoUrl)
		assert.Equal(t, "HEAD", *item.TargetRevision)
		assert.Equal(t, repoResp.ResolvedRevision, *item.ResolvedRevision)
		require.NotNil(t, item.GitPolicy)
		require.NotNil(t, item.GitPolicy.GPG)
		assert.Equal(t, v1alpha1.SourceIntegrityGitPolicyGPGModeHead, item.GitPolicy.GPG.Mode)
		require.Len(t, item.Commits, 1)
		assert.Equal(t, repoResp.Commits[0].Revision, *item.Commits[0].Revision)
		assert.Equal(t, repoResp.Commits[0].Author, *item.Commits[0].Author)
		assert.Equal(t, repoResp.Commits[0].VerificationResult, *item.Commits[0].VerificationResult)
		assert.Equal(t, repoResp.Commits[0].KeyId, *item.Commits[0].KeyId)
		assert.Equal(t, repoResp.Commits[0].Date, *item.Commits[0].Date)
		assert.Equal(t, repoResp.Commits[0].Subject, *item.Commits[0].Subject)
	})

	t.Run("multisource both valid git", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-multi-valid",
			getGpgGitPolicy("https://git.com/*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"),
			getGpgGitPolicy("https://github.com/*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key2"),
		)
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source = nil
			a.Spec.Sources = []v1alpha1.ApplicationSource{
				getGitInspectApplicationSource(fakeRepoURL, "HEAD"),
				getGitInspectApplicationSource(secondGitRepoURL, "main"),
			}
		})
		mockRepo := mocks.NewRepoServerServiceClient(t)
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
				return req.Repo.Repo == fakeRepoURL
			})).
			Return(&apiclient.InspectGitSourceIntegrityResponse{ResolvedRevision: "sha-1"}, nil).
			Once()
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
				return req.Repo.Repo == secondGitRepoURL
			})).
			Return(&apiclient.InspectGitSourceIntegrityResponse{ResolvedRevision: "sha-2"}, nil).
			Once()
		appServer := newInspectGitAppServer(t, proj, app, mockRepo)
		_, err := appServer.db.CreateRepository(t.Context(), &v1alpha1.Repository{Repo: secondGitRepoURL})
		require.NoError(t, err)

		resp, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.NoError(t, err)
		require.Len(t, resp.Items, 2)
		assert.Nil(t, resp.Items[0].ErrorMessage)
		assert.Nil(t, resp.Items[1].ErrorMessage)
		assert.Equal(t, "sha-1", *resp.Items[0].ResolvedRevision)
		assert.Equal(t, "sha-2", *resp.Items[1].ResolvedRevision)
	})

	t.Run("multisource helm oci git", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-mixed-sources", getGpgGitPolicy("*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"))
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source = nil
			a.Spec.Sources = []v1alpha1.ApplicationSource{
				{RepoURL: "https://argoproj.github.io/argo-helm", Chart: "argo-cd", TargetRevision: "1.0.0"},
				{RepoURL: "oci://example.com/charts", Chart: "my-chart", TargetRevision: "1.0.0"},
				getGitInspectApplicationSource(fakeRepoURL, "HEAD"),
			}
		})
		mockRepo := mocks.NewRepoServerServiceClient(t)
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
				return req.Repo.Repo == fakeRepoURL
			})).
			Return(&apiclient.InspectGitSourceIntegrityResponse{ResolvedRevision: "sha-git"}, nil)
		appServer := newInspectGitAppServer(t, proj, app, mockRepo)

		resp, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		assert.Equal(t, fakeRepoURL, *resp.Items[0].RepoUrl)
	})

	t.Run("multisource valid and invalid policy", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-mixed-policy", getGpgGitPolicy("https://git.com/*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"))
		noPolicyURL := "https://nomatch.example.com/repo.git"
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source = nil
			a.Spec.Sources = []v1alpha1.ApplicationSource{
				getGitInspectApplicationSource(fakeRepoURL, "HEAD"),
				getGitInspectApplicationSource(noPolicyURL, "main"),
			}
		})
		mockRepo := mocks.NewRepoServerServiceClient(t)
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
				return req.Repo.Repo == fakeRepoURL
			})).
			Return(&apiclient.InspectGitSourceIntegrityResponse{ResolvedRevision: "sha-ok"}, nil)
		appServer := newInspectGitAppServer(t, proj, app, mockRepo)

		resp, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.NoError(t, err)
		require.Len(t, resp.Items, 2)
		assert.Nil(t, resp.Items[0].ErrorMessage)
		assert.Equal(t, "sha-ok", *resp.Items[0].ResolvedRevision)
		require.NotNil(t, resp.Items[1].ErrorMessage)
		assert.Contains(t, *resp.Items[1].ErrorMessage, "no matching git policy found for source")
	})

	t.Run("multisource reposerver failure aborts", func(t *testing.T) {
		proj := getGpgAppProject("gpg-proj-abort",
			getGpgGitPolicy("https://git.com/*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key1"),
			getGpgGitPolicy("https://github.com/*", v1alpha1.SourceIntegrityGitPolicyGPGModeStrict, "key2"),
		)
		app := newTestApp(func(a *v1alpha1.Application) {
			a.Spec.Source = nil
			a.Spec.Sources = []v1alpha1.ApplicationSource{
				getGitInspectApplicationSource(fakeRepoURL, "HEAD"),
				getGitInspectApplicationSource(secondGitRepoURL, "main"),
			}
		})
		mockRepo := mocks.NewRepoServerServiceClient(t)
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
				return req.Repo.Repo == fakeRepoURL
			})).
			Return(&apiclient.InspectGitSourceIntegrityResponse{ResolvedRevision: "sha-1"}, nil).
			Once()
		mockRepo.EXPECT().
			InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
				return req.Repo.Repo == secondGitRepoURL
			})).
			Return(nil, errors.New("second source failed")).
			Once()
		appServer := newInspectGitAppServer(t, proj, app, mockRepo)
		_, err := appServer.db.CreateRepository(t.Context(), &v1alpha1.Repository{Repo: secondGitRepoURL})
		require.NoError(t, err)

		_, err = appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
		require.ErrorContains(t, err, "failed to inspect git source integrity for source "+secondGitRepoURL)
		require.ErrorContains(t, err, "second source failed")
	})

	t.Run("head or none mode calls reposerver with strict policy", func(t *testing.T) {
		modes := []v1alpha1.SourceIntegrityGitPolicyGPGMode{
			v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
			v1alpha1.SourceIntegrityGitPolicyGPGModeNone,
		}
		for _, mode := range modes {
			t.Run(string(mode), func(t *testing.T) {
				proj := getGpgAppProject("gpg-proj-mode-"+string(mode), getGpgGitPolicy("*", mode, "key1"))
				app := newTestApp(func(a *v1alpha1.Application) {
					a.Spec.Source.RepoURL = fakeRepoURL
				})
				mockRepo := mocks.NewRepoServerServiceClient(t)
				mockRepo.EXPECT().
					InspectGitSourceIntegrity(mock.Anything, mock.MatchedBy(func(req *apiclient.InspectGitSourceIntegrityRequest) bool {
						return req.Policy != nil && req.Policy.GPG != nil && req.Policy.GPG.Mode == v1alpha1.SourceIntegrityGitPolicyGPGModeStrict
					})).
					Return(&apiclient.InspectGitSourceIntegrityResponse{ResolvedRevision: "sha"}, nil)
				appServer := newInspectGitAppServer(t, proj, app, mockRepo)

				resp, err := appServer.InspectGitSourceIntegrity(t.Context(), getInspectGitQuery(app))
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				require.NotNil(t, resp.Items[0].GitPolicy)
				require.NotNil(t, resp.Items[0].GitPolicy.GPG)
				assert.Equal(t, mode, resp.Items[0].GitPolicy.GPG.Mode)
			})
		}
	})
}
