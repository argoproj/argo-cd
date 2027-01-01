package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/yaml"

	commitclient "github.com/argoproj/argo-cd/v3/commitserver/apiclient"
	mockcommitclient "github.com/argoproj/argo-cd/v3/commitserver/apiclient/mocks"
	"github.com/argoproj/argo-cd/v3/common"
	statecache "github.com/argoproj/argo-cd/v3/controller/cache"
	"github.com/argoproj/argo-cd/v3/controller/hydrator"
	"github.com/argoproj/argo-cd/v3/controller/sharding"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	mockrepoclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient/mocks"
	"github.com/argoproj/argo-cd/v3/test"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"
	appstatecache "github.com/argoproj/argo-cd/v3/util/cache/appstate"
	dbmocks "github.com/argoproj/argo-cd/v3/util/db/mocks"
	"github.com/argoproj/argo-cd/v3/util/settings"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
)

func TestPersistHydrationBaseline(t *testing.T) {
	t.Parallel()
	app := newFakeApp()
	app.Status.SourceHydrator.LastComparedDryRevision = "transient-sha"
	app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{Phase: v1alpha1.HydrateOperationPhaseHydrated}
	client := appclientset.NewSimpleClientset(app)
	ctrl := &ApplicationController{applicationClientset: client}

	patchErr := errors.New("status patch failed")
	client.PrependReactor("patch", "applications", func(action kubetesting.Action) (bool, runtime.Object, error) {
		patch := action.(kubetesting.PatchAction)
		assert.Equal(t, app.Name, patch.GetName())
		assert.Equal(t, app.Namespace, patch.GetNamespace())
		assert.JSONEq(t, `{"status":{"sourceHydrator":{"lastComparedDryRevision":"abc123"}}}`, string(patch.GetPatch()))
		return true, nil, patchErr
	})

	require.ErrorIs(t, ctrl.PersistHydrationBaseline(app, "abc123"), patchErr)
	assert.Equal(t, "transient-sha", app.Status.SourceHydrator.LastComparedDryRevision)
}

func TestGetRepoObjs(t *testing.T) {
	cm := test.NewConfigMap()
	cm.SetAnnotations(map[string]string{
		"custom-annotation":             "custom-value",
		common.AnnotationInstallationID: "id",     // tracking annotation should be removed
		common.AnnotationKeyAppInstance: "my-app", // tracking annotation should be removed
	})
	cmBytes, _ := json.Marshal(cm)

	app := newFakeApp()
	// Enable the manifest-generate-paths annotation and set a synced revision
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Status.Sync = v1alpha1.SyncStatus{
		Revision: "abc123",
		Status:   v1alpha1.SyncStatusCodeSynced,
	}

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(cmBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}

	ctrl := newFakeControllerWithResync(t.Context(), &data, time.Minute, nil, errors.New("this should not be called"))
	source := app.Spec.GetSource()
	source.RepoURL = "oci://example.com/argo/argo-cd"

	objs, resp, err := ctrl.GetRepoObjs(t.Context(), app, source, "abc123", &v1alpha1.AppProject{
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
	})
	require.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, "abc123", resp.Revision)
	assert.Len(t, objs, 1)

	annotations := objs[0].GetAnnotations()

	// only the tracking annotations set by Argo CD should be removed
	// and not the custom annotations set by user
	require.NotNil(t, annotations)
	assert.Equal(t, "custom-value", annotations["custom-annotation"])
	assert.NotContains(t, annotations, common.AnnotationInstallationID)
	assert.NotContains(t, annotations, common.AnnotationKeyAppInstance)

	assert.Equal(t, "ConfigMap", objs[0].GetKind())
}

