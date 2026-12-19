package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"dario.cat/mergo"
	cachemocks "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache/mocks"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	diffmocks "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff/mocks"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
	. "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/testing"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/controller/testdata"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/test"
	argodiff "github.com/argoproj/argo-cd/v3/util/argo/diff"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
)

func newSecretManagedResource(name string, targetData, liveData map[string][]byte) managedResource {
	build := func(data map[string][]byte) *unstructured.Unstructured {
		if data == nil {
			return nil
		}
		return kube.MustToUnstructured(&corev1.Secret{
			APIVersion: "v1", Kind: kube.SecretKind,
			Name: name, Namespace: "default",
			Data: data,
		})
	}
	return managedResource{
		Name:      name,
		Namespace: "default",
		Kind:      kube.SecretKind,
		Group:     "",
		Target:    build(targetData),
		Live:      build(liveData),
	}
}

func buildSSADiffConfig(t *testing.T) argodiff.DiffConfig {
	t.Helper()
	cfg, err := argodiff.NewDiffConfigBuilder().
		WithDiffSettings(nil, nil, false, normalizers.IgnoreNormalizerOpts{}).
		WithTracking("", "").
		WithNoCache().
		WithServerSideDiff(true).
		WithServerSideDryRunner(diffmocks.NewServerSideDryRunner(t)).
		Build()
	require.NoError(t, err)
	return cfg
}

// TestHideSecretData_SSDPathReusesMainDiff verifies that when the main comparison
// used server-side diff (which removes webhook mutations in gitops-engine), the
// cached ResourceDiff items reuse that result instead of re-running a client-side diff
func TestHideSecretData_SSDPathReusesMainDiff(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{}, nil)

	mr := newSecretManagedResource(
		"test-secret",
		map[string][]byte{"key": []byte("${vault:secret/foo#bar}")},
		map[string][]byte{"key": []byte("realvalue")},
	)
	// cmVhbHZhbHVl is base64("realvalue"), the webhook-resolved value that server-side
	// diff sees on both sides once the webhook mutation is removed.
	state := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"test-secret","namespace":"default"},"data":{"key":"cmVhbHZhbHVl"}}`
	mr.Diff = diff.DiffResult{
		Modified:       false,
		NormalizedLive: []byte(state),
		PredictedLive:  []byte(state),
	}

	compRes := &comparisonResult{
		managedResources: []managedResource{mr},
		diffConfig:       buildSSADiffConfig(t),
	}
	items, err := ctrl.hideSecretData(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, compRes)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.False(t, items[0].Modified)
	// both sides mask to the same placeholder, so the UI shows no drift
	assert.JSONEq(t, items[0].PredictedLiveState, items[0].NormalizedLiveState)
	assert.Contains(t, items[0].PredictedLiveState, "++++++++")
}

// TestHideSecretData_SSDPathCreateRecomputes verifies that for Secret creation
// (live is nil) under server-side diff, the function still falls back to the
// client-side recompute, which masks the target state.
func TestHideSecretData_SSDPathCreateRecomputes(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{}, nil)

	mr := newSecretManagedResource(
		"test-secret",
		map[string][]byte{"key": []byte("valueA")},
		nil,
	)
	mr.Diff = diff.DiffResult{Modified: false, NormalizedLive: []byte("null"), PredictedLive: []byte("null")}

	compRes := &comparisonResult{
		managedResources: []managedResource{mr},
		diffConfig:       buildSSADiffConfig(t),
	}
	items, err := ctrl.hideSecretData(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, compRes)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.True(t, items[0].Modified)
	assert.Contains(t, items[0].TargetState, "++++++++")
}

// TestHideSecretData_SSDPathMasksSensitiveAnnotations verifies that when SSD result
// is reused, sensitive annotation values in PredictedLive/NormalizedLive are masked
// via SettingsManager.GetSensitiveAnnotations. gitops-engine SSD does not mask at
// all, so without re-masking those values would leak into the cache.
func TestHideSecretData_SSDPathMasksSensitiveAnnotations(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{
		configMapData: map[string]string{
			"resource.sensitive.mask.annotations": "my-sensitive",
		},
	}, nil)

	mr := newSecretManagedResource(
		"test-secret",
		map[string][]byte{"key": []byte("v")},
		map[string][]byte{"key": []byte("v")},
	)
	predicted := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"test-secret","annotations":{"my-sensitive":"topsecret"}},"data":{"key":"dg=="}}`
	normalized := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"test-secret","annotations":{"my-sensitive":"topsecret"}},"data":{"key":"dg=="}}`
	mr.Diff = diff.DiffResult{
		Modified:       false,
		PredictedLive:  []byte(predicted),
		NormalizedLive: []byte(normalized),
	}

	compRes := &comparisonResult{
		managedResources: []managedResource{mr},
		diffConfig:       buildSSADiffConfig(t),
	}
	items, err := ctrl.hideSecretData(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, compRes)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.False(t, items[0].Modified)
	assert.NotContains(t, items[0].PredictedLiveState, "topsecret")
	assert.NotContains(t, items[0].NormalizedLiveState, "topsecret")
}

// TestHideSecretData_SSDPathMasksReusedSecretData verifies that the reused SSD result
// is masked even when no sensitive annotations are configured. gitops-engine leaves
// Secret masking to the caller, so PredictedLive/NormalizedLive hold raw data that
// would otherwise leak into the cache.
func TestHideSecretData_SSDPathMasksReusedSecretData(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{}, nil)

	mr := newSecretManagedResource(
		"test-secret",
		map[string][]byte{"key": []byte("topsecret")},
		map[string][]byte{"key": []byte("topsecret")},
	)
	// dG9wc2VjcmV0 is base64("topsecret"), as it appears in an unmasked server-side diff result.
	state := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"test-secret"},"data":{"key":"dG9wc2VjcmV0"}}`
	mr.Diff = diff.DiffResult{
		Modified:       false,
		PredictedLive:  []byte(state),
		NormalizedLive: []byte(state),
	}

	compRes := &comparisonResult{
		managedResources: []managedResource{mr},
		diffConfig:       buildSSADiffConfig(t),
	}
	items, err := ctrl.hideSecretData(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, compRes)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.False(t, items[0].Modified)
	assert.Contains(t, items[0].PredictedLiveState, "++++++++")
	assert.Contains(t, items[0].NormalizedLiveState, "++++++++")
	assert.NotContains(t, items[0].PredictedLiveState, "dG9wc2VjcmV0")
	assert.NotContains(t, items[0].NormalizedLiveState, "dG9wc2VjcmV0")
	// target and live states are masked as well
	assert.NotContains(t, items[0].TargetState, "dG9wc2VjcmV0")
	assert.NotContains(t, items[0].LiveState, "dG9wc2VjcmV0")
}

// TestHideSecretData_NonSSDRecomputes verifies that when server-side diff is not
// in use, the existing client-side recomputation path is preserved.
func TestHideSecretData_NonSSDRecomputes(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{}, nil)

	mr := newSecretManagedResource(
		"test-secret",
		map[string][]byte{"key": []byte("valueA")},
		map[string][]byte{"key": []byte("valueB")},
	)
	mr.Diff = diff.DiffResult{Modified: false}

	compRes := &comparisonResult{
		managedResources: []managedResource{mr},
	}
	items, err := ctrl.hideSecretData(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, compRes)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.True(t, items[0].Modified)
	assert.Contains(t, items[0].LiveState, "++++++++")
	assert.Contains(t, items[0].TargetState, "++++++++")
	// different values must keep different placeholders
	assert.NotEqual(t, items[0].TargetState, items[0].LiveState)
}

// TestCompareAppStateEmpty tests comparison when both git and live have no objects
func TestCompareAppStateEmpty(t *testing.T) {
	t.Parallel()

	app := newFakeApp()
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
	assert.Empty(t, compRes.resources)
	assert.Empty(t, compRes.managedResources)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateServerSideDiffApplierError verifies that when the server-side diff dry run
// applier can't be created, CompareAppState doesn't panic and reports the failure as conditions.
func TestCompareAppStateServerSideDiffApplierError(t *testing.T) {
	t.Parallel()

	app := newFakeApp()
	app.SetAnnotations(map[string]string{common.AnnotationCompareOptions: "ServerSideDiff=true"})
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
		// Impersonation is enabled, but defaultProj has no destinationServiceAccounts, so creating
		// the server-side diff dry run applier fails.
		configMapData: map[string]string{
			"application.sync.impersonation.enabled": "true",
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := []v1alpha1.ApplicationSource{app.Spec.GetSource()}
	revisions := []string{""}

	var compRes *comparisonResult
	var err error
	require.NotPanics(t, func() {
		compRes, err = ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	})
	require.NoError(t, err)
	require.NotNil(t, compRes)

	var unknownErr, comparisonErr bool
	for _, c := range app.Status.Conditions {
		switch c.Type {
		case v1alpha1.ApplicationConditionUnknownError:
			if strings.Contains(c.Message, "no matching service account found") {
				unknownErr = true
			}
		case v1alpha1.ApplicationConditionComparisonError:
			if strings.Contains(c.Message, "Failed to compare desired state to live state") {
				comparisonErr = true
			}
		}
	}
	assert.True(t, unknownErr, "expected an UnknownError condition for the applier failure, got %v", app.Status.Conditions)
	assert.True(t, comparisonErr, "expected a ComparisonError condition, got %v", app.Status.Conditions)
}

// TestCompareAppStateSchemaResolver verifies that CRD schemas are resolved through the cluster
// cache resolver and that a schema fetch failure is reported without making the app look synced.
func TestCompareAppStateSchemaResolver(t *testing.T) {
	t.Parallel()
	widget := func(replicas int64, managedFields bool) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "example.com/v1",
			"kind":       "Widget",
			"metadata":   map[string]any{"name": "w", "namespace": test.FakeDestNamespace},
			"spec":       map[string]any{"replicas": replicas},
		}}
		if managedFields {
			obj.SetManagedFields([]metav1.ManagedFieldsEntry{{
				Manager:    "autoscaler",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "example.com/v1",
				FieldsType: "FieldsV1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
			}})
		}
		return obj
	}
	compare := func(t *testing.T, client *kubetest.FakeOpenAPIClient) (*comparisonResult, *v1alpha1.Application) {
		t.Helper()
		app := newFakeApp()
		app.Spec.IgnoreDifferences = []v1alpha1.ResourceIgnoreDifferences{{Group: "example.com", Kind: "Widget", ManagedFieldsManagers: []string{"autoscaler"}}}
		live := widget(5, true)
		data := fakeData{
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{toJSON(t, widget(1, false))},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
			},
			managedLiveObjs:       map[kube.ResourceKey]*unstructured.Unstructured{kube.GetResourceKey(live): live},
			openAPISchemaResolver: client.NewOpenAPISchemaResolver(),
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{""}, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, false, false, nil, false)
		require.NoError(t, err)
		require.NotNil(t, compRes)
		return compRes, app
	}

	t.Run("resolves the CRD schema on demand", func(t *testing.T) {
		t.Parallel()
		client := &kubetest.FakeOpenAPIClient{V3: map[string][]byte{"apis/example.com/v1": []byte(`{"openapi": "3.0.0", "components": {"schemas": {"com.example.v1.Widget": {
			"type": "object",
			"x-kubernetes-group-version-kind": [{"group": "example.com", "version": "v1", "kind": "Widget"}],
			"properties": {"apiVersion": {"type": "string"}, "kind": {"type": "string"}, "metadata": {"type": "object"}, "spec": {"type": "object", "properties": {"replicas": {"type": "integer"}}}}
		}}}}`)}}
		compRes, app := compare(t, client)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status, "replicas are owned by the trusted manager")
		assert.Empty(t, app.Status.Conditions)
		assert.Equal(t, int32(1), client.V3GVRequests.Load())
	})

	t.Run("schema fetch failure", func(t *testing.T) {
		t.Parallel()
		compRes, app := compare(t, &kubetest.FakeOpenAPIClient{Err: errors.New("connection refused")})
		assert.Equal(t, v1alpha1.SyncStatusCodeUnknown, compRes.syncStatus.Status)
		require.Len(t, app.Status.Conditions, 1)
		assert.Equal(t, v1alpha1.ApplicationConditionComparisonError, app.Status.Conditions[0].Type)
		assert.Contains(t, app.Status.Conditions[0].Message, "error resolving schema of Widget/w: failed to load OpenAPI schema for example.com/v1")
		assert.Contains(t, app.Status.Conditions[0].Message, "connection refused")
	})
}

// TestCompareAppStateRepoError tests the case when CompareAppState notices a repo error
func TestCompareAppStateRepoError(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{manifestResponses: make([]*apiclient.ManifestResponse, 3)}, errors.New("test repo error"))
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	assert.Nil(t, compRes)
	require.EqualError(t, err, ErrCompareStateRepo.Error())

	// expect to still get compare state error to as inside grace period
	compRes, err = ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	assert.Nil(t, compRes)
	require.EqualError(t, err, ErrCompareStateRepo.Error())

	// backdate the first-seen error past the grace period instead of sleeping through it
	manager := ctrl.appStateManager.(*appStateManager)
	manager.repoErrorCache.Store(app.Name, time.Now().Add(-manager.repoErrorGracePeriod-time.Second))
	// expect to not get error as outside of grace period, but status should be unknown
	compRes, err = ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	assert.NotNil(t, compRes)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.SyncStatusCodeUnknown, compRes.syncStatus.Status)
}

// TestCompareAppStateNamespaceMetadataDiffers tests comparison when managed namespace metadata differs
func TestCompareAppStateNamespaceMetadataDiffers(t *testing.T) {
	app := newFakeApp()
	app.Spec.SyncPolicy.ManagedNamespaceMetadata = &v1alpha1.ManagedNamespaceMetadata{
		Labels: map[string]string{
			"foo": "bar",
		},
		Annotations: map[string]string{
			"foo": "bar",
		},
	}
	app.Status.OperationState = &v1alpha1.OperationState{
		SyncResult: &v1alpha1.SyncOperationResult{},
	}

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, compRes.syncStatus.Status)
	assert.Empty(t, compRes.resources)
	assert.Empty(t, compRes.managedResources)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateNamespaceMetadataDiffers tests comparison when managed namespace metadata differs to live and manifest ns
