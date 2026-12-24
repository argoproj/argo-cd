package metrics

import (
	"context"
	stderrors "errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gitopsCache "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/yaml"

	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned/fake"
	appinformer "github.com/argoproj/argo-cd/v3/pkg/client/informers/externalversions"
	applister "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
	settings_util "github.com/argoproj/argo-cd/v3/util/settings"

	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const fakeApp = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
  namespace: argocd
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
status:
  sync:
    status: Synced
  health:
    status: Healthy
`

const fakeApp2 = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app-2
  namespace: argocd
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
  syncPolicy:
    automated:
      selfHeal: false
      prune: true
status:
  sync:
    status: Synced
  health:
    status: Healthy
operation:
  sync:
    dryRun: true
    revision: 041eab7439ece92c99b043f0e171788185b8fc1d
    syncStrategy:
      hook: {}
`

const fakeApp3 = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app-3
  namespace: argocd
  deletionTimestamp: "2020-03-16T09:17:45Z"
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
  syncPolicy:
    automated:
      selfHeal: true
      prune: false
status:
  sync:
    status: OutOfSync
  health:
    status: Degraded
`

const fakeApp4 = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app-4
  namespace: argocd
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
status:
  sync:
    status: OutOfSync
  health:
    status: Degraded
  conditions:
  - lastTransitionTime: "2024-08-07T12:25:40Z"
    message: Application has 1 orphaned resources
    type: OrphanedResourceWarning
  - lastTransitionTime: "2024-08-07T12:25:40Z"
    message: Resource Pod standalone-pod is excluded in the settings
    type: ExcludedResourceWarning
  - lastTransitionTime: "2024-08-07T12:25:40Z"
    message: Resource Endpoint raw-endpoint is excluded in the settings
    type: ExcludedResourceWarning
`

const fakeDefaultApp = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
  namespace: argocd
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
status:
  sync:
    status: Synced
  health:
    status: Healthy
`

const fakeAppHydratorHydrated = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hydrator-hydrated
  namespace: argocd
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  sourceHydrator:
    drySource:
      repoURL: https://github.com/argoproj/argocd-example-apps.git
      targetRevision: HEAD
      path: guestbook
    syncSource:
      targetBranch: env/test
      path: guestbook
status:
  sync:
    status: Synced
  health:
    status: Healthy
  sourceHydrator:
    currentOperation:
      phase: Hydrated
`

const fakeAppHydratorHydrating = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hydrator-hydrating
  namespace: argocd
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  sourceHydrator:
    drySource:
      repoURL: https://github.com/argoproj/argocd-example-apps.git
      targetRevision: HEAD
      path: guestbook
    syncSource:
      targetBranch: env/test
      path: guestbook
status:
  sync:
    status: Synced
  health:
    status: Healthy
  sourceHydrator:
    currentOperation:
      phase: Hydrating
`

const fakeAppHydratorFailed = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hydrator-failed
  namespace: argocd
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  sourceHydrator:
    drySource:
      repoURL: https://github.com/argoproj/argocd-example-apps.git
      targetRevision: HEAD
      path: guestbook
    syncSource:
      targetBranch: env/test
      path: guestbook
status:
  sync:
    status: Synced
  health:
    status: Healthy
  sourceHydrator:
    currentOperation:
      phase: Failed
`

const fakeAppHydratorUnknown = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hydrator-unknown
  namespace: argocd
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  sourceHydrator:
    drySource:
      repoURL: https://github.com/argoproj/argocd-example-apps.git
      targetRevision: HEAD
      path: guestbook
    syncSource:
      targetBranch: env/test
      path: guestbook
status:
  sync:
    status: Synced
  health:
    status: Healthy
  sourceHydrator: {}
`

const fakeAppOperationRunning = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
  namespace: argocd
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
status:
  sync:
    status: OutOfSync
  health:
    status: Progressing
  operationState:
    phase: Running
    startedAt: "2025-01-29T08:42:34Z"
operation:
  sync:
    revision: HEAD
`

const fakeAppOperationFinished = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
  namespace: argocd
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
status:
  sync:
    status: Synced
  health:
    status: Healthy
  operationState:
    phase: Succeeded
    startedAt: "2025-01-29T08:42:34Z"
    finishedAt: "2025-01-29T08:42:35Z"
`

const fakeAppOperationFinishedClockSteppedBack = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: clock-step-app
  namespace: argocd
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
status:
  sync:
    status: Synced
  health:
    status: Healthy
  operationState:
    phase: Succeeded
    startedAt: "2025-01-29T08:42:35Z"
    finishedAt: "2025-01-29T08:42:34Z"
`

const fakeAppOperationFailed = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
  namespace: argocd
  labels:
    team-name: my-team
    team-bu: bu-id
    argoproj.io/cluster: test-cluster
spec:
  destination:
    namespace: dummy-namespace
    name: cluster1
  project: important-project
  source:
    path: some/path
    repoURL: https://github.com/argoproj/argocd-example-apps.git
status:
  sync:
    status: OutOfSync
  health:
    status: Degraded
  operationState:
    phase: Failed
    startedAt: "2025-01-29T08:42:34Z"
    finishedAt: "2025-01-29T08:42:35Z"
`

var noOpHealthCheck = func(_ *http.Request) error {
	return nil
}

var appFilter AppFilter = func(_ any) (bool, string, error) {
	return true, "https://localhost:6443", nil
}

func init() {
	// Create a fake manager
	mgr, err := manager.New(&rest.Config{}, manager.Options{})
	if err != nil {
		panic(err)
	}
	// Create a fake controller so we initialize the internal controller metrics.
	// https://github.com/kubernetes-sigs/controller-runtime/blob/4000e996a202917ad7d40f02ed8a2079a9ce25e9/pkg/internal/controller/metrics/metrics.go
	_, _ = controller.New("test-controller", mgr, controller.Options{})
	settings_util.ConfigureGoClientFeatures()
}

func newFakeApp(fakeAppYAML string) *argoappv1.Application {
	var app argoappv1.Application
	err := yaml.Unmarshal([]byte(fakeAppYAML), &app)
	if err != nil {
		panic(err)
	}
	return &app
}

func newFakeLister(ctx context.Context, fakeAppYAMLs ...string) (context.CancelFunc, applister.ApplicationLister) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var fakeApps []runtime.Object
	for _, appYAML := range fakeAppYAMLs {
		a := newFakeApp(appYAML)
		fakeApps = append(fakeApps, a)
	}
	appClientset := appclientset.NewSimpleClientset(fakeApps...)
	factory := appinformer.NewSharedInformerFactoryWithOptions(appClientset, 0, appinformer.WithNamespace("argocd"), appinformer.WithTweakListOptions(func(_ *metav1.ListOptions) {}))
	appInformer := factory.Argoproj().V1alpha1().Applications().Informer()
	go appInformer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), appInformer.HasSynced) {
		log.Fatal("Timed out waiting for caches to sync")
	}
	return cancel, factory.Argoproj().V1alpha1().Applications().Lister()
}

func testApp(t *testing.T, fakeAppYAMLs []string, expectedResponse string) {
	t.Helper()
	testMetricServer(t, fakeAppYAMLs, expectedResponse, []string{}, []string{})
}

type fakeClusterInfo struct {
	clustersInfo []gitopsCache.ClusterInfo
}

func (f *fakeClusterInfo) GetClustersInfo() []gitopsCache.ClusterInfo {
	return f.clustersInfo
}

type TestMetricServerConfig struct {
	FakeAppYAMLs     []string
	ExpectedResponse string
	AppLabels        []string
	AppConditions    []string
	ClusterLabels    []string
	ClustersInfo     []gitopsCache.ClusterInfo
	ClusterLister    ClusterLister
	GetAppProject    AppProjectGetter
	SyncWindows      bool
}

func testMetricServer(t *testing.T, fakeAppYAMLs []string, expectedResponse string, appLabels []string, appConditions []string) {
	t.Helper()
	cfg := TestMetricServerConfig{
		FakeAppYAMLs:     fakeAppYAMLs,
		ExpectedResponse: expectedResponse,
		AppLabels:        appLabels,
		AppConditions:    appConditions,
		ClusterLabels:    []string{},
		ClustersInfo:     []gitopsCache.ClusterInfo{},
	}
	runTest(t, cfg)
}

func runTest(t *testing.T, cfg TestMetricServerConfig) {
	t.Helper()
	cancel, appLister := newFakeLister(t.Context(), cfg.FakeAppYAMLs...)
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, cfg.AppLabels, cfg.AppConditions, cfg.GetAppProject, cfg.SyncWindows)
	require.NoError(t, err)

	if len(cfg.ClustersInfo) > 0 {
		ci := &fakeClusterInfo{clustersInfo: cfg.ClustersInfo}
		collector := NewClusterCollector(t.Context(), ci, cfg.ClusterLister, cfg.ClusterLabels)
		metricsServ.registry.MustRegister(collector)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	assertMetricsPrinted(t, cfg.ExpectedResponse, body)
}

type testCombination struct {
	applications     []string
	responseContains string
}

func TestMetrics(t *testing.T) {
	combinations := []testCombination{
		{
			applications: []string{fakeApp, fakeApp2, fakeApp3},
			responseContains: `
# HELP argocd_app_info Information about application.
# TYPE argocd_app_info gauge
argocd_app_info{autosync_enabled="true",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Degraded",hydrator_status="",name="my-app-3",namespace="argocd",operation="delete",phase="",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="OutOfSync"} 1
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="",name="my-app",namespace="argocd",operation="",phase="",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
argocd_app_info{autosync_enabled="true",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="",name="my-app-2",namespace="argocd",operation="sync",phase="",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
`,
		},
		{
			applications: []string{fakeDefaultApp},
			responseContains: `
# HELP argocd_app_info Information about application.
# TYPE argocd_app_info gauge
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="",name="my-app",namespace="argocd",operation="",phase="",project="default",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
`,
		},
	}

	for _, combination := range combinations {
		testApp(t, combination.applications, combination.responseContains)
	}
}

func TestMetricsOperationPhase(t *testing.T) {
	combinations := []testCombination{
		{
			applications: []string{fakeAppOperationRunning},
			responseContains: `
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Progressing",hydrator_status="",name="my-app",namespace="argocd",operation="sync",phase="Running",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="OutOfSync"} 1
`,
		},
		{
			applications: []string{fakeAppOperationFinished},
			responseContains: `
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="",name="my-app",namespace="argocd",operation="",phase="Succeeded",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
`,
		},
		{
			applications: []string{fakeAppOperationFailed},
			responseContains: `
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Degraded",hydrator_status="",name="my-app",namespace="argocd",operation="",phase="Failed",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="OutOfSync"} 1
`,
		},
	}

	for _, combination := range combinations {
		testApp(t, combination.applications, combination.responseContains)
	}
}

func TestMetricsHydratorStatus(t *testing.T) {
	testApp(t, []string{
		fakeAppHydratorHydrated,
		fakeAppHydratorHydrating,
		fakeAppHydratorFailed,
		fakeAppHydratorUnknown,
	}, `
# HELP argocd_app_info Information about application.
# TYPE argocd_app_info gauge
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="Failed",name="hydrator-failed",namespace="argocd",operation="",phase="",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="Hydrated",name="hydrator-hydrated",namespace="argocd",operation="",phase="",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="Hydrating",name="hydrator-hydrating",namespace="argocd",operation="",phase="",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
argocd_app_info{autosync_enabled="false",dest_namespace="dummy-namespace",dest_server="https://localhost:6443",health_status="Healthy",hydrator_status="Unknown",name="hydrator-unknown",namespace="argocd",operation="",phase="",project="important-project",repo="https://github.com/argoproj/argocd-example-apps",sync_status="Synced"} 1
`)
}

func TestMetricLabels(t *testing.T) {
	type testCases struct {
		testCombination
		description  string
		metricLabels []string
	}
	cases := []testCases{
		{
			description:  "will return the labels metrics successfully",
			metricLabels: []string{"team-name", "team-bu", "argoproj.io/cluster"},
			applications: []string{fakeApp, fakeApp2, fakeApp3},
			responseContains: `
# TYPE argocd_app_labels gauge
argocd_app_labels{label_argoproj_io_cluster="test-cluster",label_team_bu="bu-id",label_team_name="my-team",name="my-app",namespace="argocd",project="important-project"} 1
argocd_app_labels{label_argoproj_io_cluster="test-cluster",label_team_bu="bu-id",label_team_name="my-team",name="my-app-2",namespace="argocd",project="important-project"} 1
argocd_app_labels{label_argoproj_io_cluster="test-cluster",label_team_bu="bu-id",label_team_name="my-team",name="my-app-3",namespace="argocd",project="important-project"} 1
`,
		},
		{
			description:  "metric will have empty label value if not present in the application",
			metricLabels: []string{"non-existing"},
			applications: []string{fakeApp, fakeApp2, fakeApp3},
			responseContains: `
# TYPE argocd_app_labels gauge
argocd_app_labels{label_non_existing="",name="my-app",namespace="argocd",project="important-project"} 1
argocd_app_labels{label_non_existing="",name="my-app-2",namespace="argocd",project="important-project"} 1
argocd_app_labels{label_non_existing="",name="my-app-3",namespace="argocd",project="important-project"} 1
`,
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			testMetricServer(t, c.applications, c.responseContains, c.metricLabels, []string{})
		})
	}
}

func TestMetricConditions(t *testing.T) {
	type testCases struct {
		testCombination
		description      string
		metricConditions []string
	}
	cases := []testCases{
		{
			description:      "metric will only output OrphanedResourceWarning",
			metricConditions: []string{"OrphanedResourceWarning"},
			applications:     []string{fakeApp4},
			responseContains: `
# HELP argocd_app_condition Report application conditions.
# TYPE argocd_app_condition gauge
argocd_app_condition{condition="OrphanedResourceWarning",name="my-app-4",namespace="argocd",project="important-project"} 1
`,
		},
		{
			description:      "metric will only output ExcludedResourceWarning",
			metricConditions: []string{"ExcludedResourceWarning"},
			applications:     []string{fakeApp4},
			responseContains: `
# HELP argocd_app_condition Report application conditions.
# TYPE argocd_app_condition gauge
argocd_app_condition{condition="ExcludedResourceWarning",name="my-app-4",namespace="argocd",project="important-project"} 2
`,
		},
		{
			description:      "metric will only output both OrphanedResourceWarning and ExcludedResourceWarning",
			metricConditions: []string{"ExcludedResourceWarning", "OrphanedResourceWarning"},
			applications:     []string{fakeApp4},
			responseContains: `
# HELP argocd_app_condition Report application conditions.
# TYPE argocd_app_condition gauge
argocd_app_condition{condition="OrphanedResourceWarning",name="my-app-4",namespace="argocd",project="important-project"} 1
argocd_app_condition{condition="ExcludedResourceWarning",name="my-app-4",namespace="argocd",project="important-project"} 2
`,
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			testMetricServer(t, c.applications, c.responseContains, []string{}, c.metricConditions)
		})
	}
}

func TestMetricsSyncCounter(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)

	appSyncTotal := `
# HELP argocd_app_sync_total Number of application syncs.
# TYPE argocd_app_sync_total counter
argocd_app_sync_total{dest_server="https://localhost:6443",dry_run="false",name="my-app",namespace="argocd",phase="Error",project="important-project"} 1
argocd_app_sync_total{dest_server="https://localhost:6443",dry_run="false",name="my-app",namespace="argocd",phase="Failed",project="important-project"} 1
argocd_app_sync_total{dest_server="https://localhost:6443",dry_run="false",name="my-app",namespace="argocd",phase="Succeeded",project="important-project"} 2
`

	fakeApp := newFakeApp(fakeApp)
	metricsServ.IncSync(fakeApp, "https://localhost:6443", &argoappv1.OperationState{Phase: common.OperationRunning})
	metricsServ.IncSync(fakeApp, "https://localhost:6443", &argoappv1.OperationState{Phase: common.OperationFailed})
	metricsServ.IncSync(fakeApp, "https://localhost:6443", &argoappv1.OperationState{Phase: common.OperationError})
	metricsServ.IncSync(fakeApp, "https://localhost:6443", &argoappv1.OperationState{Phase: common.OperationSucceeded})
	metricsServ.IncSync(fakeApp, "https://localhost:6443", &argoappv1.OperationState{Phase: common.OperationSucceeded})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	log.Println(body)
	assertMetricsPrinted(t, appSyncTotal, body)
}

// assertMetricsPrinted asserts every line in the expected lines appears in the body
func assertMetricsPrinted(t *testing.T, expectedLines, body string) {
	t.Helper()
	for line := range strings.SplitSeq(expectedLines, "\n") {
		if line == "" {
			continue
		}
		assert.Contains(t, body, line, "expected metrics mismatch for line: %s", line)
	}
}

// assertMetricsNotPrinted
func assertMetricsNotPrinted(t *testing.T, expectedLines, body string) {
	t.Helper()
	for line := range strings.SplitSeq(expectedLines, "\n") {
		if line == "" {
			continue
		}
		assert.NotContains(t, body, expectedLines)
	}
}

func TestMetricsSyncDuration(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)

	t.Run("metric is not generated during Operation Running.", func(t *testing.T) {
		fakeAppOperationRunning := newFakeApp(fakeAppOperationRunning)
		metricsServ.IncAppSyncDuration(fakeAppOperationRunning, "https://localhost:6443", fakeAppOperationRunning.Status.OperationState)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		metricsServ.Handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusOK, rr.Code)
		body := rr.Body.String()
		log.Println(body)
		assertMetricsNotPrinted(t, "argocd_app_sync_duration_seconds_total", body)
	})

	t.Run("metric is created when Operation Finished.", func(t *testing.T) {
		fakeAppOperationFinished := newFakeApp(fakeAppOperationFinished)
		metricsServ.IncAppSyncDuration(fakeAppOperationFinished, "https://localhost:6443", fakeAppOperationFinished.Status.OperationState)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		metricsServ.Handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusOK, rr.Code)
		body := rr.Body.String()
		appSyncDurationTotal := `
# HELP argocd_app_sync_duration_seconds_total Application sync performance in seconds total.
# TYPE argocd_app_sync_duration_seconds_total counter
argocd_app_sync_duration_seconds_total{dest_server="https://localhost:6443",name="my-app",namespace="argocd",project="important-project"} 1
`
		log.Println(body)
		assertMetricsPrinted(t, appSyncDurationTotal, body)
	})

	t.Run("metric is skipped when the wall clock steps back during the operation", func(t *testing.T) {
		fakeAppClockSteppedBack := newFakeApp(fakeAppOperationFinishedClockSteppedBack)
		// StartedAt and FinishedAt are wall-clock samples, so a backward clock
		// step (NTP correction) or cross-pod skew for a resumed operation can
		// sample FinishedAt before StartedAt. The invalid sample must be
		// skipped, not passed to Counter.Add, which panics with "counter cannot
		// decrease in value" after the terminal phase was already persisted (see
		// #30247).
		metricsServ.IncAppSyncDuration(fakeAppClockSteppedBack, "https://localhost:6443", fakeAppClockSteppedBack.Status.OperationState)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		metricsServ.Handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusOK, rr.Code)
		body := rr.Body.String()
		log.Println(body)
		assertMetricsNotPrinted(t, `argocd_app_sync_duration_seconds_total{dest_server="https://localhost:6443",name="clock-step-app",namespace="argocd",project="important-project"}`, body)
	})
}

func TestReconcileMetrics(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)

	appReconcileMetrics := `
# HELP argocd_app_reconcile Application reconciliation performance in seconds.
# TYPE argocd_app_reconcile histogram
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="0.25"} 0
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="0.5"} 0
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="1"} 0
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="2"} 0
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="4"} 0
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="8"} 1
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="16"} 1
argocd_app_reconcile_bucket{dest_server="https://localhost:6443",namespace="argocd",le="+Inf"} 1
argocd_app_reconcile_sum{dest_server="https://localhost:6443",namespace="argocd"} 5
argocd_app_reconcile_count{dest_server="https://localhost:6443",namespace="argocd"} 1
`
	fakeApp := newFakeApp(fakeApp)
	metricsServ.IncReconcile(fakeApp, "https://localhost:6443", 5*time.Second)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	log.Println(body)
	assertMetricsPrinted(t, appReconcileMetrics, body)
}

func TestRelistDriftMetric(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)
	// The counters are package-level, so earlier runs (-count=N) would otherwise add to them.
	resetRelistCounters := func() {
		metricsServ.relistDriftCounter.Reset()
		metricsServ.relistCounter.Reset()
		metricsServ.relistNewerCounter.Reset()
	}
	resetRelistCounters()
	t.Cleanup(resetRelistCounters)

	metricsServ.AddRelistDrift("https://localhost:6443", "apps", "Deployment", 1, 2, 3, 0)
	metricsServ.AddRelistDrift("https://localhost:6443", "apps", "Deployment", 1, 0, 0, 4)
	metricsServ.AddRelistDrift("https://localhost:6443", "", "Pod", 0, 0, 0, 0)

	// Exact comparison: assertMetricsPrinted's substring match would accept 20 for 2, and it
	// couldn't show that the zero Pod counts created no drift series.
	require.NoError(t, testutil.GatherAndCompare(metricsServ.registry, strings.NewReader(`