// TestGetRepoObjs_SourceIntegrity_Wiring asserts the controller-level wiring of
// source integrity verification: the project's effective SourceIntegrity is
// passed through to repo-server in the ManifestRequest during hydration.
func TestGetRepoObjs_SourceIntegrity_Wiring(t *testing.T) {
	proj := &v1alpha1.AppProject{
		Name: "default", Namespace: test.FakeArgoCDNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceRepos:  []string{"*"},
			Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
			SourceIntegrity: &v1alpha1.SourceIntegrity{
				Git: &v1alpha1.SourceIntegrityGit{
					Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
						Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "*"}},
						GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
							Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
							Keys: []string{"4AEE18F83AFDEB23"},
						},
					}},
				},
			},
		},
	}

	cm := test.NewConfigMap()
	cmBytes, _ := json.Marshal(cm)

	var captured *apiclient.ManifestRequest
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(cmBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		onGenerateManifest: func(req *apiclient.ManifestRequest) { captured = req },
	}
	ctrl := newFakeControllerWithResync(t.Context(), &data, time.Minute, nil, errors.New("this should not be called"))

	app := newFakeApp()
	_, _, err := ctrl.GetRepoObjs(t.Context(), app, app.Spec.GetSource(), "abc123", proj)
	require.NoError(t, err)
	require.NotNil(t, captured, "repo-server was not called")
	require.NotNil(t, captured.SourceIntegrity, "expected SourceIntegrity to be forwarded to repo-server")
	assert.NotNil(t, captured.SourceIntegrity.Git)
}

func TestGetHydratorCommitMessageTemplate_WhenTemplateisNotDefined_FallbackToDefault(t *testing.T) {
	cm := test.NewConfigMap()
	cmBytes, _ := json.Marshal(cm)

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(cmBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}

	ctrl := newFakeControllerWithResync(t.Context(), &data, time.Minute, nil, errors.New("this should not be called"))

	tmpl, err := ctrl.GetHydratorCommitMessageTemplate()
	require.NoError(t, err)
	assert.NotEmpty(t, tmpl) // should fallback to default
	assert.Equal(t, settings.CommitMessageTemplate, tmpl)
}

func TestGetHydratorCommitMessageTemplate(t *testing.T) {
	cm := test.NewFakeConfigMap()
	cm.Data["sourceHydrator.commitMessageTemplate"] = settings.CommitMessageTemplate
	cmBytes, _ := json.Marshal(cm)

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(cmBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		configMapData: cm.Data,
	}

	ctrl := newFakeControllerWithResync(t.Context(), &data, time.Minute, nil, errors.New("this should not be called"))

	tmpl, err := ctrl.GetHydratorCommitMessageTemplate()
	require.NoError(t, err)
	assert.NotEmpty(t, tmpl)
}

func TestGetHydratorReadmeMessageTemplate_WhenTemplateIsNotDefined_FallbackToDefault(t *testing.T) {
	cm := test.NewConfigMap()
	cmBytes, _ := json.Marshal(cm)

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(cmBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
	}

	ctrl := newFakeControllerWithResync(t.Context(), &data, time.Minute, nil, errors.New("this should not be called"))

	tmpl, err := ctrl.GetHydratorReadmeMessageTemplate()
	require.NoError(t, err)
	assert.NotEmpty(t, tmpl)
	assert.Equal(t, settings.DefaultManifestHydrationReadmeTemplate, tmpl)
}

func TestGetHydratorReadmeMessageTemplate(t *testing.T) {
	readmeTemplate := `hello world`
	cm := test.NewFakeConfigMap()
	cm.Data["sourceHydrator.readmeMessageTemplate"] = readmeTemplate
	cmBytes, _ := json.Marshal(cm)

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(cmBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		configMapData: cm.Data,
	}

	ctrl := newFakeControllerWithResync(t.Context(), &data, time.Minute, nil, errors.New("this should not be called"))

	tmpl, err := ctrl.GetHydratorReadmeMessageTemplate()
	require.NoError(t, err)
	assert.NotEmpty(t, tmpl)
	assert.Equal(t, readmeTemplate, tmpl)
}