func TestCompareAppStateNamespaceMetadataDiffersToManifest(t *testing.T) {
	ns := NewNamespace()
	ns.SetName(test.FakeDestNamespace)
	ns.SetNamespace(test.FakeDestNamespace)
	ns.SetAnnotations(map[string]string{"bar": "bat"})

	app := newFakeApp()
	app.Spec.SyncPolicy.ManagedNamespaceMetadata = &v1alpha1.ManagedNamespaceMetadata{
		Labels: map[string]string{
			"foo": "bar",
		},
		Annotations: map[string]string{
			"foo": "bar",
		},
	}
	app.Status.OperationState = &v1alpha1.OperationState{
		SyncResult: &v1alpha1.SyncOperationResult{},
	}

	liveNs := ns.DeepCopy()
	liveNs.SetAnnotations(nil)

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{toJSON(t, liveNs)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(ns): ns,
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, compRes.syncStatus.Status)
	assert.Len(t, compRes.resources, 1)
	assert.Len(t, compRes.managedResources, 1)
	assert.NotNil(t, compRes.diffResultList)
	assert.Len(t, compRes.diffResultList.Diffs, 1)

	result := NewNamespace()
	require.NoError(t, json.Unmarshal(compRes.diffResultList.Diffs[0].PredictedLive, result))

	labels := result.GetLabels()
	delete(labels, "kubernetes.io/metadata.name")

	assert.Equal(t, map[string]string{}, labels)
	// Manifests override definitions in managedNamespaceMetadata
	assert.Equal(t, map[string]string{"bar": "bat"}, result.GetAnnotations())
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateNamespaceMetadata tests comparison when managed namespace metadata differs to live
func TestCompareAppStateNamespaceMetadata(t *testing.T) {
	ns := NewNamespace()
	ns.SetName(test.FakeDestNamespace)
	ns.SetNamespace(test.FakeDestNamespace)
	ns.SetAnnotations(map[string]string{"bar": "bat"})

	app := newFakeApp()
	app.Spec.SyncPolicy.ManagedNamespaceMetadata = &v1alpha1.ManagedNamespaceMetadata{
		Labels: map[string]string{
			"foo": "bar",
		},
		Annotations: map[string]string{
			"foo": "bar",
		},
	}
	app.Status.OperationState = &v1alpha1.OperationState{
		SyncResult: &v1alpha1.SyncOperationResult{},
	}

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(ns): ns,
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, compRes.syncStatus.Status)
	assert.Len(t, compRes.resources, 1)
	assert.Len(t, compRes.managedResources, 1)
	assert.NotNil(t, compRes.diffResultList)
	assert.Len(t, compRes.diffResultList.Diffs, 1)

	result := NewNamespace()
	require.NoError(t, json.Unmarshal(compRes.diffResultList.Diffs[0].PredictedLive, result))

	labels := result.GetLabels()
	delete(labels, "kubernetes.io/metadata.name")

	assert.Equal(t, map[string]string{"foo": "bar"}, labels)
	assert.Equal(t, map[string]string{"argocd.argoproj.io/sync-options": "ServerSideApply=true", "bar": "bat", "foo": "bar"}, result.GetAnnotations())
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateNamespaceMetadataIsTheSame tests comparison when managed namespace metadata is the same
func TestCompareAppStateNamespaceMetadataIsTheSame(t *testing.T) {
	app := newFakeApp()
	app.Spec.SyncPolicy.ManagedNamespaceMetadata = &v1alpha1.ManagedNamespaceMetadata{
		Labels: map[string]string{
			"foo": "bar",
		},
		Annotations: map[string]string{
			"foo": "bar",
		},
	}
	app.Status.OperationState = &v1alpha1.OperationState{
		SyncResult: &v1alpha1.SyncOperationResult{
			ManagedNamespaceMetadata: &v1alpha1.ManagedNamespaceMetadata{
				Labels: map[string]string{
					"foo": "bar",
				},
				Annotations: map[string]string{
					"foo": "bar",
				},
			},
		},
	}

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
	assert.Empty(t, compRes.resources)
	assert.Empty(t, compRes.managedResources)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateMissing tests when there is a manifest defined in the repo which doesn't exist in live
func TestCompareAppStateMissing(t *testing.T) {
	app := newFakeApp()
	data := fakeData{
		apps: []runtime.Object{app},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{PodManifest},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, compRes.syncStatus.Status)
	assert.Len(t, compRes.resources, 1)
	assert.Len(t, compRes.managedResources, 1)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateResourceSelector tests that a managed resource filtered out by a configured
// resource selector is excluded from the target state and reported with an ExcludedResourceWarning
func TestCompareAppStateResourceSelector(t *testing.T) {
	labeledPodManifest := `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"my-pod","labels":{"app":"my-app"}}}`

	compare := func(t *testing.T, manifest string, selector string) (*comparisonResult, *v1alpha1.Application) {
		t.Helper()
		app := newFakeApp()
		data := fakeData{
			apps: []runtime.Object{app},
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{manifest},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
			},
			managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
			configMapData: map[string]string{
				"resource.selectors": fmt.Sprintf("- kinds: [\"Pod\"]\n  selector: %q\n", selector),
			},
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{""}, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, false, false, nil, false)
		require.NoError(t, err)
		return compRes, app
	}

	t.Run("resource not matching the selector is excluded", func(t *testing.T) {
		// PodManifest has no labels, so it does not match
		compRes, app := compare(t, PodManifest, "app=my-app")

		require.Len(t, app.Status.Conditions, 1)
		assert.Equal(t, v1alpha1.ApplicationConditionExcludedResourceWarning, app.Status.Conditions[0].Type)
		assert.Contains(t, app.Status.Conditions[0].Message, `Resource /Pod my-pod does not match the resource selector "app=my-app" in the settings`)
		// an unwatched target would be OutOfSync forever and loop self-heal (#31038)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
		assert.Empty(t, compRes.resources)
		assert.Empty(t, compRes.managedResources)
	})

	t.Run("live resource still matching the selector is not pruned", func(t *testing.T) {
		// the label was removed in Git, but the live pod still has it and so is still watched
		livePod := NewPod()
		livePod.SetNamespace(test.FakeDestNamespace)
		livePod.SetLabels(map[string]string{"app": "my-app", common.LabelKeyAppInstance: "my-app"})
		app := newFakeApp()
		data := fakeData{
			apps: []runtime.Object{app},
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{PodManifest},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
			},
			managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
				kube.GetResourceKey(livePod): livePod,
			},
			configMapData: map[string]string{
				"resource.selectors": "- kinds: [\"Pod\"]\n  selector: \"app=my-app\"\n",
			},
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{""}, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, false, false, nil, false)
		require.NoError(t, err)

		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
		assert.Empty(t, compRes.resources)
		assert.Empty(t, compRes.managedResources)
	})

	t.Run("resource matching the selector is not reported", func(t *testing.T) {
		compRes, app := compare(t, labeledPodManifest, "app=my-app")

		assert.Empty(t, app.Status.Conditions)
		assert.Len(t, compRes.resources, 1)
	})

	t.Run("selector of another kind is ignored", func(t *testing.T) {
		app := newFakeApp()
		data := fakeData{
			apps: []runtime.Object{app},
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{PodManifest},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
			},
			managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
			configMapData: map[string]string{
				"resource.selectors": "- kinds: [\"Service\"]\n  selector: \"app=my-app\"\n",
			},
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		_, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{""}, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, false, false, nil, false)
		require.NoError(t, err)
		assert.Empty(t, app.Status.Conditions)
	})
}

// TestCompareAppStateExtra tests when there is an extra object in live but not defined in git
func TestCompareAppStateExtra(t *testing.T) {
	pod := NewPod()
	pod.SetNamespace(test.FakeDestNamespace)
	app := newFakeApp()
	key := kube.ResourceKey{Group: "", Kind: "Pod", Namespace: test.FakeDestNamespace, Name: app.Name}
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			key: pod,
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, compRes.syncStatus.Status)
	assert.Len(t, compRes.resources, 1)
	assert.Len(t, compRes.managedResources, 1)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateHook checks that hooks are detected during manifest generation, and not
// considered as part of resources when assessing Synced status
func TestCompareAppStateHook(t *testing.T) {
	pod := NewPod()
	pod.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "PreSync"})
	podBytes, _ := json.Marshal(pod)
	app := newFakeApp()
	data := fakeData{
		apps: []runtime.Object{app},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(podBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
	assert.Empty(t, compRes.resources)
	assert.Empty(t, compRes.managedResources)
	assert.Len(t, compRes.reconciliationResult.Hooks, 1)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateSkipHook checks that skipped resources are detected during manifest generation, and not
// considered as part of resources when assessing Synced status
func TestCompareAppStateSkipHook(t *testing.T) {
	pod := NewPod()
	pod.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "Skip"})
	podBytes, _ := json.Marshal(pod)
	app := newFakeApp()
	data := fakeData{
		apps: []runtime.Object{app},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{string(podBytes)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
	assert.Len(t, compRes.resources, 1)
	assert.Len(t, compRes.managedResources, 1)
	assert.Empty(t, compRes.reconciliationResult.Hooks)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateSyncHookSyncWave tests that Sync hooks display correct SyncWave
// This is the specific case from issue #26208
func TestCompareAppStateSyncHookSyncWave(t *testing.T) {
	tests := []struct {
		name             string
		hookType         string
		syncWave         string
		expectedSyncWave int64
	}{
		{
			name:             "Sync hook with wave 2",
			hookType:         "Sync",
			syncWave:         "2",
			expectedSyncWave: 2,
		},
		{
			name:             "PreSync hook with wave 1",
			hookType:         "PreSync",
			syncWave:         "1",
			expectedSyncWave: 1,
		},
		{
			name:             "PostSync hook with negative wave",
			hookType:         "PostSync",
			syncWave:         "-1",
			expectedSyncWave: -1,
		},
		{
			name:             "Sync hook without explicit wave",
			hookType:         "Sync",
			syncWave:         "",
			expectedSyncWave: 0, // default
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newFakeApp()

			// Create hook pod with annotations
			hookPod := NewPod()
			hookPod.SetNamespace(test.FakeDestNamespace)
			annot := map[string]string{
				synccommon.AnnotationKeyHook: tt.hookType,
			}
			if tt.syncWave != "" {
				annot[synccommon.AnnotationSyncWave] = tt.syncWave
			}
			hookPod.SetAnnotations(annot)

			// The hook exists in live state (already created by previous sync)
			livePod := hookPod.DeepCopy()

			data := fakeData{
				apps: []runtime.Object{app},
				manifestResponse: &apiclient.ManifestResponse{
					Manifests: []string{toJSON(t, hookPod)},
					Namespace: test.FakeDestNamespace,
					Server:    test.FakeClusterURL,
					Revision:  "abc123",
				},
				managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
					kube.GetResourceKey(livePod): livePod,
				},
			}

			ctrl := newFakeController(t.Context(), &data, nil)
			sources := []v1alpha1.ApplicationSource{app.Spec.GetSource()}
			revisions := []string{""}

			compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
			require.NoError(t, err)
			require.NotNil(t, compRes)

			// For hooks, they go into reconciliationResult.Hooks, not resources
			// But we should also check resources if the hook appears there
			for _, res := range compRes.resources {
				if res.Hook {
					assert.Equal(t, tt.expectedSyncWave, res.SyncWave,
						"Hook SyncWave should be %d but got %d", tt.expectedSyncWave, res.SyncWave)
				}
			}
		})
	}
}

func TestCompareAppStateRequireDeletion(t *testing.T) {
	obj1 := NewPod()
	obj1.SetName("my-pod-1")
	obj1.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-options": "Delete=confirm"})
	obj2 := NewPod()
	obj2.SetName("my-pod-2")
	obj2.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-options": "Prune=confirm"})
	obj3 := NewPod()
	obj3.SetName("my-pod-3")

	app := newFakeApp()
	data := fakeData{
		apps: []runtime.Object{app},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{toJSON(t, obj1), toJSON(t, obj2), toJSON(t, obj3)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(obj1): obj1,
			kube.GetResourceKey(obj2): obj2,
			kube.GetResourceKey(obj3): obj3,
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, compRes.syncStatus.Status)
	assert.Len(t, compRes.resources, 3)
	assert.Len(t, compRes.managedResources, 3)
	assert.Empty(t, app.Status.Conditions)

	countRequireDeletion := 0
	for _, res := range compRes.resources {
		if res.RequiresDeletionConfirmation {
			countRequireDeletion++
		}
	}
	assert.Equal(t, 2, countRequireDeletion)
}

// checks that ignore resources are detected, but excluded from status
func TestCompareAppStateCompareOptionIgnoreExtraneous(t *testing.T) {
	pod := NewPod()
	pod.SetAnnotations(map[string]string{common.AnnotationCompareOptions: "IgnoreExtraneous"})
	app := newFakeApp()
	data := fakeData{
		apps: []runtime.Object{app},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)

	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.NotNil(t, compRes)
	assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
	assert.Empty(t, compRes.resources)
	assert.Empty(t, compRes.managedResources)
	assert.Empty(t, app.Status.Conditions)
}

// TestCompareAppStateExtraHook tests when there is an extra _hook_ object in live but not defined in git
func TestCompareAppStateExtraHook(t *testing.T) {
	pod := NewPod()
	pod.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "PreSync"})
	pod.SetNamespace(test.FakeDestNamespace)
	app := newFakeApp()
	key := kube.ResourceKey{Group: "", Kind: "Pod", Namespace: test.FakeDestNamespace, Name: app.Name}
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			key: pod,
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.NotNil(t, compRes)
	assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
	assert.Len(t, compRes.resources, 1)
	assert.Len(t, compRes.managedResources, 1)
	assert.Empty(t, compRes.reconciliationResult.Hooks)
	assert.Empty(t, app.Status.Conditions)
}

// TestAppRevisions tests that revisions are properly propagated for a single source app
func TestAppRevisionsSingleSource(t *testing.T) {
	obj1 := NewPod()
	obj1.SetNamespace(test.FakeDestNamespace)
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{toJSON(t, obj1)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)

	app := newFakeApp()
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, app.Spec.GetSources(), false, false, nil, app.Spec.HasMultipleSources())
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.NotEmpty(t, compRes.syncStatus.Revision)
	assert.Empty(t, compRes.syncStatus.Revisions)
}

// TestAppRevisions tests that revisions are properly propagated for a multi source app
func TestAppRevisionsMultiSource(t *testing.T) {
	obj1 := NewPod()
	obj1.SetNamespace(test.FakeDestNamespace)
	data := fakeData{
		manifestResponses: []*apiclient.ManifestResponse{
			{
				Manifests: []string{toJSON(t, obj1)},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
			},
			{
				Manifests: []string{toJSON(t, obj1)},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "def456",
			},
			{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "ghi789",
			},
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)

	app := newFakeMultiSourceApp()
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, app.Spec.GetSources(), false, false, nil, app.Spec.HasMultipleSources())
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.Empty(t, compRes.syncStatus.Revision)
	assert.Len(t, compRes.syncStatus.Revisions, 3)
	assert.Equal(t, "abc123", compRes.syncStatus.Revisions[0])
	assert.Equal(t, "def456", compRes.syncStatus.Revisions[1])
	assert.Equal(t, "ghi789", compRes.syncStatus.Revisions[2])
}

func toJSON(t *testing.T, obj *unstructured.Unstructured) string {
	t.Helper()
	data, err := json.Marshal(obj)
	require.NoError(t, err)
	return string(data)
}