# HELP argocd_cluster_cache_relist_drift_total Number of resources a watch relist found differing from the cluster cache, by type: missing or stale. Series appear once drift is seen.
# TYPE argocd_cluster_cache_relist_drift_total counter
argocd_cluster_cache_relist_drift_total{group="apps",kind="Deployment",server="https://localhost:6443",type="missing"} 2
argocd_cluster_cache_relist_drift_total{group="apps",kind="Deployment",server="https://localhost:6443",type="stale"} 2
# HELP argocd_cluster_cache_relists_total Number of watch relists checked for drift against the cluster cache.
# TYPE argocd_cluster_cache_relists_total counter
argocd_cluster_cache_relists_total{server="https://localhost:6443"} 3
# HELP argocd_cluster_cache_relist_newer_total Number of resources a watch relist found differing from the cluster cache that changed after the last event the cache applied, by type: missing or stale. A few per relist are normal; a jump suggests a stalled watch.
# TYPE argocd_cluster_cache_relist_newer_total counter
argocd_cluster_cache_relist_newer_total{group="apps",kind="Deployment",server="https://localhost:6443",type="missing"} 3
argocd_cluster_cache_relist_newer_total{group="apps",kind="Deployment",server="https://localhost:6443",type="stale"} 4
`), "argocd_cluster_cache_relist_drift_total", "argocd_cluster_cache_relists_total", "argocd_cluster_cache_relist_newer_total"))
}

func TestOrphanedResourcesMetric(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)

	expectedMetrics := `