func TestEvaluateAppRevisionsChanges(t *testing.T) {
	app := newFakeApp()
	app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
		DrySource: v1alpha1.DrySource{
			RepoURL:        app.Spec.Source.RepoURL,
			TargetRevision: app.Spec.Source.TargetRevision,
			Path:           app.Spec.Source.Path,
		},
		SyncSource: v1alpha1.SyncSource{
			TargetBranch: "hydrated",
			Path:         "hydrated/path",
		},
	}
	app.Status.SourceHydrator.LastComparedDryRevision = "old-sha"

	data := fakeData{
		resolveRevisionResponses: []*apiclient.ResolveRevisionResponse{
			{
				Revision:          "new-sha",
				AmbiguousRevision: app.Spec.SourceHydrator.GetDrySource().TargetRevision,
			},
		},
	}

	ctrl := newFakeController(t.Context(), &data, nil)
	drySource := app.Spec.SourceHydrator.GetDrySource()

	hasChanges, resolvedRev, err := ctrl.EvaluateAppRevisionsChanges(t.Context(), app, drySource, "HEAD", &v1alpha1.AppProject{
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
	}, false)
	require.NoError(t, err)
	assert.True(t, hasChanges)
	assert.Equal(t, "new-sha", resolvedRev)
}

func hydratorApp(name, namespace, dryRepo, dryRevision, destRepo, destBranch string) *v1alpha1.Application {
	return &v1alpha1.Application{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSpec{
			SourceHydrator: &v1alpha1.SourceHydrator{
				DrySource:  v1alpha1.DrySource{RepoURL: dryRepo, TargetRevision: dryRevision, Path: name},
				SyncSource: v1alpha1.SyncSource{RepoURL: destRepo, TargetBranch: destBranch, Path: name},
			},
		},
	}
}

func appNames(apps []*v1alpha1.Application) []string {
	names := make([]string, 0, len(apps))
	for _, app := range apps {
		names = append(names, app.Name)
	}
	slices.Sort(names)
	return names
}

// GetAppsByHydrationDestination reads the informer index, grouping apps by hydrated repo and branch only.
func TestGetAppsByHydrationDestination(t *testing.T) {
	ctrl := newFakeControllerWithResync(t.Context(), &fakeData{}, time.Minute, nil, errors.New("this should not be called"))
	ns := test.FakeArgoCDNamespace
	apps := []*v1alpha1.Application{
		hydratorApp("int", ns, "https://example.com/dry.git", "main", "https://example.com/hydrated.git", "env/int"),
		hydratorApp("int-other-dry", ns, "https://example.com/other.git", "release", "https://example.com/hydrated.git", "env/int"),
		hydratorApp("int-url-variant", ns, "https://example.com/dry.git", "main", "https://EXAMPLE.com/hydrated", "env/int"),
		hydratorApp("stage", ns, "https://example.com/dry.git", "main", "https://example.com/hydrated.git", "env/stage"),
		hydratorApp("other-ns", "not-allowed", "https://example.com/dry.git", "main", "https://example.com/hydrated.git", "env/int"),
		{Name: "plain", Namespace: ns, Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{RepoURL: "https://example.com/hydrated.git"}}},
	}
	for _, app := range apps {
		require.NoError(t, ctrl.appInformer.GetIndexer().Add(app))
	}
	fakeAppCs := ctrl.applicationClientset.(*appclientset.Clientset)
	actionsBefore := len(fakeAppCs.Actions())

	shared, err := ctrl.GetAppsByHydrationDestination(hydrator.HydrationDestinationKey(apps[0]))
	require.NoError(t, err)
	assert.Equal(t, []string{"int", "int-other-dry", "int-url-variant"}, appNames(shared),
		"same destination regardless of dry source or URL spelling; other namespaces and non-hydrator apps excluded")

	alone, err := ctrl.GetAppsByHydrationDestination(hydrator.HydrationDestinationKey(apps[3]))
	require.NoError(t, err)
	assert.Equal(t, []string{"stage"}, appNames(alone))

	none, err := ctrl.GetAppsByHydrationDestination("")
	require.NoError(t, err)
	assert.Empty(t, none, "apps without a source hydrator are not indexed")
	assert.Len(t, fakeAppCs.Actions(), actionsBefore, "lookups read the informer cache, not the API server")
}

// countingRepoServer answers the hydrator's repo-server calls for a dry source whose commit and manifests never
// change, and counts how often manifests are generated.
type countingRepoServer struct {
	apiclient.RepoServerServiceClient
	generateManifestCalls atomic.Int64
}

const hydratorTestDrySHA = "1111111111111111111111111111111111111111"