func TestCompareAppStateDuplicatedNamespacedResources(t *testing.T) {
	obj1 := NewPod()
	obj1.SetNamespace(test.FakeDestNamespace)
	obj2 := NewPod()
	obj3 := NewPod()
	obj3.SetNamespace("kube-system")
	obj4 := NewPod()
	obj4.SetGenerateName("my-pod")
	obj4.SetName("")
	obj5 := NewPod()
	obj5.SetName("")
	obj5.SetGenerateName("my-pod")

	app := newFakeApp()
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{toJSON(t, obj1), toJSON(t, obj2), toJSON(t, obj3), toJSON(t, obj4), toJSON(t, obj5)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(obj1): obj1,
			kube.GetResourceKey(obj3): obj3,
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.NotNil(t, compRes)
	assert.Len(t, app.Status.Conditions, 1)
	assert.NotNil(t, app.Status.Conditions[0].LastTransitionTime)
	assert.Equal(t, v1alpha1.ApplicationConditionRepeatedResourceWarning, app.Status.Conditions[0].Type)
	assert.Equal(t, "Resource /Pod/fake-dest-ns/my-pod appeared 2 times among application resources.", app.Status.Conditions[0].Message)
	assert.Len(t, compRes.resources, 4)
}

func TestCompareAppStateManagedNamespaceMetadataWithLiveNsDoesNotGetPruned(t *testing.T) {
	app := newFakeApp()
	app.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
		ManagedNamespaceMetadata: &v1alpha1.ManagedNamespaceMetadata{
			Labels:      nil,
			Annotations: nil,
		},
	}

	ns := NewNamespace()
	ns.SetName(test.FakeDestNamespace)
	ns.SetNamespace(test.FakeDestNamespace)
	ns.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-options": "ServerSideApply=true"})

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(ns): ns,
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{}, app.Spec.Sources, false, false, nil, false)
	require.NoError(t, err)

	assert.NotNil(t, compRes)
	assert.Empty(t, app.Status.Conditions)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	// Ensure that ns does not get pruned
	assert.NotNil(t, compRes.reconciliationResult.Target[0])
	assert.Equal(t, compRes.reconciliationResult.Target[0].GetName(), ns.GetName())
	assert.Equal(t, compRes.reconciliationResult.Target[0].GetAnnotations(), ns.GetAnnotations())
	assert.Equal(t, compRes.reconciliationResult.Target[0].GetLabels(), ns.GetLabels())
	assert.Len(t, compRes.resources, 1)
	assert.Len(t, compRes.managedResources, 1)
}

var defaultProj = v1alpha1.AppProject{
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

// TestCompareAppStateWithManifestGeneratePath tests that it compares revisions when the manifest-generate-path annotation is set.
func TestCompareAppStateWithManifestGeneratePath(t *testing.T) {
	app := newFakeApp()
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Status.Sync = v1alpha1.SyncStatus{
		Revision: "abc123",
		Status:   v1alpha1.SyncStatusCodeSynced,
	}

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{},
	}

	ctrl := newFakeController(t.Context(), &data, nil)
	revisions := make([]string, 0)
	revisions = append(revisions, "abc123")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, app.Spec.GetSources(), false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
	assert.Equal(t, "abc123", compRes.syncStatus.Revision)
}

func TestSetHealth(t *testing.T) {
	app := newFakeApp()
	deployment := kube.MustToUnstructured(&appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "demo",
		Namespace:  "default",
	})
	ctrl := newFakeController(t.Context(), &fakeData{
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
	}, nil)

	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.Equal(t, health.HealthStatusHealthy, compRes.healthStatus)
}

func TestPreserveStatusTimestamp(t *testing.T) {
	timestamp := metav1.Now()
	app := newFakeAppWithHealthAndTime(health.HealthStatusHealthy, timestamp)
	deployment := kube.MustToUnstructured(&appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "demo",
		Namespace:  "default",
	})
	ctrl := newFakeController(t.Context(), &fakeData{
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
	}, nil)

	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.Equal(t, health.HealthStatusHealthy, compRes.healthStatus)
}

func TestSetHealthSelfReferencedApp(t *testing.T) {
	app := newFakeApp()
	unstructuredApp := kube.MustToUnstructured(app)
	deployment := kube.MustToUnstructured(&appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "demo",
		Namespace:  "default",
	})
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(deployment):      deployment,
			kube.GetResourceKey(unstructuredApp): unstructuredApp,
		},
	}, nil)

	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.Equal(t, health.HealthStatusHealthy, compRes.healthStatus)
}

func TestSetManagedResourcesWithOrphanedResources(t *testing.T) {
	proj := defaultProj.DeepCopy()
	proj.Spec.OrphanedResources = &v1alpha1.OrphanedResourcesMonitorSettings{}

	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, proj},
		namespacedResources: map[kube.ResourceKey]namespacedResource{
			kube.NewResourceKey("apps", kube.DeploymentKind, app.Namespace, "guestbook"): {
				ResourceNode: v1alpha1.ResourceNode{
					ResourceRef: v1alpha1.ResourceRef{Kind: kube.DeploymentKind, Name: "guestbook", Namespace: app.Namespace},
				},
				AppName: "",
			},
		},
	}, nil)

	tree, err := ctrl.setAppManagedResources(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, &comparisonResult{managedResources: make([]managedResource, 0)})

	require.NoError(t, err)
	assert.Len(t, tree.OrphanedNodes, 1)
	assert.Equal(t, "guestbook", tree.OrphanedNodes[0].Name)
	assert.Equal(t, app.Namespace, tree.OrphanedNodes[0].Namespace)
}

func TestSetManagedResourcesWithResourcesOfAnotherApp(t *testing.T) {
	proj := defaultProj.DeepCopy()
	proj.Spec.OrphanedResources = &v1alpha1.OrphanedResourcesMonitorSettings{}

	app1 := newFakeApp()
	app1.Name = "app1"
	app2 := newFakeApp()
	app2.Name = "app2"

	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app1, app2, proj},
		namespacedResources: map[kube.ResourceKey]namespacedResource{
			kube.NewResourceKey("apps", kube.DeploymentKind, app2.Namespace, "guestbook"): {
				ResourceNode: v1alpha1.ResourceNode{
					ResourceRef: v1alpha1.ResourceRef{Kind: kube.DeploymentKind, Name: "guestbook", Namespace: app2.Namespace},
				},
				AppName: "app2",
			},
		},
	}, nil)

	tree, err := ctrl.setAppManagedResources(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app1, &comparisonResult{managedResources: make([]managedResource, 0)})

	require.NoError(t, err)
	assert.Empty(t, tree.OrphanedNodes)
}

func TestReturnUnknownComparisonStateOnSettingLoadError(t *testing.T) {
	proj := defaultProj.DeepCopy()
	proj.Spec.OrphanedResources = &v1alpha1.OrphanedResourcesMonitorSettings{}

	app := newFakeApp()

	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, proj},
		configMapData: map[string]string{
			"resource.customizations": "invalid setting",
		},
	}, nil)

	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)

	assert.Equal(t, health.HealthStatusUnknown, compRes.healthStatus)
	assert.Equal(t, v1alpha1.SyncStatusCodeUnknown, compRes.syncStatus.Status)
}

func TestSetManagedResourcesKnownOrphanedResourceExceptions(t *testing.T) {
	proj := defaultProj.DeepCopy()
	proj.Spec.OrphanedResources = &v1alpha1.OrphanedResourcesMonitorSettings{}
	proj.Spec.SourceNamespaces = []string{"default"}

	app := newFakeApp()
	app.Namespace = "default"

	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, proj},
		namespacedResources: map[kube.ResourceKey]namespacedResource{
			kube.NewResourceKey("apps", kube.DeploymentKind, app.Namespace, "guestbook"): {
				ResourceNode: v1alpha1.ResourceNode{ResourceRef: v1alpha1.ResourceRef{Group: "apps", Kind: kube.DeploymentKind, Name: "guestbook", Namespace: app.Namespace}},
			},
			kube.NewResourceKey("", kube.ServiceAccountKind, app.Namespace, "default"): {
				ResourceNode: v1alpha1.ResourceNode{ResourceRef: v1alpha1.ResourceRef{Kind: kube.ServiceAccountKind, Name: "default", Namespace: app.Namespace}},
			},
			kube.NewResourceKey("", kube.ServiceKind, app.Namespace, "kubernetes"): {
				ResourceNode: v1alpha1.ResourceNode{ResourceRef: v1alpha1.ResourceRef{Kind: kube.ServiceAccountKind, Name: "kubernetes", Namespace: app.Namespace}},
			},
		},
	}, nil)

	tree, err := ctrl.setAppManagedResources(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, &comparisonResult{managedResources: make([]managedResource, 0)})

	require.NoError(t, err)
	assert.Len(t, tree.OrphanedNodes, 1)
	assert.Equal(t, "guestbook", tree.OrphanedNodes[0].Name)
}

func Test_appStateManager_persistRevisionHistory(t *testing.T) {
	app := newFakeApp()
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app},
	}, nil)
	manager := ctrl.appStateManager.(*appStateManager)
	setRevisionHistoryLimit := func(value int) {
		if value < 0 {
			value = 0
		}
		i := int64(value)
		app.Spec.RevisionHistoryLimit = &i
	}
	addHistory := func() {
		err := manager.persistRevisionHistory(app, "my-revision", v1alpha1.ApplicationSource{}, []string{}, []v1alpha1.ApplicationSource{}, false, &v1alpha1.OperationState{Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}})
		require.NoError(t, err)
	}
	addHistory()
	assert.Len(t, app.Status.History, 1)
	addHistory()
	assert.Len(t, app.Status.History, 2)
	addHistory()
	assert.Len(t, app.Status.History, 3)
	addHistory()
	assert.Len(t, app.Status.History, 4)
	addHistory()
	assert.Len(t, app.Status.History, 5)
	addHistory()
	assert.Len(t, app.Status.History, 6)
	addHistory()
	assert.Len(t, app.Status.History, 7)
	addHistory()
	assert.Len(t, app.Status.History, 8)
	addHistory()
	assert.Len(t, app.Status.History, 9)
	addHistory()
	assert.Len(t, app.Status.History, 10)
	// default limit is 10
	addHistory()
	assert.Len(t, app.Status.History, 10)
	// increase limit
	setRevisionHistoryLimit(11)
	addHistory()
	assert.Len(t, app.Status.History, 11)
	// decrease limit
	setRevisionHistoryLimit(9)
	addHistory()
	assert.Len(t, app.Status.History, 9)

	metav1NowTime := metav1.NewTime(time.Now())
	err := manager.persistRevisionHistory(app, "my-revision", v1alpha1.ApplicationSource{}, []string{}, []v1alpha1.ApplicationSource{}, false, &v1alpha1.OperationState{StartedAt: metav1NowTime, Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}})
	require.NoError(t, err)
	assert.Equal(t, app.Status.History.LastRevisionHistory().DeployStartedAt, &metav1NowTime)

	// negative limit to 0
	setRevisionHistoryLimit(-1)
	addHistory()
	assert.Empty(t, app.Status.History)
}

func Test_appStateManager_persistRevisionHistory_rolledBackRevision(t *testing.T) {
	newManager := func(t *testing.T, app *v1alpha1.Application) *appStateManager {
		t.Helper()
		ctrl := newFakeController(t.Context(), &fakeData{apps: []runtime.Object{app}}, nil)
		return ctrl.appStateManager.(*appStateManager)
	}
	getApp := func(t *testing.T, manager *appStateManager, app *v1alpha1.Application) *v1alpha1.Application {
		t.Helper()
		persisted, err := manager.appclientset.ArgoprojV1alpha1().Applications(app.Namespace).Get(t.Context(), app.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return persisted
	}
	rollbackState := func(from string, froms []string) *v1alpha1.OperationState {
		return &v1alpha1.OperationState{Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{
			RolledBackFromRevision:  from,
			RolledBackFromRevisions: froms,
		}}}
	}
	plainState := func() *v1alpha1.OperationState {
		return &v1alpha1.OperationState{Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}}
	}

	t.Run("rollback records the revision it rolled back from", func(t *testing.T) {
		app := newFakeApp()
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "good", v1alpha1.ApplicationSource{}, nil, nil, false, rollbackState("bad", nil))
		require.NoError(t, err)

		assert.Equal(t, "bad", app.Status.RolledBackRevision)
		assert.Empty(t, app.Status.RolledBackRevisions)
		persisted := getApp(t, manager, app)
		assert.Equal(t, "bad", persisted.Status.RolledBackRevision)
		assert.Empty(t, persisted.Status.RolledBackRevisions)
		assert.Equal(t, "good", persisted.Status.History.LastRevisionHistory().Revision)
	})

	t.Run("multi-source rollback records the revisions it rolled back from", func(t *testing.T) {
		app := newFakeMultiSourceApp()
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "", v1alpha1.ApplicationSource{}, []string{"g1", "g2"}, app.Spec.Sources, true, rollbackState("", []string{"b1", "b2"}))
		require.NoError(t, err)

		assert.Empty(t, app.Status.RolledBackRevision)
		assert.Equal(t, []string{"b1", "b2"}, app.Status.RolledBackRevisions)
		persisted := getApp(t, manager, app)
		assert.Equal(t, []string{"b1", "b2"}, persisted.Status.RolledBackRevisions)
	})

	t.Run("a later successful sync clears the record", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = "bad"
		app.Status.RolledBackRevisions = []string{"bad"}
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "fixed", v1alpha1.ApplicationSource{}, nil, nil, false, plainState())
		require.NoError(t, err)

		assert.Empty(t, app.Status.RolledBackRevision)
		assert.Empty(t, app.Status.RolledBackRevisions)
		persisted := getApp(t, manager, app)
		assert.Empty(t, persisted.Status.RolledBackRevision)
		assert.Empty(t, persisted.Status.RolledBackRevisions)
	})

	t.Run("a later rollback overwrites the record", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = "bad1"
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "older", v1alpha1.ApplicationSource{}, nil, nil, false, rollbackState("bad2", nil))
		require.NoError(t, err)

		assert.Equal(t, "bad2", getApp(t, manager, app).Status.RolledBackRevision)
	})

	t.Run("a zero revision history limit keeps the record", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.RevisionHistoryLimit = new(int64(0))
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "good", v1alpha1.ApplicationSource{}, nil, nil, false, rollbackState("bad", nil))
		require.NoError(t, err)

		persisted := getApp(t, manager, app)
		assert.Empty(t, persisted.Status.History)
		assert.Equal(t, "bad", persisted.Status.RolledBackRevision)
	})

	t.Run("rollback generates a resume code for a Git source", func(t *testing.T) {
		app := newFakeApp()
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "good", v1alpha1.ApplicationSource{}, nil, nil, false, rollbackState("bad", nil))
		require.NoError(t, err)

		assert.Regexp(t, "^[a-z0-9]{16}$", app.Status.AutoSyncResumeCode)
		assert.Equal(t, app.Status.AutoSyncResumeCode, getApp(t, manager, app).Status.AutoSyncResumeCode)

		other := newFakeApp()
		otherManager := newManager(t, other)
		err = otherManager.persistRevisionHistory(other, "good", v1alpha1.ApplicationSource{}, nil, nil, false, rollbackState("bad", nil))
		require.NoError(t, err)
		assert.NotEqual(t, app.Status.AutoSyncResumeCode, other.Status.AutoSyncResumeCode)
	})

	t.Run("a rollback while a revision is still recorded keeps the resume code", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = "bad"
		app.Status.AutoSyncResumeCode = "k3v9x2m7q4t8w1zp"
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "older", v1alpha1.ApplicationSource{}, nil, nil, false, rollbackState("bad", nil))
		require.NoError(t, err)

		assert.Equal(t, "k3v9x2m7q4t8w1zp", getApp(t, manager, app).Status.AutoSyncResumeCode)
	})

	t.Run("a Helm chart source gets no resume code", func(t *testing.T) {
		app := newFakeApp()
		app.Spec.Source.Path = ""
		app.Spec.Source.Chart = "guestbook"
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "1.0.0", v1alpha1.ApplicationSource{}, nil, nil, false, rollbackState("2.0.0", nil))
		require.NoError(t, err)

		assert.Equal(t, "2.0.0", app.Status.RolledBackRevision)
		assert.Empty(t, getApp(t, manager, app).Status.AutoSyncResumeCode)
	})

	t.Run("a later successful sync clears the resume code", func(t *testing.T) {
		app := newFakeApp()
		app.Status.RolledBackRevision = "bad"
		app.Status.AutoSyncResumeCode = "k3v9x2m7q4t8w1zp"
		manager := newManager(t, app)

		err := manager.persistRevisionHistory(app, "fixed", v1alpha1.ApplicationSource{}, nil, nil, false, plainState())
		require.NoError(t, err)

		assert.Empty(t, app.Status.AutoSyncResumeCode)
		assert.Empty(t, getApp(t, manager, app).Status.AutoSyncResumeCode)
	})
}