# HELP argocd_app_orphaned_resources_count Number of orphaned resources per application
# TYPE argocd_app_orphaned_resources_count gauge
argocd_app_orphaned_resources_count{name="my-app-4",namespace="argocd",project="important-project"} 1
`
	app := newFakeApp(fakeApp4)
	numOrphanedResources := 1
	metricsServ.SetOrphanedResourcesMetric(app, numOrphanedResources)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	log.Println(body)
	assertMetricsPrinted(t, expectedMetrics, body)
}

func TestSyncWindowMetric(t *testing.T) {
	// Schedules used here are deterministic and do not depend on the wall clock:
	//   - alwaysOn: "* * * * *" + 24h duration matches every minute, so the window
	//     is active for any test execution time.
	//   - "alwaysOff" is expressed via a non-matching Applications selector; the
	//     SyncWindows.Matches(app) call filters it out before any time-based
	//     evaluation runs, so the result is independent of the test clock.
	denyAlwaysOn := func() *argoappv1.InlineSyncWindow {
		return &argoappv1.InlineSyncWindow{Kind: "deny", Schedule: "* * * * *", Duration: "24h", Applications: []string{"*"}}
	}
	allowAlwaysOn := func() *argoappv1.InlineSyncWindow {
		return &argoappv1.InlineSyncWindow{Kind: "allow", Schedule: "* * * * *", Duration: "24h", Applications: []string{"*"}}
	}
	denyNonMatching := func() *argoappv1.InlineSyncWindow {
		return &argoappv1.InlineSyncWindow{Kind: "deny", Schedule: "* * * * *", Duration: "24h", Applications: []string{"some-other-app"}}
	}
	// allowInactiveMatching is an allow window that matches the application
	// but is never active: Duration "0s" makes InlineSyncWindow.active() report
	// false at every wall-clock time, since schedule.Next(currentTime) is
	// always strictly after currentTime.
	allowInactiveMatching := func() *argoappv1.InlineSyncWindow {
		return &argoappv1.InlineSyncWindow{Kind: "allow", Schedule: "* * * * *", Duration: "0s", Applications: []string{"*"}}
	}
	// Matches the application but cannot be parsed, so evaluation fails.
	malformedSchedule := func() *argoappv1.InlineSyncWindow {
		return &argoappv1.InlineSyncWindow{Kind: "allow", Schedule: "not a cron spec", Duration: "1h", Applications: []string{"*"}}
	}
	newProject := func(windows ...*argoappv1.InlineSyncWindow) *argoappv1.AppProject {
		return &argoappv1.AppProject{
			Name: "important-project", Namespace: "argocd",
			Spec: argoappv1.AppProjectSpec{SyncWindows: argoappv1.SyncWindows(windows)},
		}
	}

	const helpAndType = `