func (r *countingRepoServer) GenerateManifest(context.Context, *apiclient.ManifestRequest, ...grpc.CallOption) (*apiclient.ManifestResponse, error) {
	r.generateManifestCalls.Add(1)
	return &apiclient.ManifestResponse{
		Revision:  hydratorTestDrySHA,
		Manifests: []string{`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"my-map"}}`},
	}, nil
}

func (r *countingRepoServer) ResolveRevision(context.Context, *apiclient.ResolveRevisionRequest, ...grpc.CallOption) (*apiclient.ResolveRevisionResponse, error) {
	return &apiclient.ResolveRevisionResponse{Revision: hydratorTestDrySHA}, nil
}

func (r *countingRepoServer) GetRevisionMetadata(context.Context, *apiclient.RepoServerRevisionMetadataRequest, ...grpc.CallOption) (*v1alpha1.RevisionMetadata, error) {
	return &v1alpha1.RevisionMetadata{Author: "author", Message: "message"}, nil
}

// countingCommitServer accepts every commit request and counts them.
type countingCommitServer struct {
	commitclient.CommitServiceClient
	commitCalls atomic.Int64
}

func (c *countingCommitServer) CommitHydratedManifests(context.Context, *commitclient.CommitHydratedManifestsRequest, ...grpc.CallOption) (*commitclient.CommitHydratedManifestsResponse, error) {
	c.commitCalls.Add(1)
	return &commitclient.CommitHydratedManifestsResponse{HydratedSha: "2222222222222222222222222222222222222222"}, nil
}