var projWithSourceIntegrity = v1alpha1.AppProject{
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
		SourceIntegrity: &v1alpha1.SourceIntegrity{
			Git: &v1alpha1.SourceIntegrityGit{
				Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
					GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
						Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
						Keys: []string{"4AEE18F83AFDEB23"},
					},
				}},
			},
		},
	},
}

func TestNoSourceIntegrity(t *testing.T) {
	t.Setenv("ARGOCD_GPG_ENABLED", "true")

	{
		app := newFakeApp()
		data := fakeData{
			manifestResponse: &apiclient.ManifestResponse{
				Manifests:             []string{},
				Namespace:             test.FakeDestNamespace,
				Server:                test.FakeClusterURL,
				Revision:              "abc123",
				SourceIntegrityResult: nil, // No verification requested
				//nolint:staticcheck // SA1019: VerifyResult is deprecated, but we still need to support it for backward compatibility.
				VerifyResult: "",
			},
			managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		sources := make([]v1alpha1.ApplicationSource, 0)
		sources = append(sources, app.Spec.GetSource())
		revisions := make([]string, 0)
		revisions = append(revisions, "")
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
		require.NoError(t, err)
		assert.NotNil(t, compRes)
		assert.NotNil(t, compRes.syncStatus)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
		assert.Empty(t, compRes.resources)
		assert.Empty(t, compRes.managedResources)
		assert.Empty(t, app.Status.Conditions)
	}
}

func TestValidSourceIntegrity(t *testing.T) {
	t.Setenv("ARGOCD_GPG_ENABLED", "true")

	// Source integrity required, and it is valid - sync!
	{
		app := newFakeApp()
		data := fakeData{
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
				SourceIntegrityResult: &v1alpha1.SourceIntegrityCheckResult{Checks: []v1alpha1.SourceIntegrityCheckResultItem{{
					Name:     "Some/check",
					Problems: []string{}, // Valid
				}}},
			},
			managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		sources := make([]v1alpha1.ApplicationSource, 0)
		sources = append(sources, app.Spec.GetSource())
		revisions := make([]string, 0)
		revisions = append(revisions, "")
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &projWithSourceIntegrity, revisions, sources, false, false, nil, false)
		require.NoError(t, err)
		assert.NotNil(t, compRes)
		assert.NotNil(t, compRes.syncStatus)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
		assert.Empty(t, compRes.resources)
		assert.Empty(t, compRes.managedResources)
		assert.Empty(t, app.Status.Conditions)
	}
	// Source integrity required, not valid - do not sync
	{
		app := newFakeApp()
		data := fakeData{
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
				SourceIntegrityResult: &v1alpha1.SourceIntegrityCheckResult{Checks: []v1alpha1.SourceIntegrityCheckResultItem{{
					Name:     "Some/check",
					Problems: []string{"The thing have failed to validate!"},
				}}},
			},
			managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		sources := make([]v1alpha1.ApplicationSource, 0)
		sources = append(sources, app.Spec.GetSource())
		revisions := make([]string, 0)
		revisions = append(revisions, "abc123")
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &projWithSourceIntegrity, revisions, sources, false, false, nil, false)
		require.NoError(t, err)
		assert.NotNil(t, compRes)
		assert.NotNil(t, compRes.syncStatus)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
		assert.Empty(t, compRes.resources)
		assert.Empty(t, compRes.managedResources)
		require.Len(t, app.Status.Conditions, 1)
		assert.Contains(t, app.Status.Conditions[0].Message, "Some/check: The thing have failed to validate!")
	}

	// Source integrity required, unknown key - do not sync
	{
		app := newFakeApp()
		data := fakeData{
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
				SourceIntegrityResult: &v1alpha1.SourceIntegrityCheckResult{Checks: []v1alpha1.SourceIntegrityCheckResultItem{{
					Name:     "Some/check",
					Problems: []string{"The thing have failed to validate!"},
				}}},
			},
			managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
		}
		ctrl := newFakeController(t.Context(), &data, nil)
		sources := make([]v1alpha1.ApplicationSource, 0)
		sources = append(sources, app.Spec.GetSource())
		revisions := make([]string, 0)
		revisions = append(revisions, "abc123")
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &projWithSourceIntegrity, revisions, sources, false, false, nil, false)
		require.NoError(t, err)
		assert.NotNil(t, compRes)
		assert.NotNil(t, compRes.syncStatus)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
		assert.Empty(t, compRes.resources)
		assert.Empty(t, compRes.managedResources)
		require.Len(t, app.Status.Conditions, 1)
		assert.Contains(t, app.Status.Conditions[0].Message, "The thing have failed to validate!")
	}

	t.Setenv("ARGOCD_GPG_ENABLED", "false")

	// Signature required and local manifests supplied and GPG subsystem is disabled - sync
	{
		app := newFakeApp()
		data := fakeData{
			manifestResponse: &apiclient.ManifestResponse{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
				SourceIntegrityResult: &v1alpha1.SourceIntegrityCheckResult{Checks: []v1alpha1.SourceIntegrityCheckResultItem{{
					Name:     "Some/check",
					Problems: []string{"The thing have failed to validate!"},
				}}},
			},
			managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
		}
		// it doesn't matter for our test whether local manifests are valid
		localManifests := []string{""}
		ctrl := newFakeController(t.Context(), &data, nil)
		sources := make([]v1alpha1.ApplicationSource, 0)
		sources = append(sources, app.Spec.GetSource())
		revisions := make([]string, 0)
		revisions = append(revisions, "abc123")
		compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &projWithSourceIntegrity, revisions, sources, false, false, localManifests, false)
		require.NoError(t, err)
		assert.NotNil(t, compRes)
		assert.NotNil(t, compRes.syncStatus)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, compRes.syncStatus.Status)
		assert.Empty(t, compRes.resources)
		assert.Empty(t, compRes.managedResources)
		assert.Empty(t, app.Status.Conditions)
	}
}

func TestComparisonResult_GetHealthStatus(t *testing.T) {
	status := health.HealthStatusMissing
	res := comparisonResult{
		healthStatus: status,
	}

	assert.Equal(t, status, res.GetHealthStatus())
}

func TestComparisonResult_GetSyncStatus(t *testing.T) {
	status := &v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync}
	res := comparisonResult{
		syncStatus: status,
	}

	assert.Equal(t, status, res.GetSyncStatus())
}

func TestIsLiveResourceManaged(t *testing.T) {
	t.Parallel()

	managedObj := kube.MustToUnstructured(&corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       "configmap1",
		Namespace:  "default",
		Annotations: map[string]string{
			common.AnnotationKeyAppInstance: "guestbook:/ConfigMap:default/configmap1",
		},
	})
	managedObjWithLabel := kube.MustToUnstructured(&corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       "configmap1",
		Namespace:  "default",
		Labels: map[string]string{
			common.LabelKeyAppInstance: "guestbook",
		},
	})
	unmanagedObjWrongName := kube.MustToUnstructured(&corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       "configmap2",
		Namespace:  "default",
		Annotations: map[string]string{
			common.AnnotationKeyAppInstance: "guestbook:/ConfigMap:default/configmap1",
		},
	})
	unmanagedObjWrongKind := kube.MustToUnstructured(&corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       "configmap2",
		Namespace:  "default",
		Annotations: map[string]string{
			common.AnnotationKeyAppInstance: "guestbook:/Service:default/configmap2",
		},
	})
	unmanagedObjWrongGroup := kube.MustToUnstructured(&corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       "configmap2",
		Namespace:  "default",
		Annotations: map[string]string{
			common.AnnotationKeyAppInstance: "guestbook:apps/ConfigMap:default/configmap2",
		},
	})
	unmanagedObjWrongNamespace := kube.MustToUnstructured(&corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Name:       "configmap2",
		Namespace:  "default",
		Annotations: map[string]string{
			common.AnnotationKeyAppInstance: "guestbook:/ConfigMap:fakens/configmap2",
		},
	})
	managedWrongAPIGroup := kube.MustToUnstructured(&networkingv1.Ingress{
		APIVersion: "networking.k8s.io/v1",
		Kind:       "Ingress",
		Name:       "some-ingress",
		Namespace:  "default",
		Annotations: map[string]string{
			common.AnnotationKeyAppInstance: "guestbook:extensions/Ingress:default/some-ingress",
		},
	})
	ctrl := newFakeController(t.Context(), &fakeData{
		apps: []runtime.Object{app, &defaultProj},
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: map[kube.ResourceKey]*unstructured.Unstructured{
			kube.GetResourceKey(managedObj):                 managedObj,
			kube.GetResourceKey(unmanagedObjWrongName):      unmanagedObjWrongName,
			kube.GetResourceKey(unmanagedObjWrongKind):      unmanagedObjWrongKind,
			kube.GetResourceKey(unmanagedObjWrongGroup):     unmanagedObjWrongGroup,
			kube.GetResourceKey(unmanagedObjWrongNamespace): unmanagedObjWrongNamespace,
		},
	}, nil)

	manager := ctrl.appStateManager.(*appStateManager)
	appName := "guestbook"

	t.Run("will return true if trackingid matches the resource", func(t *testing.T) {
		// given
		t.Parallel()
		configObj := managedObj.DeepCopy()

		// then
		assert.True(t, manager.isSelfReferencedObj(managedObj, configObj, appName, v1alpha1.TrackingMethodLabel, ""))
		assert.True(t, manager.isSelfReferencedObj(managedObj, configObj, appName, v1alpha1.TrackingMethodAnnotation, ""))
	})
	t.Run("will return true if tracked with label", func(t *testing.T) {
		// given
		t.Parallel()
		configObj := managedObjWithLabel.DeepCopy()

		// then
		assert.True(t, manager.isSelfReferencedObj(managedObjWithLabel, configObj, appName, v1alpha1.TrackingMethodLabel, ""))
	})
	t.Run("will handle if trackingId has wrong resource name and config is nil", func(t *testing.T) {
		// given
		t.Parallel()

		// then
		assert.True(t, manager.isSelfReferencedObj(unmanagedObjWrongName, nil, appName, v1alpha1.TrackingMethodLabel, ""))
		assert.False(t, manager.isSelfReferencedObj(unmanagedObjWrongName, nil, appName, v1alpha1.TrackingMethodAnnotation, ""))
	})
	t.Run("will handle if trackingId has wrong resource group and config is nil", func(t *testing.T) {
		// given
		t.Parallel()

		// then
		assert.True(t, manager.isSelfReferencedObj(unmanagedObjWrongGroup, nil, appName, v1alpha1.TrackingMethodLabel, ""))
		assert.False(t, manager.isSelfReferencedObj(unmanagedObjWrongGroup, nil, appName, v1alpha1.TrackingMethodAnnotation, ""))
	})
	t.Run("will handle if trackingId has wrong kind and config is nil", func(t *testing.T) {
		// given
		t.Parallel()

		// then
		assert.True(t, manager.isSelfReferencedObj(unmanagedObjWrongKind, nil, appName, v1alpha1.TrackingMethodLabel, ""))
		assert.False(t, manager.isSelfReferencedObj(unmanagedObjWrongKind, nil, appName, v1alpha1.TrackingMethodAnnotation, ""))
	})
	t.Run("will handle if trackingId has wrong namespace and config is nil", func(t *testing.T) {
		// given
		t.Parallel()

		// then
		assert.True(t, manager.isSelfReferencedObj(unmanagedObjWrongNamespace, nil, appName, v1alpha1.TrackingMethodLabel, ""))
		assert.False(t, manager.isSelfReferencedObj(unmanagedObjWrongNamespace, nil, appName, v1alpha1.TrackingMethodAnnotationAndLabel, ""))
	})
	t.Run("will return true if live is nil", func(t *testing.T) {
		t.Parallel()
		assert.True(t, manager.isSelfReferencedObj(nil, nil, appName, v1alpha1.TrackingMethodAnnotation, ""))
	})

	t.Run("will handle upgrade in desired state APIGroup", func(t *testing.T) {
		// given
		t.Parallel()
		config := managedWrongAPIGroup.DeepCopy()
		delete(config.GetAnnotations(), common.AnnotationKeyAppInstance)

		// then
		assert.True(t, manager.isSelfReferencedObj(managedWrongAPIGroup, config, appName, v1alpha1.TrackingMethodAnnotation, ""))
	})
}