# HELP argocd_app_sync_window Whether a sync window of the given kind is currently active for the application. Emitted as a 0/1 gauge per window_kind ("allow", "deny"); 1 means at least one matching window of that kind is currently active.
# TYPE argocd_app_sync_window gauge
# HELP argocd_app_sync_blocked Whether automatic syncs of the application are currently blocked by its project's sync windows. Emitted as a 0/1 gauge: 1 means an automatic sync attempt right now would be rejected. Reports 0 when no sync windows are configured, distinguishing that case from "allow=0, deny=0" caused by inactive allow windows. Also reports 1 when the windows cannot be evaluated, because a real sync attempt would fail in the same state; use argocd_app_sync_window_error to tell the two apart.
# TYPE argocd_app_sync_blocked gauge
# HELP argocd_app_sync_window_error Whether the application's sync windows could not be evaluated. Emitted as a 0/1 gauge: 1 means the AppProject could not be resolved, or a window matching the application has a schedule or duration that cannot be parsed, so argocd_app_sync_window does not reflect the configured windows and argocd_app_sync_blocked is reported fail-closed as 1.
# TYPE argocd_app_sync_window_error gauge
`
	gauge := func(kind string, value int) string {
		return fmt.Sprintf(`argocd_app_sync_window{name="my-app",namespace="argocd",project="important-project",window_kind=%q} %d`+"\n", kind, value)
	}
	blockedGauge := func(value int) string {
		return fmt.Sprintf(`argocd_app_sync_blocked{name="my-app",namespace="argocd",project="important-project"} %d`+"\n", value)
	}
	errorGauge := func(value int) string {
		return fmt.Sprintf(`argocd_app_sync_window_error{name="my-app",namespace="argocd",project="important-project"} %d`+"\n", value)
	}

	cases := []struct {
		description      string
		getAppProject    AppProjectGetter
		expectedResponse string
	}{
		{
			description: "active deny window emits deny=1, allow=0, blocked=1",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return newProject(denyAlwaysOn()), nil
			},
			expectedResponse: helpAndType + gauge("allow", 0) + gauge("deny", 1) + blockedGauge(1) + errorGauge(0),
		},
		{
			description: "active allow window emits allow=1, deny=0, blocked=0",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return newProject(allowAlwaysOn()), nil
			},
			expectedResponse: helpAndType + gauge("allow", 1) + gauge("deny", 0) + blockedGauge(0) + errorGauge(0),
		},
		{
			description: "active allow + deny windows emit both as 1 and blocked=1 (deny wins)",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return newProject(allowAlwaysOn(), denyAlwaysOn()), nil
			},
			expectedResponse: helpAndType + gauge("allow", 1) + gauge("deny", 1) + blockedGauge(1) + errorGauge(0),
		},
		{
			description: "window that does not match the application emits 0/0 and blocked=0",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return newProject(denyNonMatching()), nil
			},
			expectedResponse: helpAndType + gauge("allow", 0) + gauge("deny", 0) + blockedGauge(0) + errorGauge(0),
		},
		{
			description: "project with no windows emits 0/0 and blocked=0",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return newProject(), nil
			},
			expectedResponse: helpAndType + gauge("allow", 0) + gauge("deny", 0) + blockedGauge(0) + errorGauge(0),
		},
		{
			description: "inactive but matching allow window emits 0/0 and blocked=1 (disambiguates from \"no windows configured\")",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return newProject(allowInactiveMatching()), nil
			},
			expectedResponse: helpAndType + gauge("allow", 0) + gauge("deny", 0) + blockedGauge(1) + errorGauge(0),
		},
		{
			description: "getAppProject error emits 0/0, blocked=1 and error=1 (fail-closed: a real sync would fail here too)",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return nil, stderrors.New("project not found")
			},
			expectedResponse: helpAndType + gauge("allow", 0) + gauge("deny", 0) + blockedGauge(1) + errorGauge(1),
		},
		{
			description: "unparseable window schedule emits 0/0, blocked=1 and error=1",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return newProject(malformedSchedule()), nil
			},
			expectedResponse: helpAndType + gauge("allow", 0) + gauge("deny", 0) + blockedGauge(1) + errorGauge(1),
		},
		{
			description: "nil project without an error emits 0/0, blocked=0 and error=0 (no windows to evaluate)",
			getAppProject: func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
				return nil, nil
			},
			expectedResponse: helpAndType + gauge("allow", 0) + gauge("deny", 0) + blockedGauge(0) + errorGauge(0),
		},
	}

	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			cfg := TestMetricServerConfig{
				FakeAppYAMLs:     []string{fakeApp},
				ExpectedResponse: c.expectedResponse,
				AppLabels:        []string{},
				AppConditions:    []string{},
				ClusterLabels:    []string{},
				ClustersInfo:     []gitopsCache.ClusterInfo{},
				GetAppProject:    c.getAppProject,
				SyncWindows:      true,
			}
			runTest(t, cfg)
		})
	}
}

// A single broken project must not cost one lookup, and one log line, per
// application per scrape. AppProjectGetter caches successes but not failures,
// so the collector has to do it.
func TestSyncWindowMetricProjectFailureIsResolvedOncePerScrape(t *testing.T) {
	// All three share namespace argocd and project important-project, so they
	// resolve to one cache entry.
	cancel, appLister := newFakeLister(t.Context(), fakeApp, fakeApp2, fakeApp3)
	defer cancel()

	var calls int
	getAppProject := func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
		calls++
		return nil, stderrors.New("project not found")
	}

	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, getAppProject, true)
	require.NoError(t, err)

	scrape := func() string {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		metricsServ.Handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusOK, rr.Code)
		return rr.Body.String()
	}

	body := scrape()
	assert.Equal(t, 1, calls, "three applications in one failing project should resolve it once")

	// Every application still reports the failure, fail-closed.
	for _, name := range []string{"my-app", "my-app-2", "my-app-3"} {
		assertMetricsPrinted(t, fmt.Sprintf(`argocd_app_sync_blocked{name=%q,namespace="argocd",project="important-project"} 1`, name), body)
		assertMetricsPrinted(t, fmt.Sprintf(`argocd_app_sync_window_error{name=%q,namespace="argocd",project="important-project"} 1`, name), body)
	}

	// The cache lives for one scrape only, so the next scrape retries.
	scrape()
	assert.Equal(t, 2, calls, "the cache must not outlive a scrape")
}

// Sync window metrics add four series per application, so they are opt-in.
func TestSyncWindowMetricDisabled(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context(), fakeApp)
	defer cancel()

	resolved := false
	getAppProject := func(app *argoappv1.Application) (*argoappv1.AppProject, error) {
		resolved = true
		return &argoappv1.AppProject{Name: app.Spec.GetProject(), Namespace: "argocd"}, nil
	}
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, getAppProject, false)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()

	assert.Contains(t, body, `argocd_app_info{`)
	assert.NotContains(t, body, `argocd_app_sync_window{`)
	assert.NotContains(t, body, `argocd_app_sync_blocked{`)
	assert.NotContains(t, body, `argocd_app_sync_window_error{`)
	assert.False(t, resolved, "projects must not be resolved when sync window metrics are disabled")
}

// The controller's sync gate parses only the windows matching the application,
// so a malformed window the application does not match must not report it as
// blocked. Failing the whole project here would make the metric disagree with
// the gate it is meant to mirror.
func TestSyncWindowMetricMalformedWindowOnlyBlocksWhatItMatches(t *testing.T) {
	proj := &argoappv1.AppProject{
		Name: "important-project", Namespace: "argocd",
		Spec: argoappv1.AppProjectSpec{SyncWindows: argoappv1.SyncWindows{
			{Kind: "deny", Schedule: "* * * * *", Duration: "24h", Applications: []string{"some-other-app"}},
			{Kind: "deny", Schedule: "not a cron spec", Duration: "1h", Applications: []string{"some-other-app"}},
		}},
	}
	scrape := newSyncWindowScrape(func(_ *argoappv1.Application) (*argoappv1.AppProject, error) {
		return proj, nil
	})

	app := &argoappv1.Application{
		Name: "my-app", Namespace: "argocd",
		Spec: argoappv1.ApplicationSpec{Project: "important-project"},
	}
	allowActive, denyActive, blocked, failed, err := scrape.evaluate(app)
	// The broken window is still reported once, for the project.
	require.ErrorContains(t, err, "cannot parse schedule")
	assert.False(t, blocked, "a window this application does not match cannot block it")
	assert.False(t, failed)
	assert.False(t, allowActive)
	assert.False(t, denyActive)

	// The application it does match reports fail-closed.
	other := &argoappv1.Application{
		Name: "some-other-app", Namespace: "argocd",
		Spec: argoappv1.ApplicationSpec{Project: "important-project"},
	}
	_, _, blocked, failed, err = scrape.evaluate(other)
	require.NoError(t, err, "the project was already reported")
	assert.True(t, blocked)
	assert.True(t, failed)
}

// A malformed schedule is a property of the project, not of the application,
// so the warning it produces must not repeat once per application per scrape.
func TestSyncWindowMetricEvaluationErrorIsReportedOncePerProject(t *testing.T) {
	newProject := func(name string) *argoappv1.AppProject {
		return &argoappv1.AppProject{
			Name: name, Namespace: "argocd",
			Spec: argoappv1.AppProjectSpec{SyncWindows: argoappv1.SyncWindows{
				{Kind: "allow", Schedule: "not a cron spec", Duration: "1h", Applications: []string{"*"}},
			}},
		}
	}
	newApp := func(name, project string) *argoappv1.Application {
		return &argoappv1.Application{
			Name: name, Namespace: "argocd",
			Spec: argoappv1.ApplicationSpec{Project: project},
		}
	}
	newScrape := func() *syncWindowScrape {
		return newSyncWindowScrape(func(app *argoappv1.Application) (*argoappv1.AppProject, error) {
			return newProject(app.Spec.GetProject()), nil
		})
	}

	// Every application reports fail-closed regardless; only the error the
	// caller logs is deduped.
	evaluate := func(t *testing.T, scrape *syncWindowScrape, app *argoappv1.Application) error {
		t.Helper()
		_, _, blocked, failed, err := scrape.evaluate(app)
		assert.True(t, blocked, "an unparseable schedule must report the sync as blocked")
		assert.True(t, failed)
		return err
	}

	scrape := newScrape()
	require.Error(t, evaluate(t, scrape, newApp("my-app", "important-project")))
	require.NoError(t, evaluate(t, scrape, newApp("my-app-2", "important-project")))
	require.NoError(t, evaluate(t, scrape, newApp("my-app-3", "important-project")))

	// Deduped per project, not globally.
	require.Error(t, evaluate(t, scrape, newApp("my-app-4", "other-project")))

	// The dedup lives for one scrape only, so the next scrape reports again.
	require.Error(t, evaluate(t, newScrape(), newApp("my-app", "important-project")))
}

func TestMetricsReset(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)

	appSyncTotal := `
# HELP argocd_app_sync_total Number of application syncs.
# TYPE argocd_app_sync_total counter
argocd_app_sync_total{dest_server="https://localhost:6443",dry_run="false",name="my-app",namespace="argocd",phase="Error",project="important-project"} 1
argocd_app_sync_total{dest_server="https://localhost:6443",dry_run="false",name="my-app",namespace="argocd",phase="Failed",project="important-project"} 1
argocd_app_sync_total{dest_server="https://localhost:6443",dry_run="false",name="my-app",namespace="argocd",phase="Succeeded",project="important-project"} 2
`

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	assertMetricsPrinted(t, appSyncTotal, body)

	err = metricsServ.SetExpiration(time.Second)
	require.NoError(t, err)
	time.Sleep(2 * time.Second)
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr = httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body = rr.Body.String()
	log.Println(body)
	assertMetricsNotPrinted(t, appSyncTotal, body)
	err = metricsServ.SetExpiration(time.Second)
	require.Error(t, err)
}

func TestWorkqueueMetrics(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)

	expectedMetrics := `
# TYPE workqueue_adds_total counter
workqueue_adds_total{controller="test",name="test"}
# TYPE workqueue_depth gauge
workqueue_depth{controller="test",name="test",priority=""}
# TYPE workqueue_longest_running_processor_seconds gauge
workqueue_longest_running_processor_seconds{controller="test",name="test"}
# TYPE workqueue_queue_duration_seconds histogram
# TYPE workqueue_unfinished_work_seconds gauge
workqueue_unfinished_work_seconds{controller="test",name="test"}
# TYPE workqueue_work_duration_seconds histogram
`
	workqueue.NewNamed("test")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	log.Println(body)
	assertMetricsPrinted(t, expectedMetrics, body)
}

func TestGoMetrics(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context())
	defer cancel()
	metricsServ, err := NewMetricsServer("localhost:8082", appLister, appFilter, noOpHealthCheck, []string{}, []string{}, nil, false)
	require.NoError(t, err)

	expectedMetrics := `
# TYPE go_gc_duration_seconds summary
go_gc_duration_seconds_sum
go_gc_duration_seconds_count
# TYPE go_goroutines gauge
go_goroutines
# TYPE go_info gauge
go_info
# TYPE go_memstats_alloc_bytes gauge
go_memstats_alloc_bytes
# TYPE go_memstats_sys_bytes gauge
go_memstats_sys_bytes
# TYPE go_threads gauge
go_threads
`

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	metricsServ.Handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	log.Println(body)
	assertMetricsPrinted(t, expectedMetrics, body)
}

// TestAppCollector_WarnsOnDestinationResolutionFailure pins the per scrape warning for an
// Application whose destination does not resolve. The filter reports the failure, the collector
// logs it, and the Application is still exported.
func TestAppCollector_WarnsOnDestinationResolutionFailure(t *testing.T) {
	cancel, appLister := newFakeLister(t.Context(), fakeApp)
	defer cancel()

	hook := logtest.NewGlobal()
	defer hook.Reset()

	resolutionErr := stderrors.New("there are no clusters with this name: missing-cluster")
	failingFilter := AppFilter(func(_ any) (bool, string, error) {
		return true, "", resolutionErr
	})

	registry := NewAppRegistry(appLister, failingFilter, []string{}, []string{}, nil, false)
	families, err := registry.Gather()
	require.NoError(t, err)

	var exported bool
	for _, f := range families {
		if f.GetName() == "argocd_app_info" && len(f.GetMetric()) > 0 {
			exported = true
		}
	}
	assert.True(t, exported, "an unresolvable destination must still be exported")

	var warned bool
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel &&
			strings.Contains(entry.Message, "Failed to get destination cluster for application") &&
			strings.Contains(entry.Message, resolutionErr.Error()) {
			warned = true
		}
	}
	assert.True(t, warned, "collector must warn once per scrape when the destination fails to resolve")
}