// keepSpecOnPatch makes the fake clientset behave like the API server when an Application is patched: the spec
// stays exactly as the user wrote it. Without this the fake re-encodes the whole object on every patch, which drops
// empty lists and maps from the spec.
func keepSpecOnPatch(cs *appclientset.Clientset) {
	objectReactor := cs.ReactionChain[0]
	gvr := v1alpha1.SchemeGroupVersion.WithResource("applications")
	cs.PrependReactor("patch", "applications", func(action kubetesting.Action) (bool, runtime.Object, error) {
		patchAction := action.(kubetesting.PatchAction)
		before, err := cs.Tracker().Get(gvr, patchAction.GetNamespace(), patchAction.GetName())
		if err != nil {
			return true, nil, err
		}
		handled, obj, err := objectReactor.React(action)
		if err != nil {
			return handled, obj, err
		}
		patched := obj.(*v1alpha1.Application).DeepCopy()
		patched.Spec = *before.(*v1alpha1.Application).Spec.DeepCopy()
		if err := cs.Tracker().Update(gvr, patched, patchAction.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, patched, nil
	})
}

// An Application whose dry source and config do not change must be hydrated once. This runs the controller's
// hydration workers against an Application written the way a user would apply it, and checks that after the first
// hydration the controller makes no further repo-server calls and does not restart the hydrate operation.
func TestHydrator_UnchangedApplicationIsHydratedOnce(t *testing.T) {
	tests := []struct {
		name      string
		drySource string
	}{
		{"helm value files", "helm:\n        valueFiles: [values.yaml]"},
		{"empty helm value files", "helm:\n        valueFiles: []"},
		{"empty helm parameters", "helm:\n        parameters: []"},
		{"empty kustomize common labels", "kustomize:\n        commonLabels: {}"},
		{"empty jsonnet ext vars", "directory:\n        jsonnet:\n          extVars: []"},
		{"empty plugin env", "plugin:\n        name: my-plugin\n        env: []"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var app v1alpha1.Application
			require.NoError(t, yaml.UnmarshalStrict([]byte(`
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
  namespace: `+test.FakeArgoCDNamespace+`
spec:
  project: default
  destination:
    server: https://kubernetes.default.svc
    namespace: my-namespace
  sourceHydrator:
    drySource:
      repoURL: https://example.com/dry
      targetRevision: main
      path: app
      `+tt.drySource+`
    syncSource:
      targetBranch: env/test
      path: app
`), &app))
			proj := &v1alpha1.AppProject{
				Name:      "default",
				Namespace: test.FakeArgoCDNamespace,
				Spec: v1alpha1.AppProjectSpec{
					SourceRepos:  []string{"*"},
					Destinations: []v1alpha1.ApplicationDestination{{Server: "*", Namespace: "*"}},
				},
			}
			apps := appclientset.NewSimpleClientset(&app, proj)
			keepSpecOnPatch(apps)

			ctx := t.Context()
			repoServer, commitServer := &countingRepoServer{}, &countingCommitServer{}
			kubeClient := fake.NewClientset(
				&corev1.Secret{
					Name:      "argocd-secret",
					Namespace: test.FakeArgoCDNamespace,
					Data:      map[string][]byte{"admin.password": []byte("test"), "server.secretkey": []byte("test")},
				},
				&corev1.ConfigMap{
					Name:      "argocd-cm",
					Namespace: test.FakeArgoCDNamespace,
					Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
				},
			)
			settingsMgr := settings.NewSettingsManager(ctx, kubeClient, test.FakeArgoCDNamespace)
			require.NoError(t, settingsMgr.ResyncInformers())
			ctrl, err := NewApplicationController(
				test.FakeArgoCDNamespace,
				settingsMgr,
				kubeClient,
				apps,
				&mockrepoclient.Clientset{RepoServerServiceClient: repoServer},
				&mockcommitclient.Clientset{CommitServiceClient: commitServer},
				appstatecache.NewCache(cacheutil.NewCache(cacheutil.NewInMemoryCache(time.Minute)), time.Minute),
				nil,
				&MockKubectl{Kubectl: &kubetest.MockKubectlCmd{}},
				time.Minute,
				time.Hour,
				time.Second,
				0,
				time.Minute,
				nil,
				0,
				10*time.Second,
				common.DefaultPortArgoCDMetrics,
				0,
				[]string{},
				[]string{},
				false,
				[]string{},
				0,
				true,
				nil,
				nil,
				nil,
				false,
				false,
				normalizers.IgnoreNormalizerOpts{},
				[]string{},
				true, // hydratorEnabled
				statecache.ClusterCacheConfigFromEnv(),
			)
			require.NoError(t, err)
			db := &dbmocks.ArgoDB{}
			db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()
			ctrl.clusterSharding = sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm)

			go ctrl.projInformer.Run(ctx.Done())
			go ctrl.appInformer.Run(ctx.Done())
			require.True(t, cache.WaitForCacheSync(ctx.Done(), ctrl.projInformer.HasSynced, ctrl.appInformer.HasSynced))
			t.Cleanup(ctrl.appHydrateQueue.ShutDown)
			t.Cleanup(ctrl.hydrationQueue.ShutDown)
			go func() {
				for ctrl.processAppHydrateQueueItem() {
				}
			}()
			go func() {
				for ctrl.processHydrationQueueItem() {
				}
			}()

			// The Application's first update queues the first hydration check. The workers that would cause that
			// update are not running in this test, so queue it directly.
			ctrl.appHydrateQueue.Add(app.QualifiedName())

			getApp := func() *v1alpha1.Application {
				got, err := apps.ArgoprojV1alpha1().Applications(app.Namespace).Get(ctx, app.Name, metav1.GetOptions{})
				require.NoError(t, err)
				return got
			}
			require.Eventually(t, func() bool {
				op := getApp().Status.SourceHydrator.CurrentOperation
				return op != nil && op.Phase == v1alpha1.HydrateOperationPhaseHydrated
			}, 10*time.Second, 10*time.Millisecond, "the application was never hydrated")
			require.EqualValues(t, 1, commitServer.commitCalls.Load())

			// Let anything queued by the first hydration finish before taking the baseline.
			time.Sleep(200 * time.Millisecond)
			generateCalls := repoServer.generateManifestCalls.Load()
			operation := getApp().Status.SourceHydrator.CurrentOperation

			assert.Never(t, func() bool {
				return repoServer.generateManifestCalls.Load() != generateCalls
			}, time.Second, 10*time.Millisecond, "the controller kept asking the repo-server for manifests of an unchanged application")
			assert.EqualValues(t, 1, commitServer.commitCalls.Load(), "the controller asked the commit-server to commit again")
			assert.Equal(t, operation.StartedAt, getApp().Status.SourceHydrator.CurrentOperation.StartedAt, "the hydrate operation was restarted")
		})
	}
}