// TestUseDiffCache checks when CompareAppState may reuse the cached diff instead of re-diffing every resource.
func TestUseDiffCache(t *testing.T) {
	t.Parallel()
	type fixture struct {
		testName             string
		noCache              bool
		manifestInfos        []*apiclient.ManifestResponse
		sources              []v1alpha1.ApplicationSource
		app                  *v1alpha1.Application
		manifestRevisions    []string
		targetsDiffer        bool
		statusRefreshTimeout time.Duration
		expectedUseCache     bool
		serverSideDiff       bool
	}
	manifestInfos := func(revision string) []*apiclient.ManifestResponse {
		return []*apiclient.ManifestResponse{
			{
				Manifests: []string{
					"{\"apiVersion\":\"v1\",\"kind\":\"Service\",\"metadata\":{\"labels\":{\"app.kubernetes.io/instance\":\"httpbin\"},\"name\":\"httpbin-svc\",\"namespace\":\"httpbin\"},\"spec\":{\"ports\":[{\"name\":\"http-port\",\"port\":7777,\"targetPort\":80},{\"name\":\"test\",\"port\":333}],\"selector\":{\"app\":\"httpbin\"}}}",
					"{\"apiVersion\":\"apps/v1\",\"kind\":\"Deployment\",\"metadata\":{\"labels\":{\"app.kubernetes.io/instance\":\"httpbin\"},\"name\":\"httpbin-deployment\",\"namespace\":\"httpbin\"},\"spec\":{\"replicas\":2,\"selector\":{\"matchLabels\":{\"app\":\"httpbin\"}},\"template\":{\"metadata\":{\"labels\":{\"app\":\"httpbin\"}},\"spec\":{\"containers\":[{\"image\":\"kennethreitz/httpbin\",\"imagePullPolicy\":\"Always\",\"name\":\"httpbin\",\"ports\":[{\"containerPort\":80}]}]}}}}",
				},
				Namespace:  "",
				Server:     "",
				Revision:   revision,
				SourceType: "Kustomize",
			},
		}
	}
	source := func() v1alpha1.ApplicationSource {
		return v1alpha1.ApplicationSource{
			RepoURL:        "https://some-repo.com",
			Path:           "argocd/httpbin",
			TargetRevision: "HEAD",
		}
	}
	sources := func() []v1alpha1.ApplicationSource {
		return []v1alpha1.ApplicationSource{source()}
	}

	app := func(namespace string, revision string, refresh bool, a *v1alpha1.Application) *v1alpha1.Application {
		app := &v1alpha1.Application{
			Name:      "httpbin",
			Namespace: namespace,
			Spec: v1alpha1.ApplicationSpec{
				Source: new(source()),
				Destination: v1alpha1.ApplicationDestination{
					Server:    "https://kubernetes.default.svc",
					Namespace: "httpbin",
				},
				Project: "default",
				SyncPolicy: &v1alpha1.SyncPolicy{
					SyncOptions: []string{
						"CreateNamespace=true",
						"ServerSideApply=true",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Resources: []v1alpha1.ResourceStatus{},
				Sync: v1alpha1.SyncStatus{
					Status: v1alpha1.SyncStatusCodeSynced,
					ComparedTo: v1alpha1.ComparedTo{
						Source: source(),
						Destination: v1alpha1.ApplicationDestination{
							Server:    "https://kubernetes.default.svc",
							Namespace: "httpbin",
						},
					},
					Revision:  revision,
					Revisions: []string{},
				},
				ReconciledAt: &metav1.Time{
					Time: time.Now().Add(-time.Hour),
				},
			},
		}
		if refresh {
			annotations := make(map[string]string)
			annotations[v1alpha1.AnnotationKeyRefresh] = string(v1alpha1.RefreshTypeNormal)
			app.SetAnnotations(annotations)
		}
		if a != nil {
			err := mergo.Merge(app, a, mergo.WithOverride, mergo.WithOverwriteWithEmptyValue)
			require.NoErrorf(t, err, "error merging app")
		}
		return app
	}
	cases := []fixture{
		{
			testName:             "will use diff cache",
			noCache:              false,
			manifestInfos:        manifestInfos("rev1"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     true,
			serverSideDiff:       false,
		},
		{
			testName:             "will use diff cache with sync policy",
			noCache:              false,
			manifestInfos:        manifestInfos("rev1"),
			sources:              []v1alpha1.ApplicationSource{test.YamlToApplication(testdata.DiffCacheYaml).Status.Sync.ComparedTo.Source},
			app:                  test.YamlToApplication(testdata.DiffCacheYaml),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     true,
			serverSideDiff:       true,
		},
		{
			testName:      "will use diff cache for multisource",
			noCache:       false,
			manifestInfos: append(manifestInfos("rev1"), manifestInfos("rev2")...),
			sources: v1alpha1.ApplicationSources{
				{
					RepoURL: "multisource repo1",
				},
				{
					RepoURL: "multisource repo2",
				},
			},
			app: app("httpbin", "", false, &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{
					Source: nil,
					Sources: v1alpha1.ApplicationSources{
						{
							RepoURL: "multisource repo1",
						},
						{
							RepoURL: "multisource repo2",
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					Resources: []v1alpha1.ResourceStatus{},
					Sync: v1alpha1.SyncStatus{
						Status: v1alpha1.SyncStatusCodeSynced,
						ComparedTo: v1alpha1.ComparedTo{
							Source: v1alpha1.ApplicationSource{},
							Sources: v1alpha1.ApplicationSources{
								{
									RepoURL: "multisource repo1",
								},
								{
									RepoURL: "multisource repo2",
								},
							},
						},
						Revisions: []string{"rev1", "rev2"},
					},
					ReconciledAt: &metav1.Time{
						Time: time.Now().Add(-time.Hour),
					},
				},
			}),
			manifestRevisions:    []string{"rev1", "rev2"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     true,
			serverSideDiff:       false,
		},
		{
			testName:             "will return false if nocache is true",
			noCache:              true,
			manifestInfos:        manifestInfos("rev1"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:             "will return false if requested refresh",
			noCache:              false,
			manifestInfos:        manifestInfos("rev1"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", true, nil),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:             "will return false if status expired",
			noCache:              false,
			manifestInfos:        manifestInfos("rev1"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Minute,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:             "will return true if status expired and server-side diff",
			noCache:              false,
			manifestInfos:        manifestInfos("rev1"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Minute,
			expectedUseCache:     true,
			serverSideDiff:       true,
		},
		{
			testName:      "will return false if the last sync status is Unknown",
			noCache:       false,
			manifestInfos: manifestInfos("rev1"),
			sources:       sources(),
			app: func() *v1alpha1.Application {
				a := app("httpbin", "rev1", false, nil)
				a.Status.Sync.Status = v1alpha1.SyncStatusCodeUnknown
				return a
			}(),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:      "will return false if the last sync status is Unknown and server-side diff",
			noCache:       false,
			manifestInfos: manifestInfos("rev1"),
			sources:       sources(),
			app: func() *v1alpha1.Application {
				a := app("httpbin", "rev1", false, nil)
				a.Status.Sync.Status = v1alpha1.SyncStatusCodeUnknown
				return a
			}(),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       true,
		},
		{
			testName:             "will return false if there is a new revision with client-side diff",
			noCache:              false,
			manifestInfos:        manifestInfos("rev1"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev2"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:             "will return true if there is a new revision and the targets match the cached diff",
			noCache:              false,
			manifestInfos:        manifestInfos("rev2"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev2"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     true,
			serverSideDiff:       true,
		},
		{
			testName:             "will return false if there is a new revision and the targets differ from the cached diff",
			noCache:              false,
			manifestInfos:        manifestInfos("rev2"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev2"},
			targetsDiffer:        true,
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       true,
		},
		{
			testName:             "will return false if there is a new revision with client-side diff even if the targets match",
			noCache:              false,
			manifestInfos:        manifestInfos("rev2"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev2"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:             "will return false if there is a new revision and the targets match but a refresh is requested",
			noCache:              false,
			manifestInfos:        manifestInfos("rev2"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", true, nil),
			manifestRevisions:    []string{"rev2"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       true,
		},
		{
			testName:      "will return false if app spec repo changed",
			noCache:       false,
			manifestInfos: manifestInfos("rev1"),
			sources:       sources(),
			app: app("httpbin", "rev1", false, &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL: "new-repo",
					},
				},
			}),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:      "will return false if app spec IgnoreDifferences changed",
			noCache:       false,
			manifestInfos: manifestInfos("rev1"),
			sources:       sources(),
			app: app("httpbin", "rev1", false, &v1alpha1.Application{
				Spec: v1alpha1.ApplicationSpec{
					IgnoreDifferences: []v1alpha1.ResourceIgnoreDifferences{
						{
							Group:             "app/v1",
							Kind:              "application",
							Name:              "httpbin",
							Namespace:         "httpbin",
							JQPathExpressions: []string{"."},
						},
					},
				},
			}),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: time.Hour * 24,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
		{
			testName:             "will use diff cache if status refresh timeout is disabled",
			noCache:              false,
			manifestInfos:        manifestInfos("rev1"),
			sources:              sources(),
			app:                  app("httpbin", "rev1", false, nil),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: 0,
			expectedUseCache:     true,
			serverSideDiff:       false,
		},
		{
			testName:      "will return false if never reconciled and status refresh timeout is disabled",
			noCache:       false,
			manifestInfos: manifestInfos("rev1"),
			sources:       sources(),
			app: app("httpbin", "rev1", false, &v1alpha1.Application{
				Status: v1alpha1.ApplicationStatus{
					ReconciledAt: nil,
				},
			}),
			manifestRevisions:    []string{"rev1"},
			statusRefreshTimeout: 0,
			expectedUseCache:     false,
			serverSideDiff:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.testName, func(t *testing.T) {
			// Given
			t.Parallel()
			logger, _ := logrustest.NewNullLogger()
			log := logrus.NewEntry(logger)
			// When
			targetsMatchCache := func() bool { return !tc.targetsDiffer }
			useDiffCache := useDiffCache(tc.noCache, tc.manifestInfos, tc.sources, tc.app, tc.manifestRevisions, targetsMatchCache, tc.statusRefreshTimeout, tc.serverSideDiff, log)
			// Then
			assert.Equal(t, tc.expectedUseCache, useDiffCache)
		})
	}
}

// TestUseDiffCacheChecksTargetsLast checks that useDiffCache only loads the cached diff after its cheaper checks pass.
func TestUseDiffCacheChecksTargetsLast(t *testing.T) {
	t.Parallel()
	logger, _ := logrustest.NewNullLogger()
	log := logrus.NewEntry(logger)
	source := v1alpha1.ApplicationSource{RepoURL: "https://github.com/a/b", Path: "app"}
	app := &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{Source: &source},
		Status: v1alpha1.ApplicationStatus{
			Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revision: "rev1", ComparedTo: v1alpha1.ComparedTo{Source: source}},
		},
	}
	manifestInfos := []*apiclient.ManifestResponse{{Revision: "rev2"}}
	sources := []v1alpha1.ApplicationSource{source}
	calls := 0
	targetsMatchCache := func() bool {
		calls++
		return true
	}

	assert.False(t, useDiffCache(true, manifestInfos, sources, app, []string{"rev2"}, targetsMatchCache, time.Hour, true, log))
	refreshing := app.DeepCopy()
	refreshing.Annotations = map[string]string{v1alpha1.AnnotationKeyRefresh: string(v1alpha1.RefreshTypeNormal)}
	assert.False(t, useDiffCache(false, manifestInfos, sources, refreshing, []string{"rev2"}, targetsMatchCache, time.Hour, true, log))
	assert.Equal(t, 0, calls, "the cached diff should not be loaded when a cheaper check fails")

	assert.True(t, useDiffCache(false, manifestInfos, sources, app, []string{"rev2"}, targetsMatchCache, time.Hour, true, log))
	assert.Equal(t, 1, calls)
}

// TestTargetsMatchCachedDiff checks the target comparison used before reusing a cached diff across a revision change.
func TestTargetsMatchCachedDiff(t *testing.T) {
	t.Parallel()
	svc := func(port int64) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Service",
			"metadata": map[string]any{"name": "svc", "namespace": "ns"},
			"spec":     map[string]any{"ports": []any{map[string]any{"port": port}}},
		}}
	}
	cached := func(target *unstructured.Unstructured) []*v1alpha1.ResourceDiff {
		data, err := json.Marshal(target)
		require.NoError(t, err)
		return []*v1alpha1.ResourceDiff{{Kind: "Service", Namespace: "ns", Name: "svc", TargetState: string(data)}}
	}
	live := svc(80)

	assert.True(t, targetsMatchCachedDiff(cached(svc(80)), []*unstructured.Unstructured{svc(80)}, []*unstructured.Unstructured{live}))
	assert.False(t, targetsMatchCachedDiff(cached(svc(80)), []*unstructured.Unstructured{svc(81)}, []*unstructured.Unstructured{live}))
	assert.False(t, targetsMatchCachedDiff(nil, []*unstructured.Unstructured{svc(80)}, []*unstructured.Unstructured{live}))
	assert.False(t, targetsMatchCachedDiff(cached(svc(80)), []*unstructured.Unstructured{nil}, []*unstructured.Unstructured{live}))
	assert.False(t, targetsMatchCachedDiff(cached(svc(80)), []*unstructured.Unstructured{svc(80)}, nil))
	assert.True(t, targetsMatchCachedDiff(nil, []*unstructured.Unstructured{nil}, []*unstructured.Unstructured{nil}))

	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "s", "namespace": "ns"},
	}}
	data, err := json.Marshal(secret)
	require.NoError(t, err)
	secretCache := []*v1alpha1.ResourceDiff{{Kind: "Secret", Namespace: "ns", Name: "s", TargetState: string(data)}}
	assert.False(t, targetsMatchCachedDiff(secretCache, []*unstructured.Unstructured{secret}, []*unstructured.Unstructured{secret}))
}

// TestCompareAppStateReusesDiffCacheAcrossRevisions checks that CompareAppState keeps the diff cache across a revision change only with server-side diff, and only when the targets and the live resourceVersions are unchanged.
func TestCompareAppStateReusesDiffCacheAcrossRevisions(t *testing.T) {
	t.Parallel()
	newCM := func(value string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "cm", "namespace": test.FakeDestNamespace},
			"data":     map[string]any{"key": value},
		}}
	}
	live := newCM("live")
	target := newCM("target")
	targetJSON, err := json.Marshal(target)
	require.NoError(t, err)

	run := func(t *testing.T, serverSideDiff, pathsAnnotation, pathsChanged bool, cachedTarget func(compared *unstructured.Unstructured) string, cachedResourceVersion func(live string) string) *comparisonResult {
		t.Helper()
		app := newFakeApp()
		annotations := map[string]string{}
		if pathsAnnotation {
			annotations[v1alpha1.AnnotationKeyManifestGeneratePaths] = "."
		}
		app.SetAnnotations(annotations)
		// CompareAppState consumes the map the fake cache returns, so refill it before each compare.
		liveObjs := map[kube.ResourceKey]*unstructured.Unstructured{}
		manifest := &apiclient.ManifestResponse{
			Manifests: []string{string(targetJSON)},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "def456",
		}
		ctrl := newFakeController(t.Context(), &fakeData{
			manifestResponses:              []*apiclient.ManifestResponse{manifest, manifest},
			managedLiveObjs:                liveObjs,
			updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{Changes: pathsChanged, Revision: "def456"},
		}, nil)
		sources := []v1alpha1.ApplicationSource{app.Spec.GetSource()}

		// The real diff is OutOfSync because live and target data differ.
		app.Status.Sync = v1alpha1.SyncStatus{Revision: "abc123"}
		liveObjs[kube.GetResourceKey(live)] = live
		first, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{""}, sources, true, false, nil, false)
		require.NoError(t, err)
		require.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, first.syncStatus.Status)
		require.Len(t, first.managedResources, 1)

		// Cache a Synced diff, then compare again at a new revision.
		liveJSON, err := json.Marshal(live)
		require.NoError(t, err)
		require.NoError(t, ctrl.cache.SetAppManagedResources(app.InstanceName(ctrl.namespace), []*v1alpha1.ResourceDiff{{
			Kind: "ConfigMap", Namespace: test.FakeDestNamespace, Name: "cm", ResourceVersion: cachedResourceVersion(first.managedResources[0].ResourceVersion),
			TargetState:         cachedTarget(first.managedResources[0].Target),
			NormalizedLiveState: string(liveJSON),
			PredictedLiveState:  string(liveJSON),
			Modified:            false,
		}}))
		app.Status.Sync = v1alpha1.SyncStatus{
			Revision:   "abc123",
			ComparedTo: v1alpha1.ComparedTo{Source: app.Spec.GetSource(), Destination: app.Spec.Destination},
		}
		now := metav1.Now()
		app.Status.ReconciledAt = &now
		if serverSideDiff {
			// The fake controller cannot dry-run, so only enable server-side diff for the cached compare.
			annotations[common.AnnotationCompareOptions] = "ServerSideDiff=true"
			app.SetAnnotations(annotations)
		}
		liveObjs[kube.GetResourceKey(live)] = live
		second, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{""}, sources, false, false, nil, false)
		require.NoError(t, err)
		return second
	}

	sameTarget := func(compared *unstructured.Unstructured) string {
		data, err := json.Marshal(compared)
		require.NoError(t, err)
		return string(data)
	}
	sameResourceVersion := func(live string) string { return live }

	t.Run("targets match the cached diff", func(t *testing.T) {
		t.Parallel()
		res := run(t, true, true, false, sameTarget, sameResourceVersion)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, res.syncStatus.Status, "the cached diff should be reused")
	})

	// An auto-sync compares before the reconcile that started it has persisted the new revision.
	t.Run("targets match the cached diff without manifest-generate-paths", func(t *testing.T) {
		t.Parallel()
		res := run(t, true, false, false, sameTarget, sameResourceVersion)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, res.syncStatus.Status, "the cached diff should be reused")
	})

	t.Run("targets differ from the cached diff", func(t *testing.T) {
		t.Parallel()
		res := run(t, true, false, false, func(*unstructured.Unstructured) string { return "{}" }, sameResourceVersion)
		assert.NotEqual(t, v1alpha1.SyncStatusCodeSynced, res.syncStatus.Status, "the diff should be recomputed")
	})

	t.Run("live resourceVersion changed since the cached diff", func(t *testing.T) {
		t.Parallel()
		res := run(t, true, false, false, sameTarget, func(live string) string { return live + "-old" })
		assert.NotEqual(t, v1alpha1.SyncStatusCodeSynced, res.syncStatus.Status, "the changed resource should be re-diffed")
	})

	t.Run("manifest-generate-paths changed but the targets match the cached diff", func(t *testing.T) {
		t.Parallel()
		res := run(t, true, true, true, sameTarget, sameResourceVersion)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, res.syncStatus.Status, "the cached diff should be reused")
	})

	t.Run("client-side diff", func(t *testing.T) {
		t.Parallel()
		res := run(t, false, false, false, sameTarget, sameResourceVersion)
		assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, res.syncStatus.Status, "the diff should be recomputed")
	})
}

func TestCompareAppStateDefaultRevisionUpdated(t *testing.T) {
	app := newFakeApp()
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.True(t, compRes.revisionsMayHaveChanges)
}

func TestCompareAppStateRevisionUpdatedWithHelmSource(t *testing.T) {
	app := newFakeMultiSourceApp()
	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		managedLiveObjs: make(map[kube.ResourceKey]*unstructured.Unstructured),
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, app.Spec.GetSource())
	revisions := make([]string, 0)
	revisions = append(revisions, "")
	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotNil(t, compRes)
	assert.NotNil(t, compRes.syncStatus)
	assert.True(t, compRes.revisionsMayHaveChanges)
}

func Test_NormalizeTargetObjects_ClusterScopeTracking(t *testing.T) {
	obj := kube.MustToUnstructured(&rbacv1.ClusterRole{
		Name:      "test",
		Namespace: "test",
	})
	c := &cachemocks.ClusterCache{}
	c.EXPECT().IsNamespaced(mock.Anything).Return(false, nil)
	var called bool
	_, _, err := NormalizeTargetObjects(test.FakeDestNamespace, []*unstructured.Unstructured{obj}, &resourceInfoProviderStub{}, func(u *unstructured.Unstructured) error {
		// We expect that the normalization function will call this callback with an obj that has had the namespace set
		// to empty.
		called = true
		assert.Empty(t, u.GetNamespace())
		return nil
	})
	require.NoError(t, err)
	require.True(t, called, "normalization function should have called the callback function")
}

func Test_NormalizeTargetObjects_Deduplication(t *testing.T) {
	// Create three cluster-scoped objects with the same Group/Kind/Name
	// Using cluster-scoped to work with resourceInfoProviderStub
	obj1 := kube.MustToUnstructured(&rbacv1.ClusterRole{
		APIVersion: "rbac.authorization.k8s.io/v1",
		Kind:       "ClusterRole",
		Name:       "my-cluster-role",
		Rules: []rbacv1.PolicyRule{
			{Verbs: []string{"get"}, Resources: []string{"pods"}},
		},
	})
	obj2 := kube.MustToUnstructured(&rbacv1.ClusterRole{
		APIVersion: "rbac.authorization.k8s.io/v1",
		Kind:       "ClusterRole",
		Name:       "my-cluster-role",
		Rules: []rbacv1.PolicyRule{
			{Verbs: []string{"list"}, Resources: []string{"pods"}},
		},
	})
	obj3 := kube.MustToUnstructured(&rbacv1.ClusterRole{
		APIVersion: "rbac.authorization.k8s.io/v1",
		Kind:       "ClusterRole",
		Name:       "my-cluster-role",
		Rules: []rbacv1.PolicyRule{
			{Verbs: []string{"watch"}, Resources: []string{"pods"}},
		},
	})

	result, conditions, err := NormalizeTargetObjects(
		test.FakeDestNamespace,
		[]*unstructured.Unstructured{obj1, obj2, obj3},
		&resourceInfoProviderStub{},
		func(_ *unstructured.Unstructured) error {
			return nil
		},
	)

	require.NoError(t, err)
	// Should only keep the last object
	assert.Len(t, result, 1, "should deduplicate to one object")
	// Verify it's the last object by checking the rules
	rules, found, err := unstructured.NestedSlice(result[0].Object, "rules")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, rules, 1)
	rule := rules[0].(map[string]any)
	verbs := rule["verbs"].([]any)
	assert.Equal(t, "watch", verbs[0], "should keep the last duplicate")

	// Should have one condition warning about duplication
	require.Len(t, conditions, 1, "should have one duplication warning")
	assert.Equal(t, v1alpha1.ApplicationConditionRepeatedResourceWarning, conditions[0].Type)
	assert.Contains(t, conditions[0].Message, "appeared 3 times")
	assert.Contains(t, conditions[0].Message, "rbac.authorization.k8s.io/ClusterRole//my-cluster-role")
}

func Test_NormalizeTargetObjects_GenerateName(t *testing.T) {
	// Create two objects with the same generateName
	obj1 := kube.MustToUnstructured(&corev1.Pod{
		APIVersion:   "v1",
		Kind:         "Pod",
		GenerateName: "test-pod-",
		Namespace:    "default",
	})
	obj2 := kube.MustToUnstructured(&corev1.Pod{
		APIVersion:   "v1",
		Kind:         "Pod",
		GenerateName: "test-pod-",
		Namespace:    "default",
	})

	result, conditions, err := NormalizeTargetObjects(
		test.FakeDestNamespace,
		[]*unstructured.Unstructured{obj1, obj2},
		&resourceInfoProviderStub{},
		func(_ *unstructured.Unstructured) error {
			return nil
		},
	)

	require.NoError(t, err)
	// Both objects should be present because they get synthetic names (test-pod-0, test-pod-1)
	assert.Len(t, result, 2, "should keep all objects with different synthetic names")
	assert.Empty(t, conditions, "should have no duplication warnings for generateName objects")
}

func Test_NormalizeTargetObjects_NamespacedResourceWithTracking(t *testing.T) {
	// Create a namespaced resource without namespace set
	obj := kube.MustToUnstructured(&corev1.ConfigMap{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-config",
			// No namespace specified
		},
		Data: map[string]string{"key": "value"},
	})

	trackingCalled := false
	expectedNamespace := "my-app-namespace"

	// Custom info provider that reports ConfigMaps as namespaced
	namespacedProvider := &namespacedResourceInfoProvider{namespaced: true}

	result, conditions, err := NormalizeTargetObjects(
		expectedNamespace,
		[]*unstructured.Unstructured{obj},
		namespacedProvider,
		func(u *unstructured.Unstructured) error {
			// Verify namespace was set before tracking callback
			assert.Equal(t, expectedNamespace, u.GetNamespace(), "namespace should be set before tracking callback")
			trackingCalled = true
			return nil
		},
	)

	require.NoError(t, err)
	assert.Empty(t, conditions, "should have no conditions")
	require.Len(t, result, 1, "should have one result")

	// Verify namespace was set
	assert.Equal(t, expectedNamespace, result[0].GetNamespace(), "namespace should be set on result")

	// Verify tracking callback was called
	assert.True(t, trackingCalled, "tracking callback should have been called")
}

// namespacedResourceInfoProvider is a test helper that returns a fixed namespaced status
type namespacedResourceInfoProvider struct {
	namespaced bool
}

func (n *namespacedResourceInfoProvider) IsNamespaced(_ schema.GroupKind) (bool, error) {
	return n.namespaced, nil
}

func TestCompareAppState_CallUpdateRevisionForPaths_ForOCI(t *testing.T) {
	app := newFakeApp()
	// Enable the manifest-generate-paths annotation and set a synced revision
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Status.Sync = v1alpha1.SyncStatus{
		Revision: "abc123",
		Status:   v1alpha1.SyncStatusCodeSynced,
	}

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "abc123",
		},
		updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{
			Changes:  false,
			Revision: "abc123",
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)

	source := app.Spec.GetSource()
	source.RepoURL = "oci://example.com/argo/argo-cd"
	sources := make([]v1alpha1.ApplicationSource, 0)
	sources = append(sources, source)

	_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, sources, "abc123", []string{"123456"}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
	require.NoError(t, err)
	require.False(t, revisionsMayHaveChanges)
}

func TestGetRepoObjs_CallUpdateRevisionForPaths_ForShallowClone(t *testing.T) {
	app := newFakeApp()
	// Enable the manifest-generate-paths annotation and set a synced revision
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Status.Sync = v1alpha1.SyncStatus{
		Revision: "abc123",
		Status:   v1alpha1.SyncStatusCodeSynced,
	}

	repoSecret := &corev1.Secret{
		Name:      "shallow-repo",
		Namespace: test.FakeArgoCDNamespace,
		Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		Data: map[string][]byte{
			"type":  []byte("git"),
			"url":   []byte(app.Spec.GetSource().RepoURL),
			"depth": []byte("1"),
		},
	}

	data := fakeData{
		manifestResponse: &apiclient.ManifestResponse{
			Manifests: []string{},
			Namespace: test.FakeDestNamespace,
			Server:    test.FakeClusterURL,
			Revision:  "def456",
		},
		updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{
			Changes:  false,
			Revision: "def456",
		},
		additionalObjs: []runtime.Object{repoSecret},
	}
	ctrl := newFakeController(t.Context(), &data, nil)

	repo, err := ctrl.db.GetRepository(t.Context(), app.Spec.GetSource().RepoURL, defaultProj.Name)
	require.NoError(t, err)
	require.Equal(t, int64(1), repo.Depth)

	sources := []v1alpha1.ApplicationSource{app.Spec.GetSource()}

	// A shallow clone must not disable the manifest-generate-paths check: with no changes in the
	// annotated paths, the new revision must not be reported as possibly changed.
	_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, sources, "abc123", []string{"def456"}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
	require.NoError(t, err)
	require.False(t, revisionsMayHaveChanges)
}

func TestGetRepoObjs_ManifestCacheCarriesOverWhileOutOfSync(t *testing.T) {
	revW := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	revX := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	unrelatedCommits := []string{"cccccccccccccccccccccccccccccccccccccccc", "dddddddddddddddddddddddddddddddddddddddd"}

	head := ""
	cached := map[string]bool{revX: true}
	var cacheHits []bool
	manifest := &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL}
	data := &fakeData{
		manifestResponses: []*apiclient.ManifestResponse{manifest, manifest},
		updateRevisionForPaths: func(req *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error) {
			if cached[req.SyncedRevision] {
				delete(cached, req.SyncedRevision)
				cached[head] = true
			}
			return &apiclient.UpdateRevisionForPathsResponse{Revision: head}, nil
		},
		hasPathChanges: func(_ *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
			return &apiclient.HasPathChangesResponse{}, nil
		},
		onGenerateManifest: func(req *apiclient.ManifestRequest) {
			cacheHits = append(cacheHits, cached[req.Revision])
			cached[req.Revision] = true
		},
	}

	app := newFakeApp()
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Spec.Source.TargetRevision = "HEAD"
	app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
	require.Equal(t, revW, app.Status.OperationState.SyncResult.Revision)
	app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revX}
	ctrl := newFakeController(t.Context(), data, nil)

	for _, commit := range unrelatedCommits {
		head = commit
		_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, "", []string{"HEAD"}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
		require.NoError(t, err)
		assert.False(t, revisionsMayHaveChanges)
		app.Status.Sync.Revision = head
	}
	assert.Equal(t, []bool{true, true}, cacheHits, "manifests of each unrelated commit must come from the cache")
}

func TestGetRepoObjs_LastSyncOfAnotherPathIsNotCompared(t *testing.T) {
	revA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	revB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	app := newFakeApp()
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Spec.Source.TargetRevision = "HEAD"
	app.Status.OperationState.SyncResult.Source = v1alpha1.ApplicationSource{RepoURL: app.Spec.Source.RepoURL, Path: "other/path", TargetRevision: "HEAD"}
	require.Equal(t, revA, app.Status.OperationState.SyncResult.Revision)
	app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revB}

	hasPathChangesCalls := 0
	ctrl := newFakeController(t.Context(), &fakeData{
		manifestResponse: &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revB},
		updateRevisionForPaths: func(_ *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error) {
			return &apiclient.UpdateRevisionForPathsResponse{Revision: revB}, nil
		},
		hasPathChanges: func(_ *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
			hasPathChangesCalls++
			return &apiclient.HasPathChangesResponse{Changed: true}, nil
		},
	}, nil)

	_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, "", []string{"HEAD"}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
	require.NoError(t, err)
	assert.Zero(t, hasPathChangesCalls)
	assert.False(t, revisionsMayHaveChanges)
}

func TestGetRepoObjs_UnresolvedLastSyncIsNotCompared(t *testing.T) {
	revB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	app := newFakeApp()
	app.Spec.Source.TargetRevision = "HEAD"
	app.Status.OperationState.SyncResult.Source.TargetRevision = "HEAD"
	// A sync that failed before resolving its revision records the target revision.
	app.Status.OperationState.SyncResult.Revision = "HEAD"
	app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revB}
	ctrl := newFakeController(t.Context(), &fakeData{
		manifestResponse: &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revB},
	}, nil)

	_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{app.Spec.GetSource()}, "", []string{revB}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
	require.NoError(t, err)
	assert.False(t, revisionsMayHaveChanges)
}

func TestGetRepoObjs_HelmVersionSinceLastSync(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		annotated            bool
		lastSynced, compared string
		expectChanges        bool
	}{
		// All-digit chart versions also look like short SHAs; one being a prefix of the other must not make them equal.
		{name: "prefixed all-digit version", lastSynced: "1234567", compared: "12345678", expectChanges: true},
		{name: "prefixed all-digit version, manifest-generate-paths", annotated: true, lastSynced: "1234567", compared: "12345678", expectChanges: true},
		{name: "new version, manifest-generate-paths", annotated: true, lastSynced: "1.2.3", compared: "1.2.4", expectChanges: true},
		{name: "same version, manifest-generate-paths", annotated: true, lastSynced: "1.2.3", compared: "1.2.3", expectChanges: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := v1alpha1.ApplicationSource{RepoURL: "https://charts.example.com", Chart: "my-chart", TargetRevision: "*"}
			app := newFakeApp()
			if tc.annotated {
				app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
			}
			app.Spec.Source = &source
			app.Status.OperationState.SyncResult.Source = source
			app.Status.OperationState.SyncResult.Revision = tc.lastSynced
			app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: tc.compared}
			ctrl := newFakeController(t.Context(), &fakeData{
				manifestResponse: &apiclient.ManifestResponse{Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: tc.compared},
			}, nil)

			_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{source}, "", []string{tc.compared}, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
			require.NoError(t, err)
			assert.Equal(t, tc.expectChanges, revisionsMayHaveChanges)
		})
	}
}

func TestCompareAppState_LastSyncFromAnotherSource(t *testing.T) {
	revX := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	app := newFakeApp()
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Spec.Source.TargetRevision = "main"
	app.Status.OperationState.SyncResult.Source = v1alpha1.ApplicationSource{RepoURL: "https://charts.example.com", Chart: "my-chart", TargetRevision: "1.2.3"}
	app.Status.OperationState.SyncResult.Revision = "1.2.3"
	app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: revX}

	cm := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","namespace":"` + test.FakeDestNamespace + `"}}`
	manifest := &apiclient.ManifestResponse{Manifests: []string{cm}, Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: revX}
	ctrl := newFakeController(t.Context(), &fakeData{
		manifestResponses: []*apiclient.ManifestResponse{manifest, manifest},
		managedLiveObjs:   map[kube.ResourceKey]*unstructured.Unstructured{},
		updateRevisionForPaths: func(req *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error) {
			if req.SyncedRevision != revX {
				return nil, fmt.Errorf("unable to resolve git revision %s", req.SyncedRevision)
			}
			return &apiclient.UpdateRevisionForPathsResponse{Revision: revX}, nil
		},
	}, nil)

	for i := range 2 {
		res, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{"main"}, app.Spec.GetSources(), false, false, nil, false)
		require.NoError(t, err, "comparison %d", i+1)
		assert.Equal(t, v1alpha1.SyncStatusCodeOutOfSync, res.syncStatus.Status, "comparison %d", i+1)
		assert.Empty(t, app.Status.GetConditions(map[v1alpha1.ApplicationConditionType]bool{v1alpha1.ApplicationConditionComparisonError: true}), "comparison %d", i+1)
		app.Status.Sync = *res.syncStatus
	}
}

func TestGetRepoObjs_CallUpdateRevisionForPaths_ForMultiSource(t *testing.T) {
	app := newFakeApp()
	// Enable the manifest-generate-paths annotation and set a synced revision
	app.SetAnnotations(map[string]string{v1alpha1.AnnotationKeyManifestGeneratePaths: "."})
	app.Status.Sync = v1alpha1.SyncStatus{
		Revision:  "abc123",
		Status:    v1alpha1.SyncStatusCodeSynced,
		Revisions: []string{"0.0.1", "resolved-abc123", "resolved-main"},
	}

	app.Spec.Sources = v1alpha1.ApplicationSources{
		{RepoURL: "oci://example.com/argo/argo-cd", TargetRevision: "0.0.1", Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/my-path"}}},
		{Ref: "values", RepoURL: "https://git.test.com", TargetRevision: "abc123"},
		{TargetRevision: "main", RepoURL: "https://git.test.com", Path: "path/to/chart"},
	}

	data := fakeData{
		manifestResponses: []*apiclient.ManifestResponse{
			{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "0.0.1",
			},
			{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "abc123",
			},
			{
				Manifests: []string{},
				Namespace: test.FakeDestNamespace,
				Server:    test.FakeClusterURL,
				Revision:  "main",
			},
		},
		updateRevisionForPathsResponses: []*apiclient.UpdateRevisionForPathsResponse{
			{Changes: false, Revision: "0.0.1"},
			{Changes: false, Revision: "resolved-main"},
		},
	}
	ctrl := newFakeController(t.Context(), &data, nil)

	revisions := make([]string, 0)
	revisions = append(revisions, "0.0.1", "abc123", "main")

	sources := app.Spec.Sources

	_, _, revisionsMayHaveChanges, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, sources, "0.0.1", revisions, false, false, defaultProj.EffectiveSourceIntegrity(), &defaultProj, false)
	require.NoError(t, err)
	require.False(t, revisionsMayHaveChanges)
}

func Test_GetRepoObjs_HydrateToAppPathNotExist(t *testing.T) {
	t.Parallel()
	t.Run("with hydrateTo: appends waiting message", func(t *testing.T) {
		t.Parallel()

		app := newFakeApp()
		app.Spec.Source = nil
		app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
			DrySource: v1alpha1.DrySource{
				RepoURL:        "https://github.com/example/repo",
				TargetRevision: "main",
				Path:           "apps/my-app",
			},
			SyncSource: v1alpha1.SyncSource{
				TargetBranch: "env/prod",
				Path:         "env/prod/my-app",
			},
			HydrateTo: &v1alpha1.HydrateTo{
				TargetBranch: "env/prod-next",
			},
		}

		ctrl := newFakeController(t.Context(), &fakeData{manifestResponse: &apiclient.ManifestResponse{}}, errors.New("env/prod/my-app: app path does not exist"))
		source := app.Spec.GetSource()

		_, _, _, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{source}, "app", []string{""}, true, false, nil, &defaultProj, false)
		require.ErrorContains(t, err, "app path does not exist")
		require.ErrorContains(t, err, "waiting for an external process to update env/prod from env/prod-next")
	})
	t.Run("without hydrateTo: no waiting message appended", func(t *testing.T) {
		t.Parallel()

		app := newFakeApp()
		app.Spec.Source = nil
		app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
			DrySource: v1alpha1.DrySource{
				RepoURL:        "https://github.com/example/repo",
				TargetRevision: "main",
				Path:           "apps/my-app",
			},
			SyncSource: v1alpha1.SyncSource{
				TargetBranch: "env/prod",
				Path:         "env/prod/my-app",
			},
		}

		ctrl := newFakeController(t.Context(), &fakeData{manifestResponse: &apiclient.ManifestResponse{}}, errors.New("env/prod/my-app: app path does not exist"))
		source := app.Spec.GetSource()

		_, _, _, err := ctrl.appStateManager.GetRepoObjs(t.Context(), app, []v1alpha1.ApplicationSource{source}, "app", []string{""}, true, false, nil, &defaultProj, false)
		require.ErrorContains(t, err, "app path does not exist")
		require.NotContains(t, err.Error(), "waiting for an external process")
	})
}

func Test_isObjRequiresDeletionConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name                string
		resourceSyncOptions []string
		appSyncOptions      []string
		expected            bool
	}{
		{
			name:     "default",
			expected: false,
		},
		{
			name:                "confirm delete resource",
			resourceSyncOptions: []string{"Delete=confirm"},
			expected:            true,
		},
		{
			name:           "confirm delete app",
			appSyncOptions: []string{"Delete=confirm"},
			expected:       true,
		},
		{
			name:           "confirm prune resource",
			appSyncOptions: []string{"Prune=confirm"},
			expected:       true,
		},
		{
			name:                "confirm app & resource delete",
			appSyncOptions:      []string{"Delete=confirm"},
			resourceSyncOptions: []string{"Delete=confirm"},
			expected:            true,
		},
		{
			name:                "confirm app & resource override",
			appSyncOptions:      []string{"Delete=confirm"},
			resourceSyncOptions: []string{"Delete=foo"},
			expected:            false,
		},
		{
			name:                "confirm app & resource mixed delete and prune",
			appSyncOptions:      []string{"Prune=confirm"},
			resourceSyncOptions: []string{"Delete=confirm"},
			expected:            true,
		},
		{
			name:                "override prune resource",
			appSyncOptions:      []string{"Prune=confirm"},
			resourceSyncOptions: []string{"Prune=foo"},
			expected:            false,
		},
		{
			name:                "override delete resource and additional delete confirm",
			appSyncOptions:      []string{"Delete=confirm", "Prune=confirm"},
			resourceSyncOptions: []string{"Delete=foo"},
			expected:            true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			obj := NewPod()
			obj.SetAnnotations(map[string]string{"argocd.argoproj.io/sync-options": strings.Join(tt.resourceSyncOptions, ",")})

			app := newFakeApp()
			app.Spec.SyncPolicy.SyncOptions = tt.appSyncOptions

			require.Equal(t, tt.expected, isObjRequiresDeletionConfirmation(obj, app))
		})
	}
}

func Test_EvaluateAppRevisionsChanges(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                      string
		app                       *v1alpha1.Application
		sources                   []v1alpha1.ApplicationSource
		revisions                 []string
		data                      fakeData
		sendRuntimeState          bool
		expectedHasChanges        bool
		expectedResolvedRevisions []string
	}{
		{
			name: "single source with changes (no annotation)",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Status.Sync.Revision = "abc123"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				return []v1alpha1.ApplicationSource{app.Spec.GetSource()}
			}(),
			revisions:                 []string{"def456"},
			data:                      fakeData{},
			sendRuntimeState:          false,
			expectedHasChanges:        true,
			expectedResolvedRevisions: []string{"def456"},
		},
		{
			name: "multiple sources with changes (no annotation)",
			app: func() *v1alpha1.Application {
				app := newFakeMultiSourceApp()
				app.Status.Sync.Revisions = []string{"abc123", "xyz789"}
				return app
			}(),
			sources: []v1alpha1.ApplicationSource{
				{RepoURL: "https://github.com/test/repo1", Path: "path1", TargetRevision: "main"},
				{RepoURL: "https://github.com/test/repo2", Path: "path2", TargetRevision: "main"},
			},
			revisions:                 []string{"abc123", "new-sha"},
			data:                      fakeData{},
			sendRuntimeState:          false,
			expectedHasChanges:        true,
			expectedResolvedRevisions: []string{"abc123", "new-sha"},
		},
		{
			name: "single source without changes (no annotation)",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Status.Sync.Revision = "abc123"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				return []v1alpha1.ApplicationSource{app.Spec.GetSource()}
			}(),
			revisions:                 []string{"def456"},
			data:                      fakeData{},
			sendRuntimeState:          false,
			expectedHasChanges:        true,
			expectedResolvedRevisions: []string{"def456"},
		},
		{
			name: "single source without changes (with annotation)",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Annotations = map[string]string{
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
				}
				app.Status.Sync.Revision = "abc123"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				return []v1alpha1.ApplicationSource{app.Spec.GetSource()}
			}(),
			revisions: []string{"def456"},
			data: fakeData{
				updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{
					Revision: "def456",
					Changes:  false,
				},
			},
			sendRuntimeState:          false,
			expectedHasChanges:        false,
			expectedResolvedRevisions: []string{"def456"},
		},
		{
			name: "with send runtime state",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Status.Sync.Revision = "abc123"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				return []v1alpha1.ApplicationSource{app.Spec.GetSource()}
			}(),
			revisions:                 []string{"def456"},
			data:                      fakeData{},
			sendRuntimeState:          true,
			expectedHasChanges:        true,
			expectedResolvedRevisions: []string{"def456"},
		},
		{
			name: "dry source with annotation uses UpdateRevisionForPaths",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Annotations = map[string]string{
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
				}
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
				app.Status.SourceHydrator.LastComparedDryRevision = "old-dry-sha"
				app.Status.Sync.Revision = "should-not-be-used"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: app.Spec.Source.TargetRevision,
						Path:           app.Spec.Source.Path,
					},
				}
				drySource := app.Spec.SourceHydrator.GetDrySource()
				return []v1alpha1.ApplicationSource{drySource}
			}(),
			revisions: []string{"new-dry-sha"},
			data: fakeData{
				updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{
					Revision: "new-dry-sha",
					Changes:  true,
				},
			},
			sendRuntimeState:          false,
			expectedHasChanges:        true,
			expectedResolvedRevisions: []string{"new-dry-sha"},
		},
		{
			name: "dry source without annotation uses ResolveRevision",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				// No annotation set
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           app.Spec.Source.Path,
					},
					SyncSource: v1alpha1.SyncSource{
						TargetBranch: "hydrated",
						Path:         "hydrated/path",
					},
				}
				app.Status.SourceHydrator.LastComparedDryRevision = "old-dry-sha"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           app.Spec.Source.Path,
					},
				}
				drySource := app.Spec.SourceHydrator.GetDrySource()
				return []v1alpha1.ApplicationSource{drySource}
			}(),
			revisions: []string{"HEAD"},
			data: fakeData{
				resolveRevisionResponses: []*apiclient.ResolveRevisionResponse{
					{
						Revision:          "old-dry-sha",
						AmbiguousRevision: "HEAD",
					},
				},
			},
			sendRuntimeState:          false,
			expectedHasChanges:        false,
			expectedResolvedRevisions: []string{"old-dry-sha"},
		},
		{
			name: "ref source always returns false",
			app:  newFakeApp(),
			sources: []v1alpha1.ApplicationSource{
				{Ref: "ref-name"},
			},
			revisions:                 []string{"any-revision"},
			data:                      fakeData{},
			sendRuntimeState:          false,
			expectedHasChanges:        false,
			expectedResolvedRevisions: []string{"any-revision"},
		},
		{
			name: "same revision no ref sources returns false",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Status.Sync.Revision = "abc123"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				return []v1alpha1.ApplicationSource{app.Spec.GetSource()}
			}(),
			revisions:                 []string{"abc123"},
			data:                      fakeData{},
			sendRuntimeState:          false,
			expectedHasChanges:        false,
			expectedResolvedRevisions: []string{"abc123"},
		},
		{
			name: "dry source with same SHA returns false",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           "dry-path",
					},
					SyncSource: v1alpha1.SyncSource{
						TargetBranch: "hydrated",
						Path:         "sync-path",
					},
				}
				app.Status.SourceHydrator.LastComparedDryRevision = "same-sha"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           "dry-path",
					},
				}
				drySource := app.Spec.SourceHydrator.GetDrySource()
				return []v1alpha1.ApplicationSource{drySource}
			}(),
			revisions:                 []string{"same-sha"},
			data:                      fakeData{},
			sendRuntimeState:          false,
			expectedHasChanges:        false,
			expectedResolvedRevisions: []string{"same-sha"},
		},
		{
			name: "dry source with annotation and changes detected",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Annotations = map[string]string{
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
				}
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           "dry-path",
					},
					SyncSource: v1alpha1.SyncSource{
						TargetBranch: "hydrated",
						Path:         "sync-path",
					},
				}
				app.Status.SourceHydrator.LastComparedDryRevision = "old-dry-sha"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           "dry-path",
					},
				}
				drySource := app.Spec.SourceHydrator.GetDrySource()
				return []v1alpha1.ApplicationSource{drySource}
			}(),
			revisions: []string{"HEAD"},
			data: fakeData{
				updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{
					Revision: "new-dry-sha-resolved",
					Changes:  true,
				},
			},
			sendRuntimeState:          false,
			expectedHasChanges:        true,
			expectedResolvedRevisions: []string{"new-dry-sha-resolved"},
		},
		{
			name: "dry source with annotation but no changes",
			app: func() *v1alpha1.Application {
				app := newFakeApp()
				app.Annotations = map[string]string{
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
				}
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           "dry-path",
					},
					SyncSource: v1alpha1.SyncSource{
						TargetBranch: "hydrated",
						Path:         "sync-path",
					},
				}
				app.Status.SourceHydrator.LastComparedDryRevision = "old-dry-sha"
				return app
			}(),
			sources: func() []v1alpha1.ApplicationSource {
				app := newFakeApp()
				app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        app.Spec.Source.RepoURL,
						TargetRevision: "HEAD",
						Path:           "dry-path",
					},
				}
				drySource := app.Spec.SourceHydrator.GetDrySource()
				return []v1alpha1.ApplicationSource{drySource}
			}(),
			revisions: []string{"HEAD"},
			data: fakeData{
				updateRevisionForPathsResponse: &apiclient.UpdateRevisionForPathsResponse{
					Revision: "new-dry-sha-resolved",
					Changes:  false,
				},
			},
			sendRuntimeState:          false,
			expectedHasChanges:        false,
			expectedResolvedRevisions: []string{"new-dry-sha-resolved"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := newFakeController(t.Context(), &tc.data, nil)

			hasChanges, resolvedRevisions, err := ctrl.appStateManager.EvaluateAppRevisionsChanges(
				t.Context(),
				tc.app,
				tc.sources,
				tc.revisions,
				&defaultProj,
				tc.sendRuntimeState,
				false,
			)

			require.NoError(t, err)
			assert.Equal(t, tc.expectedHasChanges, hasChanges)
			require.Len(t, resolvedRevisions, len(tc.sources))
			assert.Equal(t, tc.expectedResolvedRevisions, resolvedRevisions)
		})
	}
}

func TestShouldUseServerSideDiff(t *testing.T) {
	appWith := func(compareOptions string, syncOptions ...string) *v1alpha1.Application {
		app := &v1alpha1.Application{}
		if compareOptions != "" {
			app.Annotations = map[string]string{common.AnnotationCompareOptions: compareOptions}
		}
		if syncOptions != nil {
			app.Spec.SyncPolicy = &v1alpha1.SyncPolicy{SyncOptions: syncOptions}
		}
		return app
	}

	testCases := []struct {
		name               string
		app                *v1alpha1.Application
		controllerLevelSSD bool
		expected           bool
	}{
		{
			name:               "no controller flag, no annotation, no sync option -> false",
			app:                appWith(""),
			controllerLevelSSD: false,
			expected:           false,
		},
		{
			name:               "controller level enabled -> true",
			app:                appWith(""),
			controllerLevelSSD: true,
			expected:           true,
		},
		{
			name:               "ServerSideDiff=true annotation -> true",
			app:                appWith("ServerSideDiff=true"),
			controllerLevelSSD: false,
			expected:           true,
		},
		{
			name:               "ServerSideApply=true sync option -> true",
			app:                appWith("", "ServerSideApply=true"),
			controllerLevelSSD: false,
			expected:           true,
		},
		{
			name:               "other sync options only -> false",
			app:                appWith("", "Validate=false", "Prune=false"),
			controllerLevelSSD: false,
			expected:           false,
		},
		{
			name:               "ServerSideDiff=false annotation overrides controller level flag -> false",
			app:                appWith("ServerSideDiff=false"),
			controllerLevelSSD: true,
			expected:           false,
		},
		{
			name:               "ServerSideDiff=false annotation overrides ServerSideApply=true sync option -> false",
			app:                appWith("ServerSideDiff=false", "ServerSideApply=true"),
			controllerLevelSSD: false,
			expected:           false,
		},
		{
			name:               "ServerSideDiff=false annotation overrides ServerSideDiff=true annotation -> false",
			app:                appWith("ServerSideDiff=false,ServerSideDiff=true"),
			controllerLevelSSD: false,
			expected:           false,
		},
		{
			name:               "nil SyncPolicy is handled gracefully -> false",
			app:                &v1alpha1.Application{},
			controllerLevelSSD: false,
			expected:           false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, shouldUseServerSideDiff(tc.app, tc.controllerLevelSSD))
		})
	}
}

// TestTargetsMatchCachedDiffAfterSetAppManagedResources checks that the targets match a diff the controller cached itself.
func TestTargetsMatchCachedDiffAfterSetAppManagedResources(t *testing.T) {
	t.Parallel()
	app := newFakeApp()
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cm", "namespace": test.FakeDestNamespace},
		"data":     map[string]any{"key": "target"},
	}}
	cmJSON, err := json.Marshal(cm)
	require.NoError(t, err)
	live := cm.DeepCopy()
	live.Object["data"] = map[string]any{"key": "live"}
	ctrl := newFakeController(t.Context(), &fakeData{
		apps:              []runtime.Object{app, &defaultProj},
		manifestResponses: []*apiclient.ManifestResponse{{Manifests: []string{string(cmJSON)}, Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: "abc123"}},
		managedLiveObjs:   map[kube.ResourceKey]*unstructured.Unstructured{kube.GetResourceKey(live): live},
	}, nil)
	sources := []v1alpha1.ApplicationSource{app.Spec.GetSource()}

	compRes, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, []string{""}, sources, true, false, nil, false)
	require.NoError(t, err)
	_, err = ctrl.setAppManagedResources(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, compRes)
	require.NoError(t, err)

	var cachedDiff []*v1alpha1.ResourceDiff
	require.NoError(t, ctrl.cache.GetAppManagedResources(app.InstanceName(ctrl.namespace), &cachedDiff))
	require.Len(t, cachedDiff, 1)
	assert.True(t, targetsMatchCachedDiff(cachedDiff, compRes.reconciliationResult.Target, compRes.reconciliationResult.Live))
}

// TestCompareAppStateServerSideDiffStaleCacheAfterFailedCompare checks that a failed server-side diff leaves no cached result that reports Synced on the next compare.
func TestCompareAppStateServerSideDiffStaleCacheAfterFailedCompare(t *testing.T) {
	app := newFakeApp()
	app.Annotations = map[string]string{common.AnnotationCompareOptions: "ServerSideDiff=true,IncludeMutationWebhook=true"}
	sources := []v1alpha1.ApplicationSource{app.Spec.GetSource()}
	app.Status.Sync = v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced, Revision: "rev1", ComparedTo: app.Spec.BuildComparedToStatus(sources)}
	liveCM := Unstructured(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test-cm","namespace":%q},"data":{"value":"a"}}`, test.FakeDestNamespace))
	targetManifest := fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test-cm","namespace":%q},"data":{"value":"b"}}`, test.FakeDestNamespace)
	manifestResp := &apiclient.ManifestResponse{Manifests: []string{targetManifest}, Namespace: test.FakeDestNamespace, Server: test.FakeClusterURL, Revision: "rev2"}
	cmKey := kube.NewResourceKey("", "ConfigMap", test.FakeDestNamespace, "test-cm")
	data := fakeData{
		apps:              []runtime.Object{app, &defaultProj},
		manifestResponses: []*apiclient.ManifestResponse{manifestResp, manifestResp, manifestResp},
		managedLiveObjs:   map[kube.ResourceKey]*unstructured.Unstructured{cmKey: liveCM},
	}
	ctrl := newFakeController(t.Context(), &data, nil)
	revisions := []string{""}

	compRes1, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotEqual(t, v1alpha1.SyncStatusCodeSynced, compRes1.syncStatus.Status)
	assert.NotEmpty(t, app.Status.GetConditions(map[v1alpha1.ApplicationConditionType]bool{v1alpha1.ApplicationConditionComparisonError: true}))

	app.Status.Sync = *compRes1.syncStatus
	_, err = ctrl.setAppManagedResources(t.Context(), &v1alpha1.Cluster{Server: "test", Name: "test"}, app, compRes1)
	require.NoError(t, err)
	data.managedLiveObjs[cmKey] = liveCM

	compRes2, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, false, false, nil, false)
	require.NoError(t, err)
	assert.NotEqual(t, v1alpha1.SyncStatusCodeSynced, compRes2.syncStatus.Status)

	t.Run("NegativeControlNoCache", func(t *testing.T) {
		data.managedLiveObjs[cmKey] = liveCM
		compResControl, err := ctrl.appStateManager.CompareAppState(t.Context(), app, &defaultProj, revisions, sources, true, false, nil, false)
		require.NoError(t, err)
		assert.NotEqual(t, v1alpha1.SyncStatusCodeSynced, compResControl.syncStatus.Status)
	})
}

func TestSyncWarningCondition(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	result := func(name, message string) *v1alpha1.ResourceResult {
		return &v1alpha1.ResourceResult{Group: "apps", Kind: "Deployment", Namespace: "default", Name: name, Message: message}
	}
	succeeded := func(resources ...*v1alpha1.ResourceResult) *v1alpha1.OperationState {
		return &v1alpha1.OperationState{
			Phase:      synccommon.OperationSucceeded,
			SyncResult: &v1alpha1.SyncOperationResult{Resources: resources},
		}
	}

	t.Run("no operation state yields no condition", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, syncWarningCondition(nil, now))
	})

	t.Run("operation without a sync result yields no condition", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, syncWarningCondition(&v1alpha1.OperationState{Phase: synccommon.OperationSucceeded}, now))
	})

	t.Run("a sync without warnings yields no condition", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, syncWarningCondition(succeeded(result("nginx", "deployment.apps/nginx configured")), now))
	})

	t.Run("a failed sync yields no condition", func(t *testing.T) {
		t.Parallel()
		state := succeeded(result("nginx", "Warning: deprecated"))
		state.Phase = synccommon.OperationFailed
		assert.Nil(t, syncWarningCondition(state, now))
	})

	t.Run("the warned resources are named", func(t *testing.T) {
		t.Parallel()
		cond := syncWarningCondition(succeeded(
			result("nginx", `deployment.apps/nginx configured. Warning: would violate PodSecurity "restricted:latest"`),
			result("quiet", "deployment.apps/quiet configured"),
			result("db", "deployment.apps/db configured. Warning: first\nWarning: second"),
		), now)

		require.NotNil(t, cond)
		assert.Equal(t, v1alpha1.ApplicationConditionSyncWarning, cond.Type)
		assert.False(t, cond.IsError())
		assert.Equal(t, &now, cond.LastTransitionTime)
		assert.Equal(t, "The last sync completed successfully but reported warnings for 2 resources: "+
			"apps/Deployment:default/nginx, apps/Deployment:default/db. "+
			"See each resource's message in the sync result for details.", cond.Message)
	})

	t.Run("a single warned resource reads in the singular", func(t *testing.T) {
		t.Parallel()
		cond := syncWarningCondition(succeeded(result("nginx", "Warning: deprecated")), now)

		require.NotNil(t, cond)
		assert.Contains(t, cond.Message, "warnings for 1 resource: apps/Deployment:default/nginx.")
	})

	t.Run("a cluster-scoped resource is named without a namespace", func(t *testing.T) {
		t.Parallel()
		crb := &v1alpha1.ResourceResult{
			Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding", Name: "my-crb", Message: "Warning: deprecated",
		}
		cond := syncWarningCondition(succeeded(crb), now)

		require.NotNil(t, cond)
		assert.Contains(t, cond.Message, "rbac.authorization.k8s.io/ClusterRoleBinding:my-crb.")
	})

	t.Run("the resource list is capped", func(t *testing.T) {
		t.Parallel()
		resources := make([]*v1alpha1.ResourceResult, 0, 500)
		for i := range 500 {
			resources = append(resources, result("nginx-"+strconv.Itoa(i), "Warning: deprecated"))
		}

		cond := syncWarningCondition(succeeded(resources...), now)

		require.NotNil(t, cond)
		assert.Contains(t, cond.Message, "warnings for 500 resources:")
		assert.Contains(t, cond.Message, "apps/Deployment:default/nginx-0")
		assert.NotContains(t, cond.Message, "nginx-10,")
		assert.Contains(t, cond.Message, "and 490 more.")
	})

	t.Run("long names keep the message bounded", func(t *testing.T) {
		t.Parallel()
		resources := make([]*v1alpha1.ResourceResult, 0, 50)
		for i := range 50 {
			resources = append(resources, result(strings.Repeat("n", 250)+strconv.Itoa(i), "Warning: deprecated"))
		}

		cond := syncWarningCondition(succeeded(resources...), now)

		require.NotNil(t, cond)
		assert.Less(t, len(cond.Message), 4096)
	})
}
