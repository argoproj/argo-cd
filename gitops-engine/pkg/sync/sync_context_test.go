package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/discovery"
	fakedisco "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	testcore "k8s.io/client-go/testing"
	"k8s.io/klog/v2/textlogger"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/diff"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/hook"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
	testingutils "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/testing"
)

func newTestSyncCtx(getResourceFunc *func(ctx context.Context, config *rest.Config, gvk schema.GroupVersionKind, name string, namespace string) (*unstructured.Unstructured, error), opts ...SyncOpt) *syncContext {
	sc := syncContext{
		config:    &rest.Config{},
		rawConfig: &rest.Config{},
		namespace: testingutils.FakeArgoCDNamespace,
		revision:  "FooBarBaz",
		disco:     &fakedisco.FakeDiscovery{Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources}},
		log:       textlogger.NewLogger(textlogger.NewConfig()).WithValues("application", "fake-app"),
		resources: map[kube.ResourceKey]reconciledResource{},
		syncRes:   map[string]synccommon.ResourceSyncResult{},
		validate:  true,
	}
	sc.permissionValidator = func(_ *unstructured.Unstructured, _ *metav1.APIResource) error {
		return nil
	}
	mockKubectl := kubetest.MockKubectlCmd{}

	sc.kubectl = &mockKubectl
	mockResourceOps := kubetest.MockResourceOps{}
	sc.resourceOps = &mockResourceOps
	if getResourceFunc != nil {
		mockKubectl.WithGetResourceFunc(*getResourceFunc)
		mockResourceOps.WithGetResourceFunc(*getResourceFunc)
	}

	for _, opt := range opts {
		opt(&sc)
	}
	return &sc
}

// make sure Validate means we don't validate
func TestSyncValidate(t *testing.T) {
	testCases := []struct {
		name        string
		replace     bool
		live        bool
		validate    bool
		expValidate bool
	}{
		{"noreplace, nolive, novalidate", false, false, false, false},
		{"noreplace, nolive, validate", false, false, true, true},
		{"noreplace, live, novalidate", false, true, false, false},
		{"noreplace, live, validate", false, true, true, true},
		{"replace, nolive, novalidate", true, false, false, false},
		{"replace, nolive, validate", true, false, true, true},
		{"replace, live, novalidate", true, true, false, false},
		// ReplaceResource operation does not accept validate option for some reason
		{"replace, live, validate", true, true, true, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			syncCtx := newTestSyncCtx(nil)
			pod := testingutils.NewPod()
			pod.SetNamespace("fake-argocd-ns")
			var liveObj []*unstructured.Unstructured
			if tc.live {
				liveObj = []*unstructured.Unstructured{pod}
			} else {
				liveObj = []*unstructured.Unstructured{nil}
			}
			syncCtx.resources = groupResources(ReconciliationResult{
				Live:   liveObj,
				Target: []*unstructured.Unstructured{pod},
			})
			syncCtx.validate = tc.validate
			syncCtx.replace = tc.replace

			syncCtx.Sync(t.Context())

			// kubectl := syncCtx.kubectl.(*kubetest.MockKubectlCmd)
			resourceOps, _ := syncCtx.resourceOps.(*kubetest.MockResourceOps)
			assert.Equal(t, tc.expValidate, resourceOps.GetLastValidate())
		})
	}
}

func TestSyncNotPermittedNamespace(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithPermissionValidator(func(_ *unstructured.Unstructured, _ *metav1.APIResource) error {
		return errors.New("not permitted in project")
	}))
	targetPod := testingutils.NewPod()
	targetPod.SetNamespace("kube-system")
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, nil},
		Target: []*unstructured.Unstructured{targetPod, testingutils.NewService()},
	})
	syncCtx.Sync(context.Background())
	phase, _, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Contains(t, resources[0].Message, "not permitted in project")
}

func TestSyncNamespaceCreatedBeforeDryRunWithoutFailure(t *testing.T) {
	pod := testingutils.NewPod()
	syncCtx := newTestSyncCtx(nil, WithNamespaceModifier(func(_, _ *unstructured.Unstructured) (bool, error) {
		return true, nil
	}))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, nil},
		Target: []*unstructured.Unstructured{pod},
	})

	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"})
	ns.SetName(testingutils.FakeArgoCDNamespace)

	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme())
	fakeDynamicClient.PrependReactor("get", "namespaces", func(action testcore.Action) (bool, runtime.Object, error) {
		return true, ns, nil
	})
	syncCtx.dynamicIf = fakeDynamicClient

	syncCtx.Sync(context.Background())
	phase, msg, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for healthy state of /Namespace/fake-argocd-ns", msg)
	require.Len(t, resources, 1)
	assert.Equal(t, "Namespace", resources[0].ResourceKey.Kind)
	assert.Equal(t, synccommon.ResultCodeSynced, resources[0].Status)
}

func TestSyncNamespaceCreatedBeforeDryRunWithFailure(t *testing.T) {
	pod := testingutils.NewPod()
	syncCtx := newTestSyncCtx(nil, WithNamespaceModifier(func(_, _ *unstructured.Unstructured) (bool, error) {
		return true, nil
	}), func(ctx *syncContext) {
		resourceOps := ctx.resourceOps.(*kubetest.MockResourceOps)
		resourceOps.ExecuteForDryRun = true
		resourceOps.Commands = map[string]kubetest.KubectlOutput{}
		resourceOps.Commands[pod.GetName()] = kubetest.KubectlOutput{
			Output: "should not be returned",
			Err:    errors.New("invalid object failing dry-run"),
		}
	})
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, nil},
		Target: []*unstructured.Unstructured{pod},
	})
	syncCtx.Sync(context.Background())
	phase, msg, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Equal(t, "one or more objects failed to apply (dry run)", msg)
	require.Len(t, resources, 2)
	assert.Equal(t, "Namespace", resources[0].ResourceKey.Kind)
	assert.Equal(t, synccommon.ResultCodeSynced, resources[0].Status)
	assert.Equal(t, "Pod", resources[1].ResourceKey.Kind)
	assert.Equal(t, synccommon.ResultCodeSyncFailed, resources[1].Status)
	assert.Equal(t, "invalid object failing dry-run", resources[1].Message)
}

func TestSyncCreateInSortedOrder(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, nil},
		Target: []*unstructured.Unstructured{testingutils.NewPod(), testingutils.NewService()},
	})
	syncCtx.Sync(context.Background())

	phase, _, resources := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Len(t, resources, 2)
	for i := range resources {
		result := resources[i]
		switch result.ResourceKey.Kind {
		case "Pod":
			assert.Equal(t, synccommon.ResultCodeSynced, result.Status)
			assert.Empty(t, result.Message)
		case "Service":
			assert.Empty(t, result.Message)
		default:
			t.Error("Resource isn't a pod or a service")
		}
	}
}

func TestSyncCustomResources(t *testing.T) {
	type fields struct {
		skipDryRunAnnotationPresent                bool
		skipDryRunAnnotationPresentForAllResources bool
		crdAlreadyPresent                          bool
		crdInSameSync                              bool
	}

	tests := []struct {
		name        string
		fields      fields
		wantDryRun  bool
		wantSuccess bool
	}{
		{"unknown crd", fields{
			skipDryRunAnnotationPresent: false, crdAlreadyPresent: false, crdInSameSync: false,
		}, true, false},
		{"crd present in same sync", fields{
			skipDryRunAnnotationPresent: false, crdAlreadyPresent: false, crdInSameSync: true,
		}, false, true},
		{"crd is already present in cluster", fields{
			skipDryRunAnnotationPresent: false, crdAlreadyPresent: true, crdInSameSync: false,
		}, true, true},
		{"crd is already present in cluster, skip dry run annotated", fields{
			skipDryRunAnnotationPresent: true, crdAlreadyPresent: true, crdInSameSync: false,
		}, true, true},
		{"unknown crd, skip dry run annotated", fields{
			skipDryRunAnnotationPresent: true, crdAlreadyPresent: false, crdInSameSync: false,
		}, false, true},
		{"unknown crd, skip dry run annotated on app level", fields{
			skipDryRunAnnotationPresentForAllResources: true, crdAlreadyPresent: false, crdInSameSync: false,
		}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			knownCustomResourceTypes := []metav1.APIResource{}
			if tt.fields.crdAlreadyPresent {
				knownCustomResourceTypes = append(knownCustomResourceTypes, metav1.APIResource{Kind: "TestCrd", Group: "test.io", Version: "v1", Namespaced: true, Verbs: testingutils.CommonVerbs})
			}

			syncCtx := newTestSyncCtx(nil)
			fakeDisco := syncCtx.disco.(*fakedisco.FakeDiscovery)
			fakeDisco.Resources = append(fakeDisco.Resources, &metav1.APIResourceList{
				GroupVersion: "test.io/v1",
				APIResources: knownCustomResourceTypes,
			})

			cr := testingutils.Unstructured(`
{
  "apiVersion": "test.io/v1",
  "kind": "TestCrd",
  "metadata": {
    "name": "my-resource"
  }
}
`)

			if tt.fields.skipDryRunAnnotationPresent {
				cr.SetAnnotations(map[string]string{synccommon.AnnotationSyncOptions: "SkipDryRunOnMissingResource=true"})
			}

			if tt.fields.skipDryRunAnnotationPresentForAllResources {
				syncCtx.skipDryRunOnMissingResource = true
			}

			resources := []*unstructured.Unstructured{cr}
			if tt.fields.crdInSameSync {
				resources = append(resources, testingutils.NewCRD())
			}

			syncCtx.resources = groupResources(ReconciliationResult{
				Live:   make([]*unstructured.Unstructured, len(resources)),
				Target: resources,
			})

			tasks, successful := syncCtx.getSyncTasks(context.Background())

			if successful != tt.wantSuccess {
				t.Errorf("successful = %v, want: %v", successful, tt.wantSuccess)
				return
			}

			skipDryRun := false
			for _, task := range tasks {
				if task.targetObj.GetKind() == cr.GetKind() {
					skipDryRun = task.skipDryRun
					break
				}
			}

			assert.Equalf(t, tt.wantDryRun, !skipDryRun, "dryRun = %v, want: %v", !skipDryRun, tt.wantDryRun)
		})
	}
}

func TestSyncSuccessfully(t *testing.T) {
	newSvc := testingutils.NewService()
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false),
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			newSvc.GetName(): health.HealthStatusDegraded, // Always failed
		})))

	pod := testingutils.NewPod()
	pod.SetNamespace(testingutils.FakeArgoCDNamespace)
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, pod},
		Target: []*unstructured.Unstructured{newSvc, nil},
	})

	// Since we only have one step, we consider the sync successful if the manifest were applied correctly.
	// In this case, we do not need to run the sync again to evaluate the health
	syncCtx.Sync(context.Background())
	phase, _, resources := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Len(t, resources, 2)
	for i := range resources {
		result := resources[i]
		switch result.ResourceKey.Kind {
		case "Pod":
			assert.Equal(t, synccommon.ResultCodePruned, result.Status)
			assert.Equal(t, "pruned", result.Message)
		case "Service":
			assert.Equal(t, synccommon.ResultCodeSynced, result.Status)
			assert.Empty(t, result.Message)
		default:
			t.Error("Resource isn't a pod or a service")
		}
	}
}

func TestSyncSuccessfully_Multistep(t *testing.T) {
	newSvc := testingutils.NewService()
	newSvc.SetNamespace(testingutils.FakeArgoCDNamespace)
	testingutils.Annotate(newSvc, synccommon.AnnotationSyncWave, "0")

	newSvc2 := testingutils.NewService()
	newSvc.SetNamespace(testingutils.FakeArgoCDNamespace)
	newSvc2.SetName("new-svc-2")
	testingutils.Annotate(newSvc2, synccommon.AnnotationSyncWave, "5")

	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false),
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			newSvc.GetName(): health.HealthStatusHealthy,
		})))

	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, nil},
		Target: []*unstructured.Unstructured{newSvc, newSvc2},
	})

	// Since we have multiple step, we need to run the sync again to evaluate the health of current phase
	// (wave 0) and start the new phase (wave 5).
	syncCtx.Sync(context.Background())
	phase, message, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for healthy state of /Service/my-service", message)
	assert.Len(t, resources, 1)
	assert.Equal(t, kube.GetResourceKey(newSvc), resources[0].ResourceKey)

	// Update the live resources for the next sync
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{newSvc, nil},
		Target: []*unstructured.Unstructured{newSvc, newSvc2},
	})

	syncCtx.Sync(context.Background())
	phase, message, resources = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Equal(t, "successfully synced (all tasks run)", message)
	assert.Len(t, resources, 2)
}

func TestSyncSuccessfully_MultistepSkipHealthCheck(t *testing.T) {
	// targetSkip and liveSkip control whether the desired and the live wave-0 Service carry the option.
	newTest := func(t *testing.T, targetSkip, liveSkip bool) *syncContext {
		t.Helper()
		newSvc := testingutils.NewService()
		newSvc.SetNamespace(testingutils.FakeArgoCDNamespace)
		testingutils.Annotate(newSvc, synccommon.AnnotationSyncWave, "0")
		liveSvc := newSvc.DeepCopy()
		if targetSkip {
			testingutils.Annotate(newSvc, synccommon.AnnotationSyncOptions, synccommon.SyncOptionSkipHealthCheck)
		}
		if liveSkip {
			testingutils.Annotate(liveSvc, synccommon.AnnotationSyncOptions, synccommon.SyncOptionSkipHealthCheck)
		}

		newSvc2 := testingutils.NewService()
		newSvc2.SetNamespace(testingutils.FakeArgoCDNamespace)
		newSvc2.SetName("new-svc-2")
		testingutils.Annotate(newSvc2, synccommon.AnnotationSyncWave, "5")

		// The wave 0 resource never becomes healthy.
		syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false),
			WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
				newSvc.GetName(): health.HealthStatusProgressing,
			})))

		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, nil},
			Target: []*unstructured.Unstructured{newSvc, newSvc2},
		})

		syncCtx.Sync(t.Context())
		phase, message, resources := syncCtx.GetState()
		require.Equal(t, synccommon.OperationRunning, phase)
		require.Equal(t, "waiting for healthy state of /Service/my-service", message)
		require.Len(t, resources, 1)

		// Update the live resources for the next sync
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{liveSvc, nil},
			Target: []*unstructured.Unstructured{newSvc, newSvc2},
		})
		return syncCtx
	}

	t.Run("without SkipHealthCheck the next wave waits for healthy", func(t *testing.T) {
		syncCtx := newTest(t, false, false)
		syncCtx.Sync(t.Context())
		phase, message, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationRunning, phase)
		assert.Equal(t, "waiting for healthy state of /Service/my-service", message)
		assert.Len(t, resources, 1)
	})

	t.Run("SkipHealthCheck removed from the desired state takes effect in the same sync", func(t *testing.T) {
		syncCtx := newTest(t, false, true)
		syncCtx.Sync(t.Context())
		phase, message, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationRunning, phase)
		assert.Equal(t, "waiting for healthy state of /Service/my-service", message)
		assert.Len(t, resources, 1)
	})

	t.Run("with SkipHealthCheck the next wave proceeds", func(t *testing.T) {
		syncCtx := newTest(t, true, false)
		syncCtx.Sync(t.Context())
		phase, message, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationSucceeded, phase)
		assert.Equal(t, "successfully synced (all tasks run)", message)
		assert.Len(t, resources, 2)
		result := getResourceResult(resources, kube.NewResourceKey("", "Service", testingutils.FakeArgoCDNamespace, "my-service"))
		require.NotNil(t, result)
		assert.Equal(t, synccommon.ResultCodeSynced, result.Status)
		assert.Equal(t, synccommon.OperationSucceeded, result.HookPhase)
	})
}

func TestSync_SkipHealthCheckDegradedWithPostSyncHook(t *testing.T) {
	// A Sync-phase resource that reports Degraded, followed by a PostSync hook.
	newTest := func(t *testing.T, skip bool) (*syncContext, *unstructured.Unstructured, *unstructured.Unstructured) {
		t.Helper()
		svc := testingutils.NewService()
		svc.SetNamespace(testingutils.FakeArgoCDNamespace)
		if skip {
			testingutils.Annotate(svc, synccommon.AnnotationSyncOptions, synccommon.SyncOptionSkipHealthCheck)
		}
		postSyncHook := newHook("post-sync-hook", synccommon.HookTypePostSync, synccommon.HookDeletePolicyBeforeHookCreation)

		syncCtx := newTestSyncCtx(nil,
			WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
				svc.GetName():          health.HealthStatusDegraded,
				postSyncHook.GetName(): health.HealthStatusHealthy,
			})))
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{svc},
		})
		syncCtx.hooks = []*unstructured.Unstructured{postSyncHook}
		syncCtx.dynamicIf = fake.NewSimpleDynamicClient(runtime.NewScheme())

		// First sync applies the Sync phase and waits for the Service.
		syncCtx.Sync(t.Context())
		phase, message, resources := syncCtx.GetState()
		require.Equal(t, synccommon.OperationRunning, phase)
		require.Equal(t, "waiting for healthy state of /Service/my-service", message)
		require.Len(t, resources, 1)

		// The Service now exists and is Degraded.
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{svc},
			Target: []*unstructured.Unstructured{svc},
		})
		return syncCtx, svc, postSyncHook
	}

	t.Run("without SkipHealthCheck a Degraded resource fails the sync and the PostSync hook does not run", func(t *testing.T) {
		syncCtx, svc, _ := newTest(t, false)
		syncCtx.Sync(t.Context())
		phase, message, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationFailed, phase)
		assert.Equal(t, "one or more synchronization tasks completed unsuccessfully", message)
		assert.Len(t, resources, 1)
		result := getResourceResult(resources, kube.GetResourceKey(svc))
		require.NotNil(t, result)
		assert.Equal(t, synccommon.OperationFailed, result.HookPhase)
	})

	t.Run("with SkipHealthCheck a Degraded resource completes and the PostSync hook runs", func(t *testing.T) {
		syncCtx, svc, postSyncHook := newTest(t, true)
		syncCtx.Sync(t.Context())
		phase, message, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationRunning, phase)
		assert.Equal(t, "waiting for completion of hook /Pod/post-sync-hook", message)
		assert.Len(t, resources, 2)
		result := getResourceResult(resources, kube.GetResourceKey(svc))
		require.NotNil(t, result)
		assert.Equal(t, synccommon.ResultCodeSynced, result.Status)
		assert.Equal(t, synccommon.OperationSucceeded, result.HookPhase)

		// The hook completes.
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{svc, postSyncHook},
			Target: []*unstructured.Unstructured{svc, nil},
		})
		syncCtx.Sync(t.Context())
		phase, message, resources = syncCtx.GetState()
		assert.Equal(t, synccommon.OperationSucceeded, phase)
		assert.Equal(t, "successfully synced (no more tasks)", message)
		assert.Len(t, resources, 2)
	})
}

func TestSync_MultistepResourceDeletionMidstep(t *testing.T) {
	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod1.SetNamespace("fake-argocd-ns")
	pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	pod2.SetNamespace("fake-argocd-ns")
	pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "2"})

	tests := []struct {
		name              string
		resourcesStart    map[kube.ResourceKey]reconciledResource
		resourcesChange   map[kube.ResourceKey]reconciledResource
		statusExpected    synccommon.ResultCode
		hookPhaseExpected synccommon.OperationPhase
		clientGet         bool
	}{
		{
			name: "resource deleted during multistep",
			resourcesStart: groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{pod1, pod2},
				Target: []*unstructured.Unstructured{pod1, pod2},
			}),
			resourcesChange: groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{nil, pod2},
				Target: []*unstructured.Unstructured{pod1, pod2},
			}),
			statusExpected:    synccommon.ResultCodeSyncFailed,
			hookPhaseExpected: synccommon.OperationError,
			clientGet:         false,
		},
		{
			name: "no false positive on resource creation",
			resourcesStart: groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{nil, pod2},
				Target: []*unstructured.Unstructured{pod1, pod2},
			}),
			resourcesChange: groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{pod1, pod2},
				Target: []*unstructured.Unstructured{pod1, pod2},
			}),
			statusExpected:    synccommon.ResultCodeSynced,
			hookPhaseExpected: synccommon.OperationRunning,
			clientGet:         false,
		},
		{
			name: "resource created after task sync started",
			resourcesStart: groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{nil, pod2},
				Target: []*unstructured.Unstructured{pod1, pod2},
			}),
			resourcesChange: groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{nil, pod2},
				Target: []*unstructured.Unstructured{pod1, pod2},
			}),
			statusExpected:    synccommon.ResultCodeSynced,
			hookPhaseExpected: synccommon.OperationRunning,
			clientGet:         true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			syncCtx := newTestSyncCtx(nil, WithResourceModificationChecker(true, diffResultList()))
			syncCtx.resources = tt.resourcesStart

			fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme())
			if tt.clientGet {
				fakeDynamicClient.PrependReactor("get", "pods", func(action testcore.Action) (bool, runtime.Object, error) {
					return true, pod1, nil
				})
			}
			syncCtx.dynamicIf = fakeDynamicClient

			syncCtx.Sync(context.Background())
			phase, _, resources := syncCtx.GetState()
			assert.Len(t, resources, 1)
			assert.Equal(t, "pod-1", resources[0].ResourceKey.Name)
			assert.Equal(t, synccommon.OperationRunning, phase)
			assert.Equal(t, synccommon.ResultCodeSynced, resources[0].Status)
			assert.Equal(t, synccommon.OperationRunning, resources[0].HookPhase)

			syncCtx.resources = tt.resourcesChange

			syncCtx.Sync(context.Background())
			phase, _, resources = syncCtx.GetState()
			assert.Equal(t, synccommon.OperationRunning, phase)
			assert.Len(t, resources, 1)
			assert.Equal(t, "pod-1", resources[0].ResourceKey.Name)
			assert.Equal(t, tt.statusExpected, resources[0].Status)
			assert.Equal(t, tt.hookPhaseExpected, resources[0].HookPhase)
		})
	}
}

func TestSyncDeleteSuccessfully(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
	svc := testingutils.NewService()
	svc.SetNamespace(testingutils.FakeArgoCDNamespace)
	pod := testingutils.NewPod()
	pod.SetNamespace(testingutils.FakeArgoCDNamespace)
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{svc, pod},
		Target: []*unstructured.Unstructured{nil, nil},
	})

	syncCtx.Sync(context.Background())
	phase, _, resources := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationSucceeded, phase)
	for i := range resources {
		result := resources[i]
		switch result.ResourceKey.Kind {
		case "Pod":
			assert.Equal(t, synccommon.ResultCodePruned, result.Status)
			assert.Equal(t, "pruned", result.Message)
		case "Service":
			assert.Equal(t, synccommon.ResultCodePruned, result.Status)
			assert.Equal(t, "pruned", result.Message)
		default:
			t.Error("Resource isn't a pod or a service")
		}
	}
}

func TestSyncCreateFailure(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)
	testSvc := testingutils.NewService()
	mockKubectl := &kubetest.MockKubectlCmd{
		Commands: map[string]kubetest.KubectlOutput{
			testSvc.GetName(): {
				Output: "",
				Err:    errors.New("foo"),
			},
		},
	}
	syncCtx.kubectl = mockKubectl
	mockResourceOps := &kubetest.MockResourceOps{
		Commands: map[string]kubetest.KubectlOutput{
			testSvc.GetName(): {
				Output: "",
				Err:    errors.New("foo"),
			},
		},
	}
	syncCtx.resourceOps = mockResourceOps
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{testSvc},
	})

	syncCtx.Sync(context.Background())
	_, _, resources := syncCtx.GetState()

	assert.Len(t, resources, 1)
	result := resources[0]
	assert.Equal(t, synccommon.ResultCodeSyncFailed, result.Status)
	assert.Equal(t, "foo", result.Message)
}

func TestSync_ApplyOutOfSyncOnly(t *testing.T) {
	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod1.SetNamespace("fake-argocd-ns")
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	pod2.SetNamespace("fake-argocd-ns")
	pod3 := testingutils.NewPod()
	pod3.SetName("pod-3")
	pod3.SetNamespace("fake-argocd-ns")

	syncCtx := newTestSyncCtx(nil)
	syncCtx.applyOutOfSyncOnly = true
	t.Run("modificationResult=nil", func(t *testing.T) {
		syncCtx.modificationResult = nil
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3},
			Target: []*unstructured.Unstructured{pod1, nil, pod3},
		})

		syncCtx.Sync(context.Background())
		phase, _, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationSucceeded, phase)
		assert.Len(t, resources, 3)
	})

	syncCtx = newTestSyncCtx(nil, WithResourceModificationChecker(true, diffResultList()))
	t.Run("applyOutOfSyncOnly=true", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3},
			Target: []*unstructured.Unstructured{pod1, nil, pod3},
		})

		syncCtx.Sync(context.Background())
		phase, _, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationSucceeded, phase)
		assert.Len(t, resources, 2)
		for _, r := range resources {
			switch r.ResourceKey.Name {
			case "pod-1":
				assert.Equal(t, synccommon.ResultCodeSynced, r.Status)
			case "pod-2":
				assert.Equal(t, synccommon.ResultCodePruneSkipped, r.Status)
			case "pod-3":
				t.Error("pod-3 should have been skipped, as no change")
			}
		}
	})

	pod4 := testingutils.NewPod()
	pod4.SetName("pod-4")
	t.Run("applyOutOfSyncOnly=true and missing resource key", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3, pod4},
			Target: []*unstructured.Unstructured{pod1, nil, pod3, pod4},
		})

		syncCtx.Sync(context.Background())
		phase, _, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationSucceeded, phase)
		assert.Len(t, resources, 3)
	})

	t.Run("applyOutOfSyncOnly=true and prune=true", func(t *testing.T) {
		syncCtx = newTestSyncCtx(nil, WithResourceModificationChecker(true, diffResultList()))
		syncCtx.applyOutOfSyncOnly = true
		syncCtx.prune = true
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3},
			Target: []*unstructured.Unstructured{pod1, nil, pod3},
		})

		syncCtx.Sync(context.Background())
		phase, _, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationSucceeded, phase)
		assert.Len(t, resources, 2)
		for _, r := range resources {
			switch r.ResourceKey.Name {
			case "pod-1":
				assert.Equal(t, synccommon.ResultCodeSynced, r.Status)
			case "pod-2":
				assert.Equal(t, synccommon.ResultCodePruned, r.Status)
			case "pod-3":
				t.Error("pod-3 should have been skipped, as no change")
			}
		}
	})

	t.Run("applyOutOfSyncOnly=true and syncwaves", func(t *testing.T) {
		syncCtx = newTestSyncCtx(nil, WithResourceModificationChecker(true, diffResultList()))
		syncCtx.applyOutOfSyncOnly = true
		syncCtx.prune = true
		pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "2"})
		pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "3"})
		pod3.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})

		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3},
			Target: []*unstructured.Unstructured{pod1, nil, pod3},
		})

		fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme())
		fakeDynamicClient.PrependReactor("get", "pods", func(action testcore.Action) (bool, runtime.Object, error) {
			return true, pod1, nil
		})
		syncCtx.dynamicIf = fakeDynamicClient

		syncCtx.Sync(context.Background())
		phase, _, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationRunning, phase)
		assert.Len(t, resources, 1)
		assert.Equal(t, "pod-1", resources[0].ResourceKey.Name)
		assert.Equal(t, synccommon.ResultCodeSynced, resources[0].Status)
		assert.Equal(t, synccommon.OperationRunning, resources[0].HookPhase)

		syncCtx.Sync(context.Background())
		phase, _, resources = syncCtx.GetState()
		assert.Equal(t, synccommon.OperationRunning, phase)
		assert.Len(t, resources, 1)
		assert.Equal(t, "pod-1", resources[0].ResourceKey.Name)
		assert.Equal(t, synccommon.ResultCodeSynced, resources[0].Status)
		assert.Equal(t, synccommon.OperationRunning, resources[0].HookPhase)
	})
}

func TestSync_ApplyOutOfSyncOnly_ClusterResources(t *testing.T) {
	ns1 := testingutils.NewNamespace()
	ns1.SetName("ns-1")
	ns1.SetNamespace("")

	ns2 := testingutils.NewNamespace()
	ns2.SetName("ns-2")
	ns1.SetNamespace("")

	ns3 := testingutils.NewNamespace()
	ns3.SetName("ns-3")
	ns3.SetNamespace("")

	ns2Target := testingutils.NewNamespace()
	ns2Target.SetName("ns-2")
	// set namespace for a cluster scoped resource. This is to simulate the behaviour, where the Application's
	// spec.destination.namespace is set for all resources that does not have a namespace set, irrespective of whether
	// the resource is cluster scoped or namespace scoped.
	//
	// Refer to https://github.com/argoproj/argo-cd/blob/8007df5f6c5dd78a1a8cef73569468ce4d83682c/gitops-engine/pkg/sync/sync_context.go#L827-L833
	ns2Target.SetNamespace("ns-2")

	syncCtx := newTestSyncCtx(nil, WithResourceModificationChecker(true, diffResultListClusterResource()))
	syncCtx.applyOutOfSyncOnly = true

	t.Run("cluster resource with target ns having namespace filled", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, ns2, ns3},
			Target: []*unstructured.Unstructured{ns1, ns2Target, ns3},
		})

		syncCtx.Sync(context.Background())
		phase, _, resources := syncCtx.GetState()
		assert.Equal(t, synccommon.OperationSucceeded, phase)
		assert.Len(t, resources, 1)
		for _, r := range resources {
			switch r.ResourceKey.Name {
			case "ns-1":
				// ns-1 namespace does not exist yet in the cluster, so it must create it and resource must go to
				// synced state.
				assert.Equal(t, synccommon.ResultCodeSynced, r.Status)
			case "ns-2":
				// ns-2 namespace already exist and is synced. However, the target resource has metadata.namespace set for
				// a cluster resource. This namespace must not be synced again, as the object already exists and
				// a change in namespace for a cluster resource has no meaning and hence must not be treated as an
				// out-of-sync resource.
				t.Error("ns-2 should have been skipped, as no change")
			case "ns-3":
				// ns-3 namespace exists and there is no change in the target's metadata.namespace value. So it must not try to sync again.
				t.Error("ns-3 should have been skipped, as no change")
			}
		}
	})
}

func TestSyncPruneFailure(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
	mockKubectl := &kubetest.MockKubectlCmd{
		Commands: map[string]kubetest.KubectlOutput{
			"test-service": {
				Output: "",
				Err:    errors.New("foo"),
			},
		},
	}
	syncCtx.kubectl = mockKubectl
	mockResourceOps := kubetest.MockResourceOps{
		Commands: map[string]kubetest.KubectlOutput{
			"test-service": {
				Output: "",
				Err:    errors.New("foo"),
			},
		},
	}
	syncCtx.resourceOps = &mockResourceOps
	testSvc := testingutils.NewService()
	testSvc.SetName("test-service")
	testSvc.SetNamespace(testingutils.FakeArgoCDNamespace)
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{testSvc},
		Target: []*unstructured.Unstructured{testSvc},
	})

	syncCtx.Sync(context.Background())
	phase, _, resources := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Len(t, resources, 1)
	result := resources[0]
	assert.Equal(t, synccommon.ResultCodeSyncFailed, result.Status)
	assert.Equal(t, "foo", result.Message)
}

type APIServerMock struct {
	calls       int
	errorStatus int
	errorBody   []byte
}

func (s *APIServerMock) newHttpServer(t *testing.T, apiFailuresCount int) *httptest.Server {
	t.Helper()
	stable := metav1.APIResourceList{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{
			{Name: "pods", Namespaced: true, Kind: "Pod"},
			{Name: "services", Namespaced: true, Kind: "Service", Verbs: metav1.Verbs{"get"}},
			{Name: "namespaces", Namespaced: false, Kind: "Namespace"},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.calls++
		if s.calls <= apiFailuresCount {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(s.errorStatus)
			w.Write(s.errorBody) // nolint:errcheck
			return
		}
		var list any
		switch req.URL.Path {
		case "/api/v1":
			list = &stable
		case "/apis/v1":
			list = &stable
		default:
			t.Logf("unexpected request: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}

		output, err := json.Marshal(list)
		if err != nil {
			t.Errorf("unexpected encoding error: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(output) // nolint:errcheck
	}))
	return server
}

func TestServerResourcesRetry(t *testing.T) {
	type fixture struct {
		apiServerMock *APIServerMock
		httpServer    *httptest.Server
		syncCtx       *syncContext
	}
	setup := func(t *testing.T, apiFailuresCount int) *fixture {
		t.Helper()
		syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, false, false, true))

		unauthorizedStatus := &metav1.Status{
			Status:  metav1.StatusFailure,
			Code:    http.StatusUnauthorized,
			Reason:  metav1.StatusReasonUnauthorized,
			Message: "some error",
		}
		unauthorizedJSON, err := json.Marshal(unauthorizedStatus)
		if err != nil {
			t.Errorf("unexpected encoding error while marshaling unauthorizedStatus: %v", err)
			return nil
		}
		server := &APIServerMock{
			errorStatus: http.StatusUnauthorized,
			errorBody:   unauthorizedJSON,
		}
		httpServer := server.newHttpServer(t, apiFailuresCount)

		syncCtx.disco = discovery.NewDiscoveryClientForConfigOrDie(&rest.Config{Host: httpServer.URL})
		testSvc := testingutils.NewService()
		testSvc.SetName("test-service")
		testSvc.SetNamespace(testingutils.FakeArgoCDNamespace)
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{testSvc, testSvc, testSvc, testSvc},
			Target: []*unstructured.Unstructured{testSvc, testSvc, testSvc, testSvc},
		})
		return &fixture{
			apiServerMock: server,
			httpServer:    httpServer,
			syncCtx:       syncCtx,
		}
	}
	type testCase struct {
		desc               string
		apiFailureCount    int
		apiErrorHTTPStatus int
		expectedAPICalls   int
		expectedResources  int
		expectedPhase      synccommon.OperationPhase
		expectedMessage    string
	}
	testCases := []testCase{
		{
			desc:              "will return success when no api failure",
			apiFailureCount:   0,
			expectedAPICalls:  1,
			expectedResources: 1,
			expectedPhase:     synccommon.OperationSucceeded,
			expectedMessage:   "success",
		},
		{
			desc:              "will return success after 1 api failure attempt",
			apiFailureCount:   1,
			expectedAPICalls:  2,
			expectedResources: 1,
			expectedPhase:     synccommon.OperationSucceeded,
			expectedMessage:   "success",
		},
		{
			desc:              "will return success after 2 api failure attempt",
			apiFailureCount:   2,
			expectedAPICalls:  3,
			expectedResources: 1,
			expectedPhase:     synccommon.OperationSucceeded,
			expectedMessage:   "success",
		},
		{
			desc:              "will return success after 3 api failure attempt",
			apiFailureCount:   3,
			expectedAPICalls:  4,
			expectedResources: 1,
			expectedPhase:     synccommon.OperationSucceeded,
			expectedMessage:   "success",
		},
		{
			desc:              "will return success after 4 api failure attempt",
			apiFailureCount:   4,
			expectedAPICalls:  5,
			expectedResources: 1,
			expectedPhase:     synccommon.OperationSucceeded,
			expectedMessage:   "success",
		},
		{
			desc:              "will fail after 5 api failure attempt",
			apiFailureCount:   5,
			expectedAPICalls:  5,
			expectedResources: 1,
			expectedPhase:     synccommon.OperationFailed,
			expectedMessage:   "not valid",
		},
		{
			desc:               "will not retry if returned error is different than Unauthorized",
			apiErrorHTTPStatus: http.StatusConflict,
			apiFailureCount:    1,
			expectedAPICalls:   1,
			expectedResources:  1,
			expectedPhase:      synccommon.OperationFailed,
			expectedMessage:    "not valid",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			// Given
			t.Parallel()
			fixture := setup(t, tc.apiFailureCount)
			defer fixture.httpServer.Close()
			if tc.apiErrorHTTPStatus != 0 {
				fixture.apiServerMock.errorStatus = tc.apiErrorHTTPStatus
			}

			// When
			fixture.syncCtx.Sync(context.Background())
			phase, msg, resources := fixture.syncCtx.GetState()

			// Then
			assert.Equal(t, tc.expectedAPICalls, fixture.apiServerMock.calls, "api calls mismatch")
			assert.Len(t, resources, tc.expectedResources, "resources len mismatch")
			assert.Contains(t, msg, tc.expectedMessage, "expected message mismatch")
			require.Equal(t, tc.expectedPhase, phase, "expected phase mismatch")
			require.Len(t, fixture.syncCtx.syncRes, 1, "sync result len mismatch")
		})
	}
}

func TestSync_getSyncTasks_FailureMessage(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)

	liveSvc := testingutils.NewService()
	liveSvc.SetName("test-service")
	liveSvc.SetNamespace(testingutils.FakeArgoCDNamespace)
	targetSvc := liveSvc.DeepCopy()

	reactorCalls := 0
	fakeDisco := &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{
			Resources: []*metav1.APIResourceList{},
		},
	}
	fakeDisco.PrependReactor("get", "resource", func(action testcore.Action) (handled bool, ret runtime.Object, err error) {
		reactorCalls++
		return true, nil, errors.New("discovery failed")
	})
	syncCtx.disco = fakeDisco

	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{liveSvc},
		Target: []*unstructured.Unstructured{targetSvc},
	})

	syncCtx.Sync(context.Background())
	phase, msg, _ := syncCtx.GetState()

	require.Positive(t, reactorCalls, "FakeDiscovery reactor must have been invoked for this test to be meaningful")

	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Contains(t, msg, "one or more synchronization tasks are not valid")
	assert.Contains(t, msg, "discovery failed")
}

func Test_getSyncTasks_ErrorCaching(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)

	svc1 := testingutils.NewService()
	svc1.SetName("svc1")
	svc1Live := svc1.DeepCopy()

	svc2 := testingutils.NewService()
	svc2.SetName("svc2")
	svc2Live := svc2.DeepCopy()

	discoveryCalls := 0
	fakeDisco := &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{
			Resources: []*metav1.APIResourceList{},
		},
	}
	fakeDisco.PrependReactor("get", "resource", func(action testcore.Action) (handled bool, ret runtime.Object, err error) {
		discoveryCalls++
		return true, nil, errors.New("persistent discovery error")
	})
	syncCtx.disco = fakeDisco

	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{svc1Live, svc2Live},
		Target: []*unstructured.Unstructured{svc1, svc2},
	})

	tasks, ok := syncCtx.getSyncTasks(context.Background())
	assert.False(t, ok)
	assert.NotNil(t, tasks)

	require.Positive(t, discoveryCalls, "FakeDiscovery reactor must have been invoked for the caching test to be meaningful")
	assert.Equal(t, 1, discoveryCalls, "Discovery should have been called only once due to error caching")
}

func TestDoNotSyncOrPruneHooks(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, false, false, true))
	targetPod := testingutils.NewPod()
	targetPod.SetName("do-not-create-me")
	targetPod.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "PreSync"})
	liveSvc := testingutils.NewService()
	liveSvc.SetName("do-not-prune-me")
	liveSvc.SetNamespace(testingutils.FakeArgoCDNamespace)
	liveSvc.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "PreSync"})

	syncCtx.hooks = []*unstructured.Unstructured{targetPod, liveSvc}
	syncCtx.Sync(context.Background())
	phase, _, resources := syncCtx.GetState()
	assert.Empty(t, resources)
	assert.Equal(t, synccommon.OperationSucceeded, phase)
}

func TestDoNotPruneAppLevelPruneFalse(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
	pod := testingutils.NewPod()
	syncCtx.defaultPruneOption = new("false")
	pod.SetNamespace(testingutils.FakeArgoCDNamespace)
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{pod},
		Target: []*unstructured.Unstructured{nil},
	})

	syncCtx.Sync(context.Background())
	phase, _, resources := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Len(t, resources, 1)
	assert.Equal(t, synccommon.ResultCodePruneSkipped, resources[0].Status)
	assert.Equal(t, "ignored (no prune)", resources[0].Message)

	syncCtx.Sync(context.Background())

	phase, _, _ = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationSucceeded, phase)
}

func TestDoNotPruneResourceLevelPruneFalse(t *testing.T) {
	// Check that the defaultPruneOption does not override the resource level Prune=false annotation
	for _, defaultPruneOption := range []*string{nil, new("true"), new("false")} {
		syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
		pod := testingutils.NewPod()

		pod.SetAnnotations(map[string]string{synccommon.AnnotationSyncOptions: "Prune=false"})

		pod.SetNamespace(testingutils.FakeArgoCDNamespace)
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{pod},
			Target: []*unstructured.Unstructured{nil},
		})
		t.Run(fmt.Sprintf("Check resource level override defaultPruneOption=%v", defaultPruneOption), func(t *testing.T) {
			syncCtx.defaultPruneOption = defaultPruneOption
			syncCtx.Sync(context.Background())
			phase, _, resources := syncCtx.GetState()

			assert.Equal(t, synccommon.OperationSucceeded, phase)
			assert.Len(t, resources, 1)
			assert.Equal(t, synccommon.ResultCodePruneSkipped, resources[0].Status)
			assert.Equal(t, "ignored (no prune)", resources[0].Message)
		})
	}
}

func TestPruneConfirmResourceLevel(t *testing.T) {
	// Check that the resource level Prune=confirm annotation overrides the defaultPruneOption
	for _, defaultPruneOption := range []*string{nil, new("true"), new("false"), new("confirm")} {
		syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
		pod := testingutils.NewPod()
		pod.SetAnnotations(map[string]string{synccommon.AnnotationSyncOptions: "Prune=confirm"})
		pod.SetNamespace(testingutils.FakeArgoCDNamespace)
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{pod},
			Target: []*unstructured.Unstructured{nil},
		})

		t.Run(fmt.Sprintf("Check resource level override defaultPruneOption=%v", defaultPruneOption), func(t *testing.T) {
			syncCtx.defaultPruneOption = defaultPruneOption

			syncCtx.Sync(context.Background())
			phase, msg, resources := syncCtx.GetState()

			assert.Equal(t, synccommon.OperationRunning, phase)
			assert.Empty(t, resources)
			assert.Equal(t, "waiting for pruning confirmation of /Pod/my-pod", msg)

			syncCtx.pruneConfirmed = true
			syncCtx.Sync(context.Background())

			phase, _, resources = syncCtx.GetState()
			assert.Equal(t, synccommon.OperationSucceeded, phase)
			assert.Len(t, resources, 1)
			assert.Equal(t, synccommon.ResultCodePruned, resources[0].Status)
			assert.Equal(t, "pruned", resources[0].Message)
		})
	}
}

func TestPruneConfirmAppLevel(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
	pod := testingutils.NewPod()
	syncCtx.defaultPruneOption = new("confirm")
	pod.SetNamespace(testingutils.FakeArgoCDNamespace)
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{pod},
		Target: []*unstructured.Unstructured{nil},
	})

	syncCtx.Sync(context.Background())
	phase, msg, resources := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Empty(t, resources)
	assert.Equal(t, "waiting for pruning confirmation of /Pod/my-pod", msg)

	syncCtx.pruneConfirmed = true
	syncCtx.Sync(context.Background())

	phase, _, resources = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Len(t, resources, 1)
	assert.Equal(t, synccommon.ResultCodePruned, resources[0].Status)
	assert.Equal(t, "pruned", resources[0].Message)
}

// // make sure Validate=false means we don't validate
func TestSyncOptionValidate(t *testing.T) {
	tests := []struct {
		name          string
		annotationVal string
		want          bool
	}{
		{"Empty", "", true},
		{"True", "Validate=true", true},
		{"False", "Validate=false", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			syncCtx := newTestSyncCtx(nil)
			pod := testingutils.NewPod()
			pod.SetAnnotations(map[string]string{synccommon.AnnotationSyncOptions: tt.annotationVal})
			pod.SetNamespace(testingutils.FakeArgoCDNamespace)
			syncCtx.resources = groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{pod},
				Target: []*unstructured.Unstructured{pod},
			})

			syncCtx.Sync(context.Background())

			// kubectl, _ := syncCtx.kubectl.(*kubetest.MockKubectlCmd)
			resourceOps, _ := syncCtx.resourceOps.(*kubetest.MockResourceOps)
			assert.Equal(t, tt.want, resourceOps.GetLastValidate())
		})
	}
}

func TestSync_Replace(t *testing.T) {
	testCases := []struct {
		name        string
		target      *unstructured.Unstructured
		live        *unstructured.Unstructured
		commandUsed string
	}{
		{"NoAnnotation", testingutils.NewPod(), testingutils.NewPod(), "apply"},
		{"AnnotationIsSet", withReplaceAnnotation(testingutils.NewPod()), testingutils.NewPod(), "replace"},
		{"AnnotationIsSetOnLive", testingutils.NewPod(), withReplaceAnnotation(testingutils.NewPod()), "replace"},
		{"LiveObjectMissing", withReplaceAnnotation(testingutils.NewPod()), nil, "create"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			syncCtx := newTestSyncCtx(nil)

			tc.target.SetNamespace(testingutils.FakeArgoCDNamespace)
			if tc.live != nil {
				tc.live.SetNamespace(testingutils.FakeArgoCDNamespace)
			}
			syncCtx.resources = groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{tc.live},
				Target: []*unstructured.Unstructured{tc.target},
			})

			syncCtx.Sync(context.Background())

			// kubectl, _ := syncCtx.kubectl.(*kubetest.MockKubectlCmd)
			resourceOps, _ := syncCtx.resourceOps.(*kubetest.MockResourceOps)
			assert.Equal(t, tc.commandUsed, resourceOps.GetLastResourceCommand(kube.GetResourceKey(tc.target)))
		})
	}
}

func TestSync_HookWithReplaceAndBeforeHookCreation_AlreadyDeleted(t *testing.T) {
	// This test a race condition when Delete is called on an already deleted object
	// LiveObj is set, but then the resource is deleted asynchronously in kubernetes
	syncCtx := newTestSyncCtx(nil)

	target := withReplaceAnnotation(testingutils.NewPod())
	target.SetNamespace(testingutils.FakeArgoCDNamespace)
	target = testingutils.Annotate(target, synccommon.AnnotationKeyHookDeletePolicy, string(synccommon.HookDeletePolicyBeforeHookCreation))
	target = testingutils.Annotate(target, synccommon.AnnotationKeyHook, string(synccommon.SyncPhasePreSync))
	live := target.DeepCopy()

	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{live},
		Target: []*unstructured.Unstructured{target},
	})
	syncCtx.hooks = []*unstructured.Unstructured{live}

	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	deleted := false
	client.PrependReactor("delete", "pods", func(_ testcore.Action) (bool, runtime.Object, error) {
		deleted = true
		// simulate the race conditions where liveObj was not null, but is now deleted in k8s
		return true, nil, apierrors.NewNotFound(corev1.Resource("pods"), live.GetName())
	})
	syncCtx.dynamicIf = client

	syncCtx.Sync(context.Background())

	resourceOps, _ := syncCtx.resourceOps.(*kubetest.MockResourceOps)
	assert.Equal(t, "create", resourceOps.GetLastResourceCommand(kube.GetResourceKey(target)))
	assert.True(t, deleted)
}

func TestSync_ServerSideApply(t *testing.T) {
	testCases := []struct {
		name            string
		target          *unstructured.Unstructured
		live            *unstructured.Unstructured
		commandUsed     string
		serverSideApply bool
		manager         string
	}{
		{"NoAnnotation", testingutils.NewPod(), testingutils.NewPod(), "apply", false, "managerA"},
		{"ServerSideApplyAnnotationIsSet", withServerSideApplyAnnotation(testingutils.NewPod()), testingutils.NewPod(), "apply", true, "managerB"},
		{"DisableServerSideApplyAnnotationIsSet", withDisableServerSideApplyAnnotation(testingutils.NewPod()), testingutils.NewPod(), "apply", false, "managerB"},
		{"ServerSideApplyAndReplaceAnnotationsAreSet", withReplaceAndServerSideApplyAnnotations(testingutils.NewPod()), testingutils.NewPod(), "replace", false, ""},
		{"ServerSideApplyAndReplaceAnnotationsAreSetNamespace", withReplaceAndServerSideApplyAnnotations(testingutils.NewNamespace()), testingutils.NewNamespace(), "update", false, ""},
		{"LiveObjectMissing", withReplaceAnnotation(testingutils.NewPod()), nil, "create", false, ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			syncCtx := newTestSyncCtx(nil)
			syncCtx.serverSideApplyManager = tc.manager

			tc.target.SetNamespace(testingutils.FakeArgoCDNamespace)
			if tc.live != nil {
				tc.live.SetNamespace(testingutils.FakeArgoCDNamespace)
			}
			syncCtx.resources = groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{tc.live},
				Target: []*unstructured.Unstructured{tc.target},
			})

			syncCtx.Sync(context.Background())

			// kubectl, _ := syncCtx.kubectl.(*kubetest.MockKubectlCmd)
			resourceOps, _ := syncCtx.resourceOps.(*kubetest.MockResourceOps)
			assert.Equal(t, tc.commandUsed, resourceOps.GetLastResourceCommand(kube.GetResourceKey(tc.target)))
			assert.Equal(t, tc.serverSideApply, resourceOps.GetLastServerSideApply())
			assert.Equal(t, tc.manager, resourceOps.GetLastServerSideApplyManager())
		})
	}
}

func TestSyncContext_ServerSideApplyWithDryRun(t *testing.T) {
	tests := []struct {
		name        string
		scDryRun    bool
		dryRun      bool
		expectedSSA bool
		objToUse    func(*unstructured.Unstructured) *unstructured.Unstructured
	}{
		{"BothFlagsFalseAnnotated", false, false, true, withServerSideApplyAnnotation},
		{"scDryRunTrueAnnotated", true, false, false, withServerSideApplyAnnotation},
		{"dryRunTrueAnnotated", false, true, false, withServerSideApplyAnnotation},
		{"BothFlagsTrueAnnotated", true, true, false, withServerSideApplyAnnotation},
		{"AnnotatedDisabledSSA", false, false, false, withDisableServerSideApplyAnnotation},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc := newTestSyncCtx(nil)
			sc.dryRun = tc.scDryRun
			targetObj := tc.objToUse(testingutils.NewPod())

			// Execute the shouldUseServerSideApply method and assert expectations
			serverSideApply := sc.shouldUseServerSideApply(targetObj, tc.dryRun)
			assert.Equal(t, tc.expectedSSA, serverSideApply)
		})
	}
}

func TestSync_Force(t *testing.T) {
	testCases := []struct {
		name        string
		target      *unstructured.Unstructured
		live        *unstructured.Unstructured
		commandUsed string
		force       bool
	}{
		{"NoAnnotation", testingutils.NewPod(), testingutils.NewPod(), "apply", false},
		{"ForceApplyAnnotationIsSet", withForceAnnotation(testingutils.NewPod()), testingutils.NewPod(), "apply", true},
		{"ForceReplaceAnnotationIsSet", withForceAndReplaceAnnotations(testingutils.NewPod()), testingutils.NewPod(), "replace", true},
		{"ForceReplaceAnnotationIsSetOnLive", testingutils.NewPod(), withForceAndReplaceAnnotations(testingutils.NewPod()), "replace", true},
		{"LiveObjectMissing", withReplaceAnnotation(testingutils.NewPod()), nil, "create", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			syncCtx := newTestSyncCtx(nil)

			tc.target.SetNamespace(testingutils.FakeArgoCDNamespace)
			if tc.live != nil {
				tc.live.SetNamespace(testingutils.FakeArgoCDNamespace)
			}
			syncCtx.resources = groupResources(ReconciliationResult{
				Live:   []*unstructured.Unstructured{tc.live},
				Target: []*unstructured.Unstructured{tc.target},
			})

			syncCtx.Sync(context.Background())

			resourceOps, _ := syncCtx.resourceOps.(*kubetest.MockResourceOps)
			assert.Equal(t, tc.commandUsed, resourceOps.GetLastResourceCommand(kube.GetResourceKey(tc.target)))
			assert.Equal(t, tc.force, resourceOps.GetLastForce())
		})
	}
}

func TestSelectiveSyncOnly(t *testing.T) {
	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	syncCtx := newTestSyncCtx(nil, WithResourcesFilter(func(key kube.ResourceKey, _ *unstructured.Unstructured, _ *unstructured.Unstructured) bool {
		return key.Kind == pod1.GetKind() && key.Name == pod1.GetName()
	}))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod1},
	})
	tasks, successful := syncCtx.getSyncTasks(context.Background())

	assert.True(t, successful)
	assert.Len(t, tasks, 1)
	assert.Equal(t, "pod-1", tasks[0].name())
}

func TestUnnamedHooksGetUniqueNames(t *testing.T) {
	t.Run("Truncated revision", func(t *testing.T) {
		syncCtx := newTestSyncCtx(nil)

		pod := testingutils.NewPod()
		pod.SetName("")
		pod.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "PreSync,PostSync"})
		syncCtx.hooks = []*unstructured.Unstructured{pod}

		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 2)
		assert.Contains(t, tasks[0].name(), "foobarb-presync-")
		assert.Contains(t, tasks[1].name(), "foobarb-postsync-")
		assert.Empty(t, pod.GetName())
	})

	t.Run("Short revision", func(t *testing.T) {
		syncCtx := newTestSyncCtx(nil)
		pod := testingutils.NewPod()
		pod.SetName("")
		pod.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "PreSync,PostSync"})
		syncCtx.hooks = []*unstructured.Unstructured{pod}
		syncCtx.revision = "foobar"
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 2)
		assert.Contains(t, tasks[0].name(), "foobar-presync-")
		assert.Contains(t, tasks[1].name(), "foobar-postsync-")
		assert.Empty(t, pod.GetName())
	})
}

func TestManagedResourceAreNotNamed(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)
	pod := testingutils.NewPod()
	pod.SetName("")

	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod},
	})

	tasks, successful := syncCtx.getSyncTasks(context.Background())

	assert.True(t, successful)
	assert.Len(t, tasks, 1)
	assert.Empty(t, tasks[0].name())
	assert.Empty(t, pod.GetName())
}

func TestDeDupingTasks(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
	pod := testingutils.NewPod()
	pod.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "Sync"})
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod},
	})
	syncCtx.hooks = []*unstructured.Unstructured{pod}

	tasks, successful := syncCtx.getSyncTasks(context.Background())

	assert.True(t, successful)
	assert.Len(t, tasks, 1)
}

func TestObjectsGetANamespace(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)
	pod := testingutils.NewPod()
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod},
	})

	tasks, successful := syncCtx.getSyncTasks(context.Background())

	assert.True(t, successful)
	assert.Len(t, tasks, 1)
	assert.Equal(t, testingutils.FakeArgoCDNamespace, tasks[0].namespace())
	assert.Empty(t, pod.GetNamespace())
}

func TestNamespaceAutoCreation(t *testing.T) {
	pod := testingutils.NewPod()
	namespace := testingutils.NewNamespace()
	syncCtx := newTestSyncCtx(nil)
	syncCtx.namespace = testingutils.FakeArgoCDNamespace
	syncCtx.syncNamespace = func(_, _ *unstructured.Unstructured) (bool, error) {
		return true, nil
	}
	namespace.SetName(testingutils.FakeArgoCDNamespace)

	task, err := createNamespaceTask(syncCtx.namespace)
	require.NoError(t, err, "Failed creating test data: namespace task")

	// Namespace auto creation pre-sync task should not be there
	// since there is namespace resource in syncCtx.resources
	t.Run("no pre-sync task if resource is managed", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{namespace},
		})
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 1)
		assert.NotContains(t, tasks, task)
	})

	// Namespace auto creation pre-sync task should be there when it is not managed
	t.Run("pre-sync task when resource is not managed", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{pod},
		})
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 2)
		assert.Contains(t, tasks, task)
	})

	// Namespace auto creation pre-sync task should be there after sync
	t.Run("pre-sync task when resource is not managed with existing sync", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{pod},
		})

		res := synccommon.ResourceSyncResult{
			ResourceKey: kube.GetResourceKey(task.obj()),
			Version:     task.version(),
			Status:      task.syncStatus,
			Message:     task.message,
			HookType:    task.hookType(),
			HookPhase:   task.operationState,
			SyncPhase:   task.phase,
		}
		syncCtx.syncRes = map[string]synccommon.ResourceSyncResult{}
		syncCtx.syncRes[task.resultKey()] = res

		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 2)
		assert.Contains(t, tasks, task)
	})

	// Namespace auto creation pre-sync task not should be there
	// since there is no namespace modifier present
	t.Run("no pre-sync task created if no modifier", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{pod},
		})

		syncCtx.syncNamespace = nil

		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 1)
		assert.NotContains(t, tasks, task)
	})
}

func TestNamespaceAutoCreationForNonExistingNs(t *testing.T) {
	getResourceFunc := func(_ context.Context, _ *rest.Config, _ schema.GroupVersionKind, _ string, _ string) (*unstructured.Unstructured, error) {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, testingutils.FakeArgoCDNamespace)
	}

	pod := testingutils.NewPod()
	namespace := testingutils.NewNamespace()
	syncCtx := newTestSyncCtx(&getResourceFunc)
	syncCtx.namespace = testingutils.FakeArgoCDNamespace
	namespace.SetName(testingutils.FakeArgoCDNamespace)

	t.Run("pre-sync task should exist and namespace creator should be called", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{pod},
		})
		creatorCalled := false
		syncCtx.syncNamespace = func(_, _ *unstructured.Unstructured) (bool, error) {
			creatorCalled = true
			return true, nil
		}
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, creatorCalled)
		assert.True(t, successful)
		assert.Len(t, tasks, 2)
	})

	t.Run("pre-sync task should be not created and namespace creator should be called", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{pod},
		})
		creatorCalled := false
		syncCtx.syncNamespace = func(_, _ *unstructured.Unstructured) (bool, error) {
			creatorCalled = true
			return false, nil
		}
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, creatorCalled)
		assert.True(t, successful)
		assert.Len(t, tasks, 1)
	})

	t.Run("pre-sync task error should be created if namespace creator has an error", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil},
			Target: []*unstructured.Unstructured{pod},
		})
		creatorCalled := false
		syncCtx.syncNamespace = func(_, _ *unstructured.Unstructured) (bool, error) {
			creatorCalled = true
			return false, errors.New("some error")
		}
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, creatorCalled)
		assert.True(t, successful)
		assert.Len(t, tasks, 2)
		assert.Equal(t, &syncTask{
			phase:          synccommon.SyncPhasePreSync,
			liveObj:        nil,
			targetObj:      tasks[0].targetObj,
			skipDryRun:     false,
			syncStatus:     synccommon.ResultCodeSyncFailed,
			operationState: synccommon.OperationError,
			message:        "namespaceModifier error: some error",
			waveOverride:   nil,
		}, tasks[0])
	})
}

func TestSync_SuccessfulSyncWithSyncFailHook(t *testing.T) {
	hook := newHook("hook-1", synccommon.HookTypeSync, synccommon.HookDeletePolicyBeforeHookCreation)
	pod := testingutils.NewPod()
	syncFailHook := newHook("sync-fail-hook", synccommon.HookTypeSyncFail, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			pod.GetName():  health.HealthStatusHealthy,
			hook.GetName(): health.HealthStatusHealthy,
		})))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook, syncFailHook}
	syncCtx.dynamicIf = fake.NewSimpleDynamicClient(runtime.NewScheme())

	// First sync does dry-run and starts hooks
	syncCtx.Sync(context.Background())
	phase, message, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for completion of hook /Pod/hook-1 and 1 more resources", message)
	assert.Len(t, resources, 2)

	// Update the live resources for the next sync
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{pod, hook},
		Target: []*unstructured.Unstructured{pod, nil},
	})

	// Second sync completes hooks
	syncCtx.Sync(context.Background())
	phase, message, resources = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Equal(t, "successfully synced (no more tasks)", message)
	assert.Len(t, resources, 2)
}

func TestSync_FailedSyncWithSyncFailHook_HookFailed(t *testing.T) {
	hook := newHook("hook-1", synccommon.HookTypeSync, synccommon.HookDeletePolicyBeforeHookCreation)
	pod := testingutils.NewPod()
	syncFailHook := newHook("sync-fail-hook", synccommon.HookTypeSyncFail, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			pod.GetName():          health.HealthStatusHealthy,
			hook.GetName():         health.HealthStatusDegraded, // Hook failure
			syncFailHook.GetName(): health.HealthStatusHealthy,
		})))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook, syncFailHook}
	syncCtx.dynamicIf = fake.NewSimpleDynamicClient(runtime.NewScheme())

	// First sync does dry-run and starts hooks
	syncCtx.Sync(context.Background())
	phase, message, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for completion of hook /Pod/hook-1 and 1 more resources", message)
	assert.Len(t, resources, 2)

	// Update the live resources for the next sync
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{pod, hook},
		Target: []*unstructured.Unstructured{pod, nil},
	})

	// Second sync fails the sync and starts the SyncFail hooks
	syncCtx.Sync(context.Background())
	phase, message, resources = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for completion of hook /Pod/sync-fail-hook", message)
	assert.Len(t, resources, 3)

	// Update the live resources for the next sync
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{pod, hook, syncFailHook},
		Target: []*unstructured.Unstructured{pod, nil, nil},
	})

	// Third sync completes the SyncFail hooks
	syncCtx.Sync(context.Background())
	phase, message, resources = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Equal(t, "one or more synchronization tasks completed unsuccessfully", message)
	assert.Len(t, resources, 3)
}

func TestBeforeHookCreation(t *testing.T) {
	finalizerRemoved := false
	syncCtx := newTestSyncCtx(nil)
	hookObj := testingutils.Annotate(testingutils.Annotate(testingutils.NewPod(), synccommon.AnnotationKeyHook, "Sync"), synccommon.AnnotationKeyHookDeletePolicy, "BeforeHookCreation")
	hookObj.SetFinalizers([]string{hook.HookFinalizer})
	hookObj.SetNamespace(testingutils.FakeArgoCDNamespace)
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{hookObj},
		Target: []*unstructured.Unstructured{nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hookObj}
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), hookObj)
	client.PrependReactor("update", "pods", func(_ testcore.Action) (bool, runtime.Object, error) {
		finalizerRemoved = true
		return false, nil, nil
	})
	syncCtx.dynamicIf = client

	// First sync will delete the existing hook
	syncCtx.Sync(context.Background())
	phase, _, _ := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.True(t, finalizerRemoved)

	// Second sync will create the hook
	syncCtx.Sync(context.Background())
	phase, message, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Len(t, resources, 1)
	assert.Equal(t, synccommon.OperationRunning, resources[0].HookPhase)
	assert.Equal(t, "waiting for completion of hook /Pod/my-pod", message)
}

func TestSync_ExistingHooksWithFinalizer(t *testing.T) {
	hook1 := newHook("existing-hook-1", synccommon.HookTypePreSync, synccommon.HookDeletePolicyBeforeHookCreation)
	hook2 := newHook("existing-hook-2", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookFailed)
	hook3 := newHook("existing-hook-3", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil)
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1, hook2, hook3)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// because of HookDeletePolicyBeforeHookCreation
		deletedCount++
		return false, nil, nil
	})
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{hook1, hook2, hook3},
		Target: []*unstructured.Unstructured{nil, nil, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1, hook2, hook3}

	syncCtx.Sync(context.Background())
	phase, message, _ := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for deletion of hook /Pod/existing-hook-1", message)
	assert.Equal(t, 3, updatedCount)
	assert.Equal(t, 1, deletedCount)

	_, err := syncCtx.getResource(context.Background(), &syncTask{liveObj: hook1})
	require.Error(t, err, "Expected resource to be deleted")
	assert.True(t, apierrors.IsNotFound(err))
}

func TestSync_FailedSyncWithSyncFailHook_ApplyFailed(t *testing.T) {
	// Tests that other SyncFail Hooks run even if one of them fail.
	pod := testingutils.NewPod()
	pod.SetNamespace(testingutils.FakeArgoCDNamespace)
	successfulSyncFailHook := newHook("successful-sync-fail-hook", synccommon.HookTypeSyncFail, synccommon.HookDeletePolicyBeforeHookCreation)
	failedSyncFailHook := newHook("failed-sync-fail-hook", synccommon.HookTypeSyncFail, synccommon.HookDeletePolicyBeforeHookCreation)

	syncCtx := newTestSyncCtx(nil, WithHealthOverride(resourceNameHealthOverride{
		successfulSyncFailHook.GetName(): health.HealthStatusHealthy,
	}))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod},
	})
	syncCtx.hooks = []*unstructured.Unstructured{successfulSyncFailHook, failedSyncFailHook}
	syncCtx.dynamicIf = fake.NewSimpleDynamicClient(runtime.NewScheme())

	mockResourceOps := kubetest.MockResourceOps{
		Commands: map[string]kubetest.KubectlOutput{
			// Fail operation
			pod.GetName(): {Err: errors.New("fake pod failure")},
			// Fail a single SyncFail hook
			failedSyncFailHook.GetName(): {Err: errors.New("fake hook failure")},
		},
	}
	syncCtx.resourceOps = &mockResourceOps

	// First sync triggers the SyncFail hooks on failure
	syncCtx.Sync(context.Background())
	phase, message, resources := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for completion of hook /Pod/failed-sync-fail-hook and 1 more hooks", message)
	assert.Len(t, resources, 3)
	podResult := getResourceResult(resources, kube.GetResourceKey(pod))
	require.NotNil(t, podResult, "%s not found", kube.GetResourceKey(pod))
	assert.Equal(t, synccommon.OperationFailed, podResult.HookPhase)
	assert.Equal(t, synccommon.ResultCodeSyncFailed, podResult.Status)

	failedSyncFailHookResult := getResourceResult(resources, kube.GetResourceKey(failedSyncFailHook))
	require.NotNil(t, failedSyncFailHookResult, "%s not found", kube.GetResourceKey(failedSyncFailHook))
	assert.Equal(t, synccommon.OperationFailed, failedSyncFailHookResult.HookPhase)
	assert.Equal(t, synccommon.ResultCodeSyncFailed, failedSyncFailHookResult.Status)

	successfulSyncFailHookResult := getResourceResult(resources, kube.GetResourceKey(successfulSyncFailHook))
	require.NotNil(t, successfulSyncFailHookResult, "%s not found", kube.GetResourceKey(successfulSyncFailHook))
	assert.Equal(t, synccommon.OperationRunning, successfulSyncFailHookResult.HookPhase)
	assert.Equal(t, synccommon.ResultCodeSynced, successfulSyncFailHookResult.Status)

	// Update the live state for the next run
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, successfulSyncFailHook},
		Target: []*unstructured.Unstructured{pod, nil},
	})

	// Second sync completes when the SyncFail hooks are done
	syncCtx.Sync(context.Background())
	phase, message, resources = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Equal(t, "one or more synchronization tasks completed unsuccessfully, reason: fake pod failure\none or more SyncFail hooks failed, reason: fake hook failure", message)
	assert.Len(t, resources, 3)

	successfulSyncFailHookResult = getResourceResult(resources, kube.GetResourceKey(successfulSyncFailHook))
	require.NotNil(t, successfulSyncFailHookResult, "%s not found", kube.GetResourceKey(successfulSyncFailHook))
	assert.Equal(t, synccommon.OperationSucceeded, successfulSyncFailHookResult.HookPhase)
	assert.Equal(t, synccommon.ResultCodeSynced, successfulSyncFailHookResult.Status)
}

func TestSync_HooksNotDeletedIfPhaseNotCompleted(t *testing.T) {
	hook1 := newHook("hook-1", synccommon.HookTypePreSync, synccommon.HookDeletePolicyBeforeHookCreation)
	hook2 := newHook("hook-2", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookFailed)
	hook3 := newHook("hook-3", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			hook1.GetName(): health.HealthStatusProgressing, // At least one is running
			hook2.GetName(): health.HealthStatusHealthy,
			hook3.GetName(): health.HealthStatusHealthy,
		})),
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       0,
		}, {
			ResourceKey: kube.GetResourceKey(hook2),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       1,
		}, {
			ResourceKey: kube.GetResourceKey(hook3),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       2,
		}},
			metav1.Now(),
		))
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1, hook2, hook3)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{hook1, hook2, hook3},
		Target: []*unstructured.Unstructured{nil, nil, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1, hook2, hook3}

	syncCtx.Sync(context.Background())
	phase, message, _ := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for completion of hook /Pod/hook-1", message)
	assert.Equal(t, 0, updatedCount)
	assert.Equal(t, 0, deletedCount)
}

// A PreSync hook Job that was created suspended, as Kueue does, and then resumed keeps a
// Suspended condition with status False while its pod runs. The sync must wait for it.
func TestSync_ResumedJobHookNotCompleted(t *testing.T) {
	job := testingutils.Unstructured(`
apiVersion: batch/v1
kind: Job
metadata:
  name: db-migrate
  namespace: ` + testingutils.FakeArgoCDNamespace + `
  annotations:
    argocd.argoproj.io/hook: PreSync
    argocd.argoproj.io/hook-delete-policy: HookSucceeded
spec:
  suspend: false
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: migrate
        image: alpine
status:
  active: 1
  conditions:
  - type: Suspended
    status: "False"
    reason: JobResumed
    message: Job resumed
`)
	job.SetFinalizers([]string{hook.HookFinalizer})

	pod := testingutils.NewPod()
	pod.SetNamespace(testingutils.FakeArgoCDNamespace)

	syncCtx := newTestSyncCtx(nil,
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(job),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       1,
		}}, metav1.Now()))
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), job)
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})
	syncCtx.dynamicIf = fakeDynamicClient
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{job, nil},
		Target: []*unstructured.Unstructured{nil, pod},
	})
	syncCtx.hooks = []*unstructured.Unstructured{job}

	syncCtx.Sync(context.Background())
	phase, message, resources := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for completion of hook batch/Job/db-migrate", message)
	hookResult := getResourceResult(resources, kube.GetResourceKey(job))
	require.NotNil(t, hookResult)
	assert.Equal(t, synccommon.OperationRunning, hookResult.HookPhase)
	// The Sync phase must not start, and the running Job must not be deleted.
	assert.Nil(t, getResourceResult(resources, kube.GetResourceKey(pod)))
	assert.Equal(t, 0, deletedCount)
}

func TestSync_HooksDeletedAfterSyncSucceeded(t *testing.T) {
	hook1 := newHook("hook-1", synccommon.HookTypePreSync, synccommon.HookDeletePolicyBeforeHookCreation)
	hook2 := newHook("hook-2", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookFailed)
	hook3 := newHook("hook-3", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			hook1.GetName(): health.HealthStatusHealthy,
			hook2.GetName(): health.HealthStatusHealthy,
			hook3.GetName(): health.HealthStatusHealthy,
		})),
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       0,
		}, {
			ResourceKey: kube.GetResourceKey(hook2),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       1,
		}, {
			ResourceKey: kube.GetResourceKey(hook3),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       2,
		}},
			metav1.Now(),
		))
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1, hook2, hook3)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{hook1, hook2, hook3},
		Target: []*unstructured.Unstructured{nil, nil, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1, hook2, hook3}

	syncCtx.Sync(context.Background())
	phase, message, _ := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Equal(t, "successfully synced (no more tasks)", message)
	assert.Equal(t, 3, updatedCount)
	assert.Equal(t, 1, deletedCount)

	_, err := syncCtx.getResource(context.Background(), &syncTask{liveObj: hook3})
	require.Error(t, err, "Expected resource to be deleted")
	assert.True(t, apierrors.IsNotFound(err))
}

func TestSync_HookFinalizerRemovedWhenLiveObjMissingFromCache(t *testing.T) {
	// A completed hook with the HookSucceeded delete policy still exists in the cluster,
	// but its live object is temporarily missing from the reconciliation cache.
	// The finalizer must still be removed and the delete policy applied, instead of
	// silently reporting success and leaking the hook finalizer.
	hook1 := newHook("hook-1", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil,
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationSucceeded,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       0,
		}},
			metav1.Now(),
		))
	// the hook still exists in the cluster, with the hook finalizer
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})
	// the live object is missing from the reconciliation cache
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{hook1},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1}

	syncCtx.Sync(context.Background())
	phase, message, _ := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Equal(t, "successfully synced (no more tasks)", message)
	assert.Equal(t, 1, updatedCount, "expected the hook finalizer to be removed despite the cache miss")
	assert.Equal(t, 1, deletedCount, "expected the HookSucceeded delete policy to be applied despite the cache miss")

	_, err := syncCtx.getResource(context.Background(), &syncTask{liveObj: hook1})
	require.Error(t, err, "Expected resource to be deleted")
	assert.True(t, apierrors.IsNotFound(err))
}

func TestSync_HookFinalizerRemovalNoopWhenHookIsGone(t *testing.T) {
	// A completed hook is missing from the reconciliation cache AND genuinely deleted
	// from the cluster: the sync must still succeed without erroring.
	hook1 := newHook("hook-1", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil,
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationSucceeded,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       0,
		}},
			metav1.Now(),
		))
	// the hook does NOT exist in the cluster
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme())
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{hook1},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1}

	syncCtx.Sync(context.Background())
	phase, message, _ := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Equal(t, "successfully synced (no more tasks)", message)
	assert.Equal(t, 0, updatedCount)
	assert.Equal(t, 0, deletedCount)
}

func TestSync_HooksDeletedAfterSyncFailed(t *testing.T) {
	hook1 := newHook("hook-1", synccommon.HookTypePreSync, synccommon.HookDeletePolicyBeforeHookCreation)
	hook2 := newHook("hook-2", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookFailed)
	hook3 := newHook("hook-3", synccommon.HookTypePreSync, synccommon.HookDeletePolicyHookSucceeded)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			hook1.GetName(): health.HealthStatusDegraded, // At least one has failed
			hook2.GetName(): health.HealthStatusHealthy,
			hook3.GetName(): health.HealthStatusHealthy,
		})),
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       0,
		}, {
			ResourceKey: kube.GetResourceKey(hook2),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       1,
		}, {
			ResourceKey: kube.GetResourceKey(hook3),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhasePreSync,
			Order:       2,
		}},
			metav1.Now(),
		))
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1, hook2, hook3)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})

	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{hook1, hook2, hook3},
		Target: []*unstructured.Unstructured{nil, nil, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1, hook2, hook3}

	syncCtx.Sync(context.Background())
	phase, message, _ := syncCtx.GetState()

	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Equal(t, "one or more synchronization tasks completed unsuccessfully", message)
	assert.Equal(t, 3, updatedCount)
	assert.Equal(t, 1, deletedCount)

	_, err := syncCtx.getResource(context.Background(), &syncTask{liveObj: hook2})
	require.Error(t, err, "Expected resource to be deleted")
	assert.True(t, apierrors.IsNotFound(err))
}

func Test_syncContext_liveObj(t *testing.T) {
	type fields struct {
		compareResult ReconciliationResult
	}
	type args struct {
		obj *unstructured.Unstructured
	}
	obj := testingutils.NewPod()
	obj.SetNamespace("my-ns")

	found := testingutils.NewPod()
	foundNoNamespace := testingutils.NewPod()
	foundNoNamespace.SetNamespace("")

	tests := []struct {
		name   string
		fields fields
		args   args
		want   *unstructured.Unstructured
	}{
		{"None", fields{compareResult: ReconciliationResult{}}, args{obj: &unstructured.Unstructured{}}, nil},
		{"Found", fields{compareResult: ReconciliationResult{Target: []*unstructured.Unstructured{nil}, Live: []*unstructured.Unstructured{found}}}, args{obj: obj}, found},
		{"EmptyNamespace", fields{compareResult: ReconciliationResult{Target: []*unstructured.Unstructured{nil}, Live: []*unstructured.Unstructured{foundNoNamespace}}}, args{obj: obj}, found},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := &syncContext{
				resources: groupResources(tt.fields.compareResult),
				hooks:     tt.fields.compareResult.Hooks,
			}
			got := sc.liveObj(tt.args.obj)
			assert.Truef(t, reflect.DeepEqual(got, tt.want), "syncContext.liveObj() = %v, want %v", got, tt.want)
		})
	}
}

func Test_syncContext_hasCRDOfGroupKind(t *testing.T) {
	// target
	assert.False(t, (&syncContext{resources: groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{testingutils.NewCRD()},
	})}).hasCRDOfGroupKind("", ""))
	assert.True(t, (&syncContext{resources: groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{testingutils.NewCRD()},
	})}).hasCRDOfGroupKind("test.io", "TestCrd"))

	// hook
	assert.False(t, (&syncContext{hooks: []*unstructured.Unstructured{testingutils.NewCRD()}}).hasCRDOfGroupKind("", ""))
	assert.True(t, (&syncContext{hooks: []*unstructured.Unstructured{testingutils.NewCRD()}}).hasCRDOfGroupKind("test.io", "TestCrd"))
}

func Test_setRunningPhase(t *testing.T) {
	newPodTask := func(name string) *syncTask {
		pod := testingutils.NewPod()
		pod.SetName(name)
		return &syncTask{targetObj: pod}
	}
	newHookTask := func(name string, hookType synccommon.HookType) *syncTask {
		return &syncTask{targetObj: newHook(name, hookType, synccommon.HookDeletePolicyBeforeHookCreation)}
	}

	tests := []struct {
		name              string
		tasks             syncTasks
		isPendingDeletion bool
		expectedMessage   string
	}{
		{
			name:              "empty tasks",
			tasks:             syncTasks{},
			isPendingDeletion: false,
			expectedMessage:   "",
		},
		{
			name:              "single resource - healthy state",
			tasks:             syncTasks{newPodTask("my-pod")},
			isPendingDeletion: false,
			expectedMessage:   "waiting for healthy state of /Pod/my-pod",
		},
		{
			name:              "multiple resources - healthy state",
			tasks:             syncTasks{newPodTask("pod-1"), newPodTask("pod-2"), newPodTask("pod-3")},
			isPendingDeletion: false,
			expectedMessage:   "waiting for healthy state of /Pod/pod-1 and 2 more resources",
		},
		{
			name:              "single hook - completion",
			tasks:             syncTasks{newHookTask("hook-1", synccommon.HookTypeSync)},
			isPendingDeletion: false,
			expectedMessage:   "waiting for completion of hook /Pod/hook-1",
		},
		{
			name:              "multiple hooks - completion",
			tasks:             syncTasks{newHookTask("hook-1", synccommon.HookTypeSync), newHookTask("hook-2", synccommon.HookTypeSync)},
			isPendingDeletion: false,
			expectedMessage:   "waiting for completion of hook /Pod/hook-1 and 1 more hooks",
		},
		{
			name:              "hooks and resources - prioritizes hooks",
			tasks:             syncTasks{newPodTask("pod-1"), newHookTask("hook-1", synccommon.HookTypeSync), newPodTask("pod-2")},
			isPendingDeletion: false,
			expectedMessage:   "waiting for completion of hook /Pod/hook-1 and 2 more resources",
		},
		{
			name:              "single resource - pending deletion",
			tasks:             syncTasks{newPodTask("my-pod")},
			isPendingDeletion: true,
			expectedMessage:   "waiting for deletion of /Pod/my-pod",
		},
		{
			name:              "multiple resources - pending deletion",
			tasks:             syncTasks{newPodTask("pod-1"), newPodTask("pod-2"), newPodTask("pod-3")},
			isPendingDeletion: true,
			expectedMessage:   "waiting for deletion of /Pod/pod-1 and 2 more resources",
		},
		{
			name:              "single hook - pending deletion",
			tasks:             syncTasks{newHookTask("hook-1", synccommon.HookTypeSync)},
			isPendingDeletion: true,
			expectedMessage:   "waiting for deletion of hook /Pod/hook-1",
		},
		{
			name:              "multiple hooks - pending deletion",
			tasks:             syncTasks{newHookTask("hook-1", synccommon.HookTypeSync), newHookTask("hook-2", synccommon.HookTypeSync)},
			isPendingDeletion: true,
			expectedMessage:   "waiting for deletion of hook /Pod/hook-1 and 1 more hooks",
		},
		{
			name:              "hooks and resources - pending deletion prioritizes hooks",
			tasks:             syncTasks{newPodTask("pod-1"), newHookTask("hook-1", synccommon.HookTypeSync), newPodTask("pod-2")},
			isPendingDeletion: true,
			expectedMessage:   "waiting for deletion of hook /Pod/hook-1 and 2 more resources",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sc syncContext
			sc.log = textlogger.NewLogger(textlogger.NewConfig()).WithValues("application", "fake-app")

			sc.setRunningPhase(tt.tasks, tt.isPendingDeletion)

			assert.Equal(t, synccommon.OperationRunning, sc.phase)
			assert.Equal(t, tt.expectedMessage, sc.message)
		})
	}
}

func TestSync_SyncWaveHook(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, false, false, false))
	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "-1"})
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	pod3 := testingutils.NewPod()
	pod3.SetName("pod-3")
	pod3.SetAnnotations(map[string]string{synccommon.AnnotationKeyHook: "PostSync"})

	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, nil},
		Target: []*unstructured.Unstructured{pod1, pod2},
	})
	syncCtx.hooks = []*unstructured.Unstructured{pod3}

	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme())
	syncCtx.dynamicIf = fakeDynamicClient

	called := false
	syncCtx.syncWaveHook = func(phase synccommon.SyncPhase, wave int, final bool) error {
		called = true
		assert.Equal(t, synccommon.SyncPhaseSync, string(phase))
		assert.Equal(t, -1, wave)
		assert.False(t, final)
		return nil
	}
	syncCtx.Sync(context.Background())
	assert.True(t, called)

	// call sync again, it should not invoke the SyncWaveHook callback since we only should be
	// doing this after an apply, and not every reconciliation
	called = false
	syncCtx.syncWaveHook = func(_ synccommon.SyncPhase, _ int, _ bool) error {
		called = true
		return nil
	}
	syncCtx.Sync(context.Background())
	assert.False(t, called)

	// complete wave -1, then call Sync again. Verify we invoke another SyncWaveHook call after applying wave 0
	_, _, results := syncCtx.GetState()
	pod1Res := results[0]
	pod1Res.HookPhase = synccommon.OperationSucceeded
	syncCtx.syncRes[resourceResultKey(pod1Res.ResourceKey, synccommon.SyncPhaseSync)] = pod1Res
	called = false
	syncCtx.syncWaveHook = func(phase synccommon.SyncPhase, wave int, final bool) error {
		called = true
		assert.Equal(t, synccommon.SyncPhaseSync, string(phase))
		assert.Equal(t, 0, wave)
		assert.False(t, final)
		return nil
	}
	syncCtx.Sync(context.Background())
	assert.True(t, called)

	// complete wave 0. after applying PostSync, we should perform callback and final should be set true
	_, _, results = syncCtx.GetState()
	pod2Res := results[1]
	pod2Res.HookPhase = synccommon.OperationSucceeded
	syncCtx.syncRes[resourceResultKey(pod2Res.ResourceKey, synccommon.SyncPhaseSync)] = pod2Res
	called = false
	syncCtx.syncWaveHook = func(phase synccommon.SyncPhase, wave int, final bool) error {
		called = true
		assert.Equal(t, synccommon.SyncPhasePostSync, string(phase))
		assert.Equal(t, 0, wave)
		assert.True(t, final)
		return nil
	}
	syncCtx.Sync(context.Background())
	assert.True(t, called)
}

func TestSync_SyncWaveHookError(t *testing.T) {
	syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, false, false, false))
	pod1 := testingutils.NewPod()
	pod1.SetNamespace(testingutils.FakeArgoCDNamespace)
	pod1.SetName("pod-1")

	syncHook := newHook("sync-hook", synccommon.HookTypeSync, synccommon.HookDeletePolicyBeforeHookCreation)
	syncFailHook := newHook("sync-fail-hook", synccommon.HookTypeSyncFail, synccommon.HookDeletePolicyBeforeHookCreation)

	syncCtx.dynamicIf = fake.NewSimpleDynamicClient(runtime.NewScheme())
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod1},
	})
	syncCtx.hooks = []*unstructured.Unstructured{syncHook, syncFailHook}

	called := false
	syncCtx.syncWaveHook = func(_ synccommon.SyncPhase, _ int, _ bool) error {
		called = true
		return errors.New("intentional error")
	}
	syncCtx.Sync(context.Background())
	assert.True(t, called)
	phase, msg, results := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationError, phase)
	assert.Equal(t, "SyncWaveHook failed: intentional error", msg)
	require.Len(t, results, 2)

	podResult := getResourceResult(results, kube.GetResourceKey(pod1))
	require.NotNil(t, podResult, "%s not found", kube.GetResourceKey(pod1))
	// Hook phase can be either Running or Succeeded due to timing, what matters is the operation failed
	assert.Contains(t, []synccommon.OperationPhase{synccommon.OperationRunning, synccommon.OperationSucceeded}, podResult.HookPhase)

	hookResult := getResourceResult(results, kube.GetResourceKey(syncHook))
	require.NotNil(t, hookResult, "%s not found", kube.GetResourceKey(syncHook))
	assert.Equal(t, "Terminated", hookResult.Message)
}

func TestPruneLast(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)
	syncCtx.pruneLast = true

	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	pod3 := testingutils.NewPod()
	pod3.SetName("pod-3")

	t.Run("syncPhaseSameWave", func(t *testing.T) {
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3},
			Target: []*unstructured.Unstructured{pod1, nil, nil},
		})
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 3)
		// last wave is the last sync wave for non-prune task + 1
		assert.Equal(t, 1, tasks.lastWave())
	})

	t.Run("syncPhaseDifferentWave", func(t *testing.T) {
		pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "2"})
		pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})
		pod3.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "7"})
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3},
			Target: []*unstructured.Unstructured{pod1, nil, nil},
		})
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 3)
		// last wave is the last sync wave for tasks + 1
		assert.Equal(t, 8, tasks.lastWave())
	})

	t.Run("pruneLastIndividualResources", func(t *testing.T) {
		syncCtx.pruneLast = false

		pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "2"})
		pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1", synccommon.AnnotationSyncOptions: synccommon.SyncOptionPruneLast})
		pod3.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "7", synccommon.AnnotationSyncOptions: synccommon.SyncOptionPruneLast})
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod2, pod3},
			Target: []*unstructured.Unstructured{pod1, nil, nil},
		})
		tasks, successful := syncCtx.getSyncTasks(context.Background())

		assert.True(t, successful)
		assert.Len(t, tasks, 3)
		// last wave is the last sync wave for tasks + 1
		assert.Equal(t, 8, tasks.lastWave())
	})
}

func diffResultList() *diff.DiffResultList {
	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod1.SetNamespace(testingutils.FakeArgoCDNamespace)
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	pod2.SetNamespace(testingutils.FakeArgoCDNamespace)
	pod3 := testingutils.NewPod()
	pod3.SetName("pod-3")
	pod3.SetNamespace(testingutils.FakeArgoCDNamespace)

	diffResultList := diff.DiffResultList{
		Modified: true,
		Diffs:    []diff.DiffResult{},
	}

	podBytes, _ := json.Marshal(pod1)
	diffResultList.Diffs = append(diffResultList.Diffs, diff.DiffResult{NormalizedLive: []byte("null"), PredictedLive: podBytes, Modified: true})

	podBytes, _ = json.Marshal(pod2)
	diffResultList.Diffs = append(diffResultList.Diffs, diff.DiffResult{NormalizedLive: podBytes, PredictedLive: []byte("null"), Modified: true})

	podBytes, _ = json.Marshal(pod3)
	diffResultList.Diffs = append(diffResultList.Diffs, diff.DiffResult{NormalizedLive: podBytes, PredictedLive: podBytes, Modified: false})

	return &diffResultList
}

func TestSyncContext_GetDeleteOptions_Default(t *testing.T) {
	sc := syncContext{}
	opts := sc.getDeleteOptions()
	assert.Equal(t, metav1.DeletePropagationForeground, *opts.PropagationPolicy)
}

func TestSyncContext_GetDeleteOptions_WithPrunePropagationPolicy(t *testing.T) {
	sc := syncContext{}

	policy := metav1.DeletePropagationBackground
	WithPrunePropagationPolicy(&policy)(&sc)

	opts := sc.getDeleteOptions()
	assert.Equal(t, metav1.DeletePropagationBackground, *opts.PropagationPolicy)
}

func Test_executeSyncFailPhase(t *testing.T) {
	sc := syncContext{}
	sc.log = textlogger.NewLogger(textlogger.NewConfig()).WithValues("application", "fake-app")

	tasks := make([]*syncTask, 0)
	tasks = append(tasks, &syncTask{message: "namespace not found"})

	sc.executeSyncFailPhase(context.Background(), nil, tasks, "one or more objects failed to apply")

	assert.Equal(t, "one or more objects failed to apply, reason: namespace not found", sc.message)
}

func Test_executeSyncFailPhase_DuplicatedMessages(t *testing.T) {
	sc := syncContext{}
	sc.log = textlogger.NewLogger(textlogger.NewConfig()).WithValues("application", "fake-app")

	tasks := make([]*syncTask, 0)
	tasks = append(tasks, &syncTask{message: "namespace not found"})
	tasks = append(tasks, &syncTask{message: "namespace not found"})

	sc.executeSyncFailPhase(context.Background(), nil, tasks, "one or more objects failed to apply")

	assert.Equal(t, "one or more objects failed to apply, reason: namespace not found", sc.message)
}

func Test_executeSyncFailPhase_NoTasks(t *testing.T) {
	sc := syncContext{}
	sc.log = textlogger.NewLogger(textlogger.NewConfig()).WithValues("application", "fake-app")

	sc.executeSyncFailPhase(context.Background(), nil, nil, "one or more objects failed to apply")

	assert.Equal(t, "one or more objects failed to apply", sc.message)
}

func Test_executeSyncFailPhase_RunningHooks(t *testing.T) {
	sc := syncContext{
		phase: synccommon.OperationRunning,
	}
	sc.log = textlogger.NewLogger(textlogger.NewConfig()).WithValues("application", "fake-app")

	tasks := make([]*syncTask, 0)
	tasks = append(tasks, &syncTask{operationState: synccommon.OperationRunning})

	sc.executeSyncFailPhase(context.Background(), tasks, nil, "one or more objects failed to apply")

	assert.Equal(t, synccommon.OperationRunning, sc.phase)
}

func Test_executeSyncFailPhase_CompletedHooks(t *testing.T) {
	sc := syncContext{
		phase: synccommon.OperationRunning,
	}
	sc.log = textlogger.NewLogger(textlogger.NewConfig()).WithValues("application", "fake-app")

	failed := make([]*syncTask, 0)
	failed = append(failed, &syncTask{message: "task in error"})

	tasks := make([]*syncTask, 0)
	tasks = append(tasks, &syncTask{operationState: synccommon.OperationSucceeded})
	tasks = append(tasks, &syncTask{operationState: synccommon.OperationFailed, syncStatus: synccommon.ResultCodeSyncFailed, message: "failed to apply"})

	sc.executeSyncFailPhase(context.Background(), tasks, failed, "one or more objects failed to apply")

	assert.Equal(t, "one or more objects failed to apply, reason: task in error\none or more SyncFail hooks failed, reason: failed to apply", sc.message)
	assert.Equal(t, synccommon.OperationFailed, sc.phase)
}

func TestWaveReorderingOfPruneTasks(t *testing.T) {
	ns := testingutils.NewNamespace()
	ns.SetName("ns")
	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	pod3 := testingutils.NewPod()
	pod3.SetName("pod-3")
	pod4 := testingutils.NewPod()
	pod4.SetName("pod-4")
	pod5 := testingutils.NewPod()
	pod5.SetName("pod-5")
	pod6 := testingutils.NewPod()
	pod6.SetName("pod-6")
	pod7 := testingutils.NewPod()
	pod7.SetName("pod-7")

	type Test struct {
		name              string
		target            []*unstructured.Unstructured
		live              []*unstructured.Unstructured
		expectedWaveOrder map[string]int
		pruneLast         bool
	}
	runTest := func(test Test) {
		t.Run(test.name, func(t *testing.T) {
			syncCtx := newTestSyncCtx(nil)
			syncCtx.pruneLast = test.pruneLast
			syncCtx.resources = groupResources(ReconciliationResult{
				Live:   test.live,
				Target: test.target,
			})
			tasks, successful := syncCtx.getSyncTasks(context.Background())

			assert.True(t, successful)
			assert.Len(t, tasks, len(test.target))

			for _, task := range tasks {
				assert.Equal(t, test.expectedWaveOrder[task.name()], task.wave())
			}
		})
	}

	// same wave
	sameWaveTests := []Test{
		{
			name:   "sameWave_noPruneTasks",
			live:   []*unstructured.Unstructured{nil, nil, nil, nil, nil},
			target: []*unstructured.Unstructured{ns, pod1, pod2, pod3, pod4},
			// no change in wave order
			expectedWaveOrder: map[string]int{ns.GetName(): 0, pod1.GetName(): 0, pod2.GetName(): 0, pod3.GetName(): 0, pod4.GetName(): 0},
		},
		{
			name:   "sameWave_allPruneTasks",
			live:   []*unstructured.Unstructured{ns, pod1, pod2, pod3, pod4},
			target: []*unstructured.Unstructured{nil, nil, nil, nil, nil},
			// no change in wave order
			expectedWaveOrder: map[string]int{ns.GetName(): 0, pod1.GetName(): 0, pod2.GetName(): 0, pod3.GetName(): 0, pod4.GetName(): 0},
		},
		{
			name:   "sameWave_mixedTasks",
			live:   []*unstructured.Unstructured{ns, pod1, nil, pod3, pod4},
			target: []*unstructured.Unstructured{ns, nil, pod2, nil, nil},
			// no change in wave order
			expectedWaveOrder: map[string]int{ns.GetName(): 0, pod1.GetName(): 0, pod2.GetName(): 0, pod3.GetName(): 0, pod4.GetName(): 0},
		},
	}

	for _, test := range sameWaveTests {
		runTest(test)
	}

	// different wave
	differentWaveTests := []Test{
		{
			name:   "differentWave_noPruneTasks",
			target: []*unstructured.Unstructured{ns, pod1, pod2, pod3, pod4},
			live:   []*unstructured.Unstructured{nil, nil, nil, nil, nil},
			// no change in wave order
			expectedWaveOrder: map[string]int{
				// new wave 		// original wave
				ns.GetName():   0, // 0
				pod1.GetName(): 1, // 1
				pod2.GetName(): 2, // 2
				pod3.GetName(): 3, // 3
				pod4.GetName(): 4, // 4
			},
		},
		{
			name:   "differentWave_allPruneTasks",
			target: []*unstructured.Unstructured{nil, nil, nil, nil, nil},
			live:   []*unstructured.Unstructured{ns, pod1, pod2, pod3, pod4},
			// change in prune wave order
			expectedWaveOrder: map[string]int{
				// new wave 		// original wave
				ns.GetName():   4, // 0
				pod1.GetName(): 3, // 1
				pod2.GetName(): 2, // 2
				pod3.GetName(): 1, // 3
				pod4.GetName(): 0, // 4
			},
		},
		{
			name:   "differentWave_mixedTasks",
			target: []*unstructured.Unstructured{ns, nil, pod2, nil, nil},
			live:   []*unstructured.Unstructured{ns, pod1, nil, pod3, pod4},
			// change in prune wave order
			expectedWaveOrder: map[string]int{
				// new wave 		// original wave
				pod1.GetName(): 4, // 1
				pod3.GetName(): 3, // 3
				pod4.GetName(): 1, // 4

				// no change since non prune tasks
				ns.GetName():   0, // 0
				pod2.GetName(): 2, // 2
			},
		},
	}

	for _, test := range differentWaveTests {
		ns.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "0"})
		pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})
		pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "2"})
		pod3.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "3"})
		pod4.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "4"})

		runTest(test)
	}

	// prune last
	pruneLastTests := []Test{
		{
			name:      "pruneLast",
			pruneLast: true,
			live:      []*unstructured.Unstructured{ns, pod1, pod2, pod3, pod4},
			target:    []*unstructured.Unstructured{ns, nil, nil, nil, nil},
			// change in prune wave order
			expectedWaveOrder: map[string]int{
				// new wave 		// original wave
				pod1.GetName(): 5, // 1
				pod2.GetName(): 5, // 2
				pod3.GetName(): 5, // 3
				pod4.GetName(): 5, // 4

				// no change since non prune tasks
				ns.GetName(): 0, // 0
			},
		},
		{
			name:      "pruneLastIndividualResources",
			pruneLast: false,
			live:      []*unstructured.Unstructured{ns, pod1, pod2, pod3, pod4},
			target:    []*unstructured.Unstructured{ns, nil, nil, nil, nil},
			// change in wave order
			expectedWaveOrder: map[string]int{
				// new wave 		// original wave
				pod1.GetName(): 4, // 1
				pod2.GetName(): 5, // 2
				pod3.GetName(): 2, // 3
				pod4.GetName(): 1, // 4

				// no change since non prune tasks
				ns.GetName(): 0, // 0
			},
		},
	}

	for _, test := range pruneLastTests {
		ns.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "0"})
		pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})
		pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "2", synccommon.AnnotationSyncOptions: synccommon.SyncOptionPruneLast})
		pod3.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "3"})
		pod4.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "4"})

		runTest(test)
	}

	// additional test
	tests := []Test{
		{
			name:   "mixedTasks",
			target: []*unstructured.Unstructured{ns, nil, pod2, nil, nil, nil, pod6, nil},
			live:   []*unstructured.Unstructured{ns, pod1, nil, pod3, pod4, pod5, pod6, pod7},
			// change in prune wave order
			expectedWaveOrder: map[string]int{
				// new wave 		// original wave
				pod1.GetName(): 5, // 1
				pod3.GetName(): 4, // 3
				pod4.GetName(): 4, // 3
				pod5.GetName(): 3, // 4
				pod7.GetName(): 1, // 5

				// no change since non prune tasks
				ns.GetName():   -1, // -1
				pod2.GetName(): 3,  // 3
				pod6.GetName(): 5,  // 5
			},
		},
	}
	for _, test := range tests {
		ns.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "-1"})
		pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})
		pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "3"})
		pod3.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "3"})
		pod4.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "3"})
		pod5.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "4"})
		pod6.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "5"})
		pod7.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "5"})

		runTest(test)
	}
}

func TestWaitForCleanUpBeforeNextWave(t *testing.T) {
	pod1 := testingutils.NewPod()
	pod1.SetName("pod-1")
	pod2 := testingutils.NewPod()
	pod2.SetName("pod-2")
	pod3 := testingutils.NewPod()
	pod3.SetName("pod-3")

	pod1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})
	pod2.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "2"})
	pod3.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "3"})

	syncCtx := newTestSyncCtx(nil)
	syncCtx.prune = true

	// prune order : pod3 -> pod2 -> pod1
	syncCtx.resources = groupResources(ReconciliationResult{
		Target: []*unstructured.Unstructured{nil, nil, nil},
		Live:   []*unstructured.Unstructured{pod1, pod2, pod3},
	})

	var phase synccommon.OperationPhase
	var msg string
	var results []synccommon.ResourceSyncResult

	// 1st sync should prune only pod3
	syncCtx.Sync(context.Background())
	phase, _, results = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Len(t, results, 1)
	assert.Equal(t, "pod-3", results[0].ResourceKey.Name)
	assert.Equal(t, synccommon.ResultCodePruned, results[0].Status)

	// simulate successful delete of pod3
	syncCtx.resources = groupResources(ReconciliationResult{
		Target: []*unstructured.Unstructured{nil, nil},
		Live:   []*unstructured.Unstructured{pod1, pod2},
	})

	// next sync should prune only pod2
	syncCtx.Sync(context.Background())
	phase, _, results = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Len(t, results, 2)
	assert.Equal(t, "pod-2", results[1].ResourceKey.Name)
	assert.Equal(t, synccommon.ResultCodePruned, results[1].Status)

	// add delete timestamp on pod2 to simulate pending delete
	pod2.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})

	// next sync should wait for deletion of pod2 from cluster,
	// it should not move to next wave and prune pod1
	syncCtx.Sync(context.Background())
	phase, msg, results = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	assert.Equal(t, "waiting for deletion of /Pod/pod-2", msg)
	assert.Len(t, results, 2)

	// simulate successful delete of pod2
	syncCtx.resources = groupResources(ReconciliationResult{
		Target: []*unstructured.Unstructured{nil},
		Live:   []*unstructured.Unstructured{pod1},
	})

	// next sync should proceed with next wave
	// i.e deletion of pod1
	syncCtx.Sync(context.Background())
	phase, _, results = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationSucceeded, phase)
	assert.Len(t, results, 3)
	assert.Equal(t, "pod-3", results[0].ResourceKey.Name)
	assert.Equal(t, "pod-2", results[1].ResourceKey.Name)
	assert.Equal(t, "pod-1", results[2].ResourceKey.Name)
	assert.Equal(t, synccommon.ResultCodePruned, results[0].Status)
	assert.Equal(t, synccommon.ResultCodePruned, results[1].Status)
	assert.Equal(t, synccommon.ResultCodePruned, results[2].Status)
}

func BenchmarkSync(b *testing.B) {
	podManifest := `{
	  "apiVersion": "v1",
	  "kind": "Pod",
	  "metadata": {
		"name": "my-pod"
	  },
	  "spec": {
		"containers": [
		${containers}
		]
	  }
	}`
	container := `{
			"image": "nginx:1.7.9",
			"name": "nginx",
			"resources": {
			  "requests": {
				"cpu": "0.2"
			  }
			}
		  }`

	maxContainers := 10
	for i := 0; i < b.N; i++ {
		b.StopTimer()

		containerCount := min(i+1, maxContainers)

		containerStr := strings.Repeat(container+",", containerCount)
		containerStr = containerStr[:len(containerStr)-1]

		manifest := strings.ReplaceAll(podManifest, "${containers}", containerStr)
		pod := testingutils.Unstructured(manifest)
		pod.SetNamespace(testingutils.FakeArgoCDNamespace)

		syncCtx := newTestSyncCtx(nil, WithOperationSettings(false, true, false, false))
		syncCtx.log = logr.Discard()
		syncCtx.resources = groupResources(ReconciliationResult{
			Live:   []*unstructured.Unstructured{nil, pod},
			Target: []*unstructured.Unstructured{testingutils.NewService(), nil},
		})

		b.StartTimer()
		syncCtx.Sync(context.Background())
	}
}

func TestNeedsClientSideApplyMigration(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)
	syncCtx.serverSideApplyManager = "argocd-controller"

	tests := []struct {
		name     string
		liveObj  *unstructured.Unstructured
		expected bool
	}{
		{
			name:     "nil object",
			liveObj:  nil,
			expected: false,
		},
		{
			name:     "object with no managed fields",
			liveObj:  testingutils.NewPod(),
			expected: false,
		},
		{
			name: "object with kubectl-client-side-apply fields",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:   "kubectl-client-side-apply",
						Operation: metav1.ManagedFieldsOperationUpdate,
						FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{}}}`)},
					},
				})
				return obj
			}(),
			expected: true,
		},
		{
			name: "object with only argocd-controller fields",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:   "argocd-controller",
						Operation: metav1.ManagedFieldsOperationApply,
						FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{}}}`)},
					},
				})
				return obj
			}(),
			expected: false,
		},
		{
			name: "object with mixed field managers",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:   "kubectl-client-side-apply",
						Operation: metav1.ManagedFieldsOperationUpdate,
						FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{}}}`)},
					},
					{
						Manager:   "argocd-controller",
						Operation: metav1.ManagedFieldsOperationApply,
						FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{}}}`)},
					},
				})
				return obj
			}(),
			expected: true,
		},
		{
			name: "CSA manager with Apply operation should not need migration",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:   "kubectl-client-side-apply",
						Operation: metav1.ManagedFieldsOperationApply,
						FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{}}}`)},
					},
				})
				return obj
			}(),
			expected: false,
		},
		{
			name: "CSA Update entry with differing apiVersion from SSA Apply entry",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:    "kubectl-client-side-apply",
						Operation:  metav1.ManagedFieldsOperationUpdate,
						APIVersion: "v1beta1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
					},
					{
						Manager:    "argocd-controller",
						Operation:  metav1.ManagedFieldsOperationApply,
						APIVersion: "v1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
					},
				})
				return obj
			}(),
			expected: false,
		},
		{
			name: "CSA Update entries with both differing and matching apiVersion",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:    "kubectl-client-side-apply",
						Operation:  metav1.ManagedFieldsOperationUpdate,
						APIVersion: "v1beta1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
					},
					{
						Manager:    "kubectl-client-side-apply",
						Operation:  metav1.ManagedFieldsOperationUpdate,
						APIVersion: "v1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
					},
					{
						Manager:    "argocd-controller",
						Operation:  metav1.ManagedFieldsOperationApply,
						APIVersion: "v1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
					},
				})
				return obj
			}(),
			expected: true,
		},
		{
			name: "CSA Update entry with no existing SSA Apply entry",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:    "kubectl-client-side-apply",
						Operation:  metav1.ManagedFieldsOperationUpdate,
						APIVersion: "v1beta1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
					},
				})
				return obj
			}(),
			expected: true,
		},
		{
			name: "CSA Update entry on subresource with existing SSA Apply entry",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:     "kubectl-client-side-apply",
						Operation:   metav1.ManagedFieldsOperationUpdate,
						APIVersion:  "v1",
						Subresource: "status",
						FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
					},
					{
						Manager:    "argocd-controller",
						Operation:  metav1.ManagedFieldsOperationApply,
						APIVersion: "v1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
					},
				})
				return obj
			}(),
			expected: false,
		},
		{
			name: "CSA Update entry on subresource with no existing SSA Apply entry",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:     "kubectl-client-side-apply",
						Operation:   metav1.ManagedFieldsOperationUpdate,
						APIVersion:  "v1",
						Subresource: "status",
						FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
					},
				})
				return obj
			}(),
			expected: false,
		},
		{
			name: "CSA Update entry on main resource alongside subresource Update entry",
			liveObj: func() *unstructured.Unstructured {
				obj := testingutils.NewPod()
				obj.SetManagedFields([]metav1.ManagedFieldsEntry{
					{
						Manager:     "kubectl-client-side-apply",
						Operation:   metav1.ManagedFieldsOperationUpdate,
						APIVersion:  "v1",
						Subresource: "status",
						FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
					},
					{
						Manager:    "kubectl-client-side-apply",
						Operation:  metav1.ManagedFieldsOperationUpdate,
						APIVersion: "v1",
						FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
					},
				})
				return obj
			}(),
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := syncCtx.needsClientSideApplyMigration(tt.liveObj, "kubectl-client-side-apply")
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestNeedsClientSideApplyMigration_ManagerList(t *testing.T) {
	syncCtx := newTestSyncCtx(nil)
	obj := testingutils.NewPod()
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{
			Manager:   "aptakube",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{}}}`)},
		},
	})

	tests := []struct {
		name     string
		managers string
		expected bool
	}{
		{name: "single matching manager", managers: "aptakube", expected: true},
		{name: "matching manager in list", managers: "kubectl-client-side-apply, aptakube", expected: true},
		{name: "list without matching manager", managers: "kubectl-client-side-apply,kubectl-edit", expected: false},
		{name: "only separators and blanks", managers: " , ", expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, syncCtx.needsClientSideApplyMigration(obj, tt.managers))
		})
	}
}

func TestPerformCSAUpgradeMigration_MultipleManagers(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	// Two client-side managers own different fields, e.g. `kubectl edit` and a desktop client.
	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{
			Manager:   "kubectl-edit",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{"f:app":{}}}}`)},
		},
		{
			Manager:   "aptakube",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`)},
		},
	})

	dynamicClient := fake.NewSimpleDynamicClient(scheme, obj)
	syncCtx := newTestSyncCtx(nil)
	syncCtx.serverSideApplyManager = "argocd-controller"
	syncCtx.dynamicIf = dynamicClient
	syncCtx.disco = &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources},
	}

	err := syncCtx.performCSAUpgradeMigration(context.Background(), obj, "kubectl-edit, aptakube")
	require.NoError(t, err)

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	updatedObj, err := dynamicClient.Resource(gvr).Namespace(obj.GetNamespace()).Get(context.TODO(), obj.GetName(), metav1.GetOptions{})
	require.NoError(t, err)

	managers := map[string]bool{}
	for _, mf := range updatedObj.GetManagedFields() {
		managers[mf.Manager] = true
	}
	assert.False(t, managers["kubectl-edit"], "kubectl-edit should have been migrated")
	assert.False(t, managers["aptakube"], "aptakube should have been migrated")
	assert.True(t, managers["argocd-controller"], "argocd-controller should own the migrated fields")
}

func TestPerformCSAUpgradeMigration_NoMigrationNeeded(t *testing.T) {
	// Create a fake dynamic client with a Pod scheme
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	// Object with only SSA manager (operation: Apply), no CSA manager (operation: Update)
	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{
			Manager:   "argocd-controller",
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:containers":{}}}`)},
		},
	})

	// Create fake dynamic client with the object
	dynamicClient := fake.NewSimpleDynamicClient(scheme, obj)

	syncCtx := newTestSyncCtx(nil)
	syncCtx.serverSideApplyManager = "argocd-controller"
	syncCtx.dynamicIf = dynamicClient
	syncCtx.disco = &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources},
	}

	// Should return nil (no error) because there's no CSA manager to migrate
	err := syncCtx.performCSAUpgradeMigration(context.Background(), obj, "kubectl-client-side-apply")
	assert.NoError(t, err)
}

func TestPerformCSAUpgradeMigration_WithCSAManager(t *testing.T) {
	// Create a fake dynamic client with a Pod scheme
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	// Create the live object with a CSA manager (operation: Update)
	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{
			Manager:   "kubectl-client-side-apply",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{"f:app":{}}}}`)},
		},
	})

	// Create fake dynamic client with the object
	dynamicClient := fake.NewSimpleDynamicClient(scheme, obj)

	syncCtx := newTestSyncCtx(nil)
	syncCtx.serverSideApplyManager = "argocd-controller"
	syncCtx.dynamicIf = dynamicClient
	syncCtx.disco = &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources},
	}

	// Perform the migration
	err := syncCtx.performCSAUpgradeMigration(context.Background(), obj, "kubectl-client-side-apply")
	assert.NoError(t, err)

	// Get the updated object from the fake client
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	updatedObj, err := dynamicClient.Resource(gvr).Namespace(obj.GetNamespace()).Get(context.TODO(), obj.GetName(), metav1.GetOptions{})
	require.NoError(t, err)

	// Verify the CSA manager (operation: Update) no longer exists
	managedFields := updatedObj.GetManagedFields()
	for _, mf := range managedFields {
		if mf.Manager == "kubectl-client-side-apply" && mf.Operation == metav1.ManagedFieldsOperationUpdate {
			t.Errorf("CSA manager 'kubectl-client-side-apply' with operation Update should have been removed, but still exists")
		}
	}
}

func TestPerformCSAUpgradeMigration_ConflictRetry(t *testing.T) {
	// This test verifies that when a 409 Conflict occurs on the patch because
	// another actor modified the object between Get and Patch, changing the resourceVersion,
	// the retry.RetryOnConflict loop retries and eventually succeeds.
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{
			Manager:   "kubectl-client-side-apply",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{"f:app":{}}}}`)},
		},
	})

	dynamicClient := fake.NewSimpleDynamicClient(scheme, obj)

	// Simulate a conflict on the first patch attempt where another
	// controller modified the object between our Get and Patch, bumping resourceVersion).
	// The second attempt should succeed.
	patchAttempt := 0
	dynamicClient.PrependReactor("patch", "*", func(action testcore.Action) (handled bool, ret runtime.Object, err error) {
		patchAttempt++
		if patchAttempt == 1 {
			// First attempt: simulate 409 Conflict (resourceVersion mismatch)
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: "", Resource: "pods"},
				obj.GetName(),
				errors.New("the object has been modified; please apply your changes to the latest version"),
			)
		}
		return false, nil, nil
	})

	syncCtx := newTestSyncCtx(nil)
	syncCtx.serverSideApplyManager = "argocd-controller"
	syncCtx.dynamicIf = dynamicClient
	syncCtx.disco = &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources},
	}

	err := syncCtx.performCSAUpgradeMigration(context.Background(), obj, "kubectl-client-side-apply")
	assert.NoError(t, err, "Migration should succeed after retrying on conflict")
	assert.Equal(t, 2, patchAttempt, "Expected exactly 2 patch attempts (1 conflict + 1 success)")
}

func TestPerformCSAUpgradeMigration_PreservesDifferingAPIVersion(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{
			Manager:    "kubectl-client-side-apply",
			Operation:  metav1.ManagedFieldsOperationUpdate,
			APIVersion: "v1",
			FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
		},
		{
			Manager:    "kubectl-client-side-apply",
			Operation:  metav1.ManagedFieldsOperationUpdate,
			APIVersion: "v1beta1",
			FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
		},
		{
			Manager:    "argocd-controller",
			Operation:  metav1.ManagedFieldsOperationApply,
			APIVersion: "v1",
			FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
		},
	})

	dynamicClient := fake.NewSimpleDynamicClient(scheme, obj)

	syncCtx := newTestSyncCtx(nil)
	syncCtx.serverSideApplyManager = "argocd-controller"
	syncCtx.dynamicIf = dynamicClient
	syncCtx.disco = &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources},
	}

	err := syncCtx.performCSAUpgradeMigration(context.Background(), obj, "kubectl-client-side-apply")
	require.NoError(t, err)

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	updatedObj, err := dynamicClient.Resource(gvr).Namespace(obj.GetNamespace()).Get(context.TODO(), obj.GetName(), metav1.GetOptions{})
	require.NoError(t, err)

	managedFields := updatedObj.GetManagedFields()
	var foundApply, foundV1Update, foundV1Beta1Update bool
	for _, mf := range managedFields {
		if mf.Manager == "argocd-controller" && mf.Operation == metav1.ManagedFieldsOperationApply && mf.APIVersion == "v1" {
			foundApply = true
			assert.Contains(t, mf.FieldsV1.GetRawString(), `"f:labels"`)
			assert.Contains(t, mf.FieldsV1.GetRawString(), `"f:containers"`)
		}
		if mf.Manager == "kubectl-client-side-apply" && mf.Operation == metav1.ManagedFieldsOperationUpdate && mf.APIVersion == "v1" {
			foundV1Update = true
		}
		if mf.Manager == "kubectl-client-side-apply" && mf.Operation == metav1.ManagedFieldsOperationUpdate && mf.APIVersion == "v1beta1" {
			foundV1Beta1Update = true
			assert.Contains(t, mf.FieldsV1.GetRawString(), `"f:annotations"`)
		}
	}

	assert.True(t, foundApply, "argocd-controller Apply entry should exist with merged v1 fields")
	assert.False(t, foundV1Update, "matching v1 Update entry should be removed after migration")
	assert.True(t, foundV1Beta1Update, "differing v1beta1 Update entry must be preserved")
}

func TestPerformCSAUpgradeMigration_OnlyDifferingAPIVersion(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{
			Manager:    "kubectl-client-side-apply",
			Operation:  metav1.ManagedFieldsOperationUpdate,
			APIVersion: "v1beta1",
			FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
		},
		{
			Manager:    "argocd-controller",
			Operation:  metav1.ManagedFieldsOperationApply,
			APIVersion: "v1",
			FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
		},
	})

	dynamicClient := fake.NewSimpleDynamicClient(scheme, obj)
	patchCount := 0
	dynamicClient.PrependReactor("patch", "*", func(_ testcore.Action) (bool, runtime.Object, error) {
		patchCount++
		return false, nil, nil
	})

	syncCtx := newTestSyncCtx(nil)
	syncCtx.serverSideApplyManager = "argocd-controller"
	syncCtx.dynamicIf = dynamicClient
	syncCtx.disco = &fakedisco.FakeDiscovery{
		Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources},
	}

	err := syncCtx.performCSAUpgradeMigration(context.Background(), obj, "kubectl-client-side-apply")
	require.NoError(t, err)
	assert.Equal(t, 0, patchCount, "no patch should be sent when only differing-apiVersion Update entries exist")

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	liveObj, err := dynamicClient.Resource(gvr).Namespace(obj.GetNamespace()).Get(context.TODO(), obj.GetName(), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Len(t, liveObj.GetManagedFields(), 2)
}

func TestBuildCSAUpgradeMigrationPatch(t *testing.T) {
	t.Run("multiple Update managers with matching and differing apiVersion", func(t *testing.T) {
		obj := testingutils.NewPod()
		obj.SetResourceVersion("42")
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{
			{
				Manager:    "kubectl-edit",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
			},
			{
				Manager:    "aptakube",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1beta1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
			},
			{
				Manager:    "argocd-controller",
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
			},
		})

		patchBytes, preserved, err := buildCSAUpgradeMigrationPatch(obj, sets.New("kubectl-edit", "aptakube"), "argocd-controller")
		require.NoError(t, err)
		require.NotNil(t, patchBytes)
		require.Len(t, preserved, 1)
		assert.Equal(t, "aptakube", preserved[0].Manager)
		assert.Equal(t, "v1beta1", preserved[0].APIVersion)

		var ops []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(patchBytes, &ops))
		require.Len(t, ops, 2)

		var patchedFields []metav1.ManagedFieldsEntry
		require.NoError(t, json.Unmarshal(ops[0]["value"], &patchedFields))
		require.Len(t, patchedFields, 2)

		var hasApply, hasAptakube bool
		for _, mf := range patchedFields {
			if mf.Manager == "argocd-controller" && mf.Operation == metav1.ManagedFieldsOperationApply {
				hasApply = true
				assert.Contains(t, mf.FieldsV1.GetRawString(), `"f:labels"`)
				assert.Contains(t, mf.FieldsV1.GetRawString(), `"f:replicas"`)
			}
			if mf.Manager == "aptakube" && mf.Operation == metav1.ManagedFieldsOperationUpdate && mf.APIVersion == "v1beta1" {
				hasAptakube = true
			}
			assert.NotEqual(t, "kubectl-edit", mf.Manager)
		}
		assert.True(t, hasApply)
		assert.True(t, hasAptakube)
	})

	t.Run("no existing Apply entry promotes first Update and preserves differing apiVersion", func(t *testing.T) {
		obj := testingutils.NewPod()
		obj.SetResourceVersion("7")
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{
			{
				Manager:    "kubectl-client-side-apply",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
			},
			{
				Manager:    "kubectl-client-side-apply",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1beta1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
			},
		})

		patchBytes, preserved, err := buildCSAUpgradeMigrationPatch(obj, sets.New("kubectl-client-side-apply"), "argocd-controller")
		require.NoError(t, err)
		require.NotNil(t, patchBytes)
		require.Len(t, preserved, 1)
		assert.Equal(t, "v1beta1", preserved[0].APIVersion)

		var ops []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(patchBytes, &ops))
		var patchedFields []metav1.ManagedFieldsEntry
		require.NoError(t, json.Unmarshal(ops[0]["value"], &patchedFields))
		require.Len(t, patchedFields, 2)
		assert.Equal(t, "argocd-controller", patchedFields[0].Manager)
		assert.Equal(t, metav1.ManagedFieldsOperationApply, patchedFields[0].Operation)
		assert.Equal(t, "v1", patchedFields[0].APIVersion)
		assert.Equal(t, "kubectl-client-side-apply", patchedFields[1].Manager)
		assert.Equal(t, metav1.ManagedFieldsOperationUpdate, patchedFields[1].Operation)
		assert.Equal(t, "v1beta1", patchedFields[1].APIVersion)
	})

	t.Run("nil object, empty managed fields, or no matching managers", func(t *testing.T) {
		patchBytes, preserved, err := buildCSAUpgradeMigrationPatch(nil, sets.New("kubectl-client-side-apply"), "argocd-controller")
		require.NoError(t, err)
		assert.Nil(t, patchBytes)
		assert.Nil(t, preserved)

		emptyObj := testingutils.NewPod()
		patchBytes, preserved, err = buildCSAUpgradeMigrationPatch(emptyObj, sets.New("kubectl-client-side-apply"), "argocd-controller")
		require.NoError(t, err)
		assert.Nil(t, patchBytes)
		assert.Nil(t, preserved)

		patchBytes, preserved, err = buildCSAUpgradeMigrationPatch(emptyObj, sets.New[string](), "argocd-controller")
		require.NoError(t, err)
		assert.Nil(t, patchBytes)
		assert.Nil(t, preserved)

		noMatchObj := testingutils.NewPod()
		noMatchObj.SetManagedFields([]metav1.ManagedFieldsEntry{
			{
				Manager:    "other-manager",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{}}}`),
			},
		})
		patchBytes, preserved, err = buildCSAUpgradeMigrationPatch(noMatchObj, sets.New("kubectl-client-side-apply"), "argocd-controller")
		require.NoError(t, err)
		assert.Nil(t, patchBytes)
		assert.Nil(t, preserved)
	})

	t.Run("subresource Update entry and empty FieldsV1 with differing apiVersion", func(t *testing.T) {
		obj := testingutils.NewPod()
		obj.SetResourceVersion("9")
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{
			{
				Manager:     "kubectl-client-side-apply",
				Operation:   metav1.ManagedFieldsOperationUpdate,
				APIVersion:  "v1beta1",
				Subresource: "status",
				FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
			},
			{
				Manager:    "kubectl-client-side-apply",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1beta1",
				FieldsV1:   metav1.NewFieldsV1(`{}`),
			},
			{
				Manager:    "argocd-controller",
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
			},
		})

		patchBytes, preserved, err := buildCSAUpgradeMigrationPatch(obj, sets.New("kubectl-client-side-apply"), "argocd-controller")
		require.NoError(t, err)
		assert.Nil(t, patchBytes)
		require.Len(t, preserved, 1)
		assert.Empty(t, preserved[0].Subresource)
		assert.Equal(t, "v1beta1", preserved[0].APIVersion)
	})
}

func TestApplyObject_RepeatedSyncCSAMigrationGETs(t *testing.T) {
	newCSASyncCtx := func(obj *unstructured.Unstructured) (*syncContext, *fake.FakeDynamicClient, *int, *int) {
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)

		dynamicClient := fake.NewSimpleDynamicClient(scheme, obj)
		getCount := 0
		patchCount := 0
		dynamicClient.PrependReactor("get", "*", func(_ testcore.Action) (bool, runtime.Object, error) {
			getCount++
			return false, nil, nil
		})
		dynamicClient.PrependReactor("patch", "*", func(_ testcore.Action) (bool, runtime.Object, error) {
			patchCount++
			return false, nil, nil
		})

		syncCtx := newTestSyncCtx(nil)
		syncCtx.serverSideApply = true
		syncCtx.serverSideApplyManager = "argocd-controller"
		syncCtx.enableClientSideApplyMigration = true
		syncCtx.clientSideApplyMigrationManager = "kubectl-client-side-apply"
		syncCtx.dynamicIf = dynamicClient
		syncCtx.disco = &fakedisco.FakeDiscovery{
			Fake: &testcore.Fake{Resources: testingutils.StaticAPIResources},
		}
		return syncCtx, dynamicClient, &getCount, &patchCount
	}

	skipCases := []struct {
		name          string
		managedFields []metav1.ManagedFieldsEntry
	}{
		{
			name: "only differing apiVersion Update entry",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:    "kubectl-client-side-apply",
					Operation:  metav1.ManagedFieldsOperationUpdate,
					APIVersion: "v1beta1",
					FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
				},
				{
					Manager:    "argocd-controller",
					Operation:  metav1.ManagedFieldsOperationApply,
					APIVersion: "v1",
					FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
				},
			},
		},
		{
			name: "only subresource Update entry",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:     "kubectl-client-side-apply",
					Operation:   metav1.ManagedFieldsOperationUpdate,
					APIVersion:  "v1",
					Subresource: "status",
					FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
				},
			},
		},
		{
			name: "subresource Update entry with existing SSA Apply entry",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:     "kubectl-client-side-apply",
					Operation:   metav1.ManagedFieldsOperationUpdate,
					APIVersion:  "v1",
					Subresource: "status",
					FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
				},
				{
					Manager:    "argocd-controller",
					Operation:  metav1.ManagedFieldsOperationApply,
					APIVersion: "v1",
					FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
				},
			},
		},
	}

	for _, tc := range skipCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := testingutils.NewPod()
			obj.SetNamespace(testingutils.FakeArgoCDNamespace)
			obj.SetManagedFields(tc.managedFields)

			syncCtx, _, getCount, patchCount := newCSASyncCtx(obj)
			task := &syncTask{targetObj: obj, liveObj: obj}

			for range 3 {
				code, msg := syncCtx.applyObject(t.Context(), task, false, false)
				assert.Equal(t, synccommon.ResultCodeSynced, code, msg)
			}
			assert.Equal(t, 0, *getCount, "unmigratable entries must not trigger dynamic GETs across repeated syncs")
			assert.Equal(t, 0, *patchCount, "unmigratable entries must not trigger patches across repeated syncs")
		})
	}

	t.Run("migrates matching entry once then skips GETs on subsequent syncs", func(t *testing.T) {
		obj := testingutils.NewPod()
		obj.SetNamespace(testingutils.FakeArgoCDNamespace)
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{
			{
				Manager:    "kubectl-client-side-apply",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
			},
			{
				Manager:    "kubectl-client-side-apply",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1beta1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
			},
			{
				Manager:    "argocd-controller",
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
			},
		})

		syncCtx, dynamicClient, getCount, patchCount := newCSASyncCtx(obj)

		code, msg := syncCtx.applyObject(t.Context(), &syncTask{targetObj: obj, liveObj: obj}, false, false)
		require.Equal(t, synccommon.ResultCodeSynced, code, msg)
		assert.Equal(t, 1, *getCount)
		assert.Equal(t, 1, *patchCount)

		gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
		trackedObj, err := dynamicClient.Tracker().Get(gvr, obj.GetNamespace(), obj.GetName())
		require.NoError(t, err)
		updatedObj, ok := trackedObj.(*unstructured.Unstructured)
		require.True(t, ok)

		for range 2 {
			code, msg = syncCtx.applyObject(t.Context(), &syncTask{targetObj: obj, liveObj: updatedObj}, false, false)
			require.Equal(t, synccommon.ResultCodeSynced, code, msg)
		}
		assert.Equal(t, 1, *getCount, "subsequent syncs with only preserved entry must not trigger extra GETs")
		assert.Equal(t, 1, *patchCount)
	})

	t.Run("comma-separated managers skip unmigratable entries without GETs", func(t *testing.T) {
		obj := testingutils.NewPod()
		obj.SetNamespace(testingutils.FakeArgoCDNamespace)
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{
			{
				Manager:    "aptakube",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1beta1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
			},
			{
				Manager:     "kubectl-edit",
				Operation:   metav1.ManagedFieldsOperationUpdate,
				APIVersion:  "v1",
				Subresource: "status",
				FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
			},
			{
				Manager:    "argocd-controller",
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
			},
		})

		syncCtx, _, getCount, patchCount := newCSASyncCtx(obj)
		syncCtx.clientSideApplyMigrationManager = "kubectl-edit, aptakube"
		task := &syncTask{targetObj: obj, liveObj: obj}

		for range 3 {
			code, msg := syncCtx.applyObject(t.Context(), task, false, false)
			assert.Equal(t, synccommon.ResultCodeSynced, code, msg)
		}
		assert.Equal(t, 0, *getCount, "unmigratable entries for listed managers must not trigger dynamic GETs")
		assert.Equal(t, 0, *patchCount, "unmigratable entries for listed managers must not trigger patches")
	})

	t.Run("comma-separated managers migrate matching entry and preserve differing apiVersion and subresource entries", func(t *testing.T) {
		obj := testingutils.NewPod()
		obj.SetNamespace(testingutils.FakeArgoCDNamespace)
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{
			{
				Manager:    "kubectl-edit",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
			},
			{
				Manager:     "kubectl-edit",
				Operation:   metav1.ManagedFieldsOperationUpdate,
				APIVersion:  "v1",
				Subresource: "status",
				FieldsV1:    metav1.NewFieldsV1(`{"f:status":{}}`),
			},
			{
				Manager:    "aptakube",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "v1beta1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{"f:note":{}}}}`),
			},
			{
				Manager:    "argocd-controller",
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "v1",
				FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:containers":{}}}`),
			},
		})

		syncCtx, dynamicClient, getCount, patchCount := newCSASyncCtx(obj)
		syncCtx.clientSideApplyMigrationManager = "kubectl-edit, aptakube"

		code, msg := syncCtx.applyObject(t.Context(), &syncTask{targetObj: obj, liveObj: obj}, false, false)
		require.Equal(t, synccommon.ResultCodeSynced, code, msg)
		assert.Equal(t, 1, *getCount)
		assert.Equal(t, 1, *patchCount)

		gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
		trackedObj, err := dynamicClient.Tracker().Get(gvr, obj.GetNamespace(), obj.GetName())
		require.NoError(t, err)
		updatedObj, ok := trackedObj.(*unstructured.Unstructured)
		require.True(t, ok)

		var foundApply, foundKubectlEditMain, foundKubectlEditStatus, foundAptakube bool
		for _, mf := range updatedObj.GetManagedFields() {
			switch {
			case mf.Manager == "argocd-controller" && mf.Operation == metav1.ManagedFieldsOperationApply && mf.APIVersion == "v1":
				foundApply = true
				assert.Contains(t, mf.FieldsV1.GetRawString(), `"f:labels"`)
			case mf.Manager == "kubectl-edit" && mf.Operation == metav1.ManagedFieldsOperationUpdate && mf.Subresource == "" && mf.APIVersion == "v1":
				foundKubectlEditMain = true
			case mf.Manager == "kubectl-edit" && mf.Operation == metav1.ManagedFieldsOperationUpdate && mf.Subresource == "status" && mf.APIVersion == "v1":
				foundKubectlEditStatus = true
			case mf.Manager == "aptakube" && mf.Operation == metav1.ManagedFieldsOperationUpdate && mf.Subresource == "" && mf.APIVersion == "v1beta1":
				foundAptakube = true
			}
		}
		assert.True(t, foundApply)
		assert.False(t, foundKubectlEditMain)
		assert.True(t, foundKubectlEditStatus)
		assert.True(t, foundAptakube)

		for range 2 {
			code, msg = syncCtx.applyObject(t.Context(), &syncTask{targetObj: obj, liveObj: updatedObj}, false, false)
			require.Equal(t, synccommon.ResultCodeSynced, code, msg)
		}
		assert.Equal(t, 1, *getCount, "subsequent syncs with only preserved entries must not trigger extra GETs")
		assert.Equal(t, 1, *patchCount)
	})
}

func diffResultListClusterResource() *diff.DiffResultList {
	ns1 := testingutils.NewNamespace()
	ns1.SetName("ns-1")
	ns2 := testingutils.NewNamespace()
	ns2.SetName("ns-2")
	ns3 := testingutils.NewNamespace()
	ns3.SetName("ns-3")

	diffResultList := diff.DiffResultList{
		Modified: true,
		Diffs:    []diff.DiffResult{},
	}

	nsBytes, _ := json.Marshal(ns1)
	diffResultList.Diffs = append(diffResultList.Diffs, diff.DiffResult{NormalizedLive: nsBytes, PredictedLive: nsBytes, Modified: false})

	nsBytes, _ = json.Marshal(ns2)
	diffResultList.Diffs = append(diffResultList.Diffs, diff.DiffResult{NormalizedLive: nsBytes, PredictedLive: nsBytes, Modified: false})

	nsBytes, _ = json.Marshal(ns3)
	diffResultList.Diffs = append(diffResultList.Diffs, diff.DiffResult{NormalizedLive: nsBytes, PredictedLive: nsBytes, Modified: false})

	return &diffResultList
}

func TestTerminate(t *testing.T) {
	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)

	syncCtx := newTestSyncCtx(nil,
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(obj),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
		}},
			metav1.Now(),
		))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{obj},
		Target: []*unstructured.Unstructured{obj},
	})
	syncCtx.hooks = []*unstructured.Unstructured{}

	syncCtx.Terminate(context.Background())
	assert.Equal(t, synccommon.OperationFailed, syncCtx.phase)
	assert.Equal(t, "Operation terminated", syncCtx.message)
}

func TestTerminate_Hooks_Running(t *testing.T) {
	hook1 := newHook("hook-1", synccommon.HookTypeSync, synccommon.HookDeletePolicyBeforeHookCreation)
	hook2 := newHook("hook-2", synccommon.HookTypeSync, synccommon.HookDeletePolicyHookFailed)
	hook3 := newHook("hook-3", synccommon.HookTypeSync, synccommon.HookDeletePolicyHookSucceeded)

	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			hook1.GetName(): health.HealthStatusProgressing,
			hook2.GetName(): health.HealthStatusProgressing,
			hook3.GetName(): health.HealthStatusProgressing,
		})),
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       0,
		}, {
			ResourceKey: kube.GetResourceKey(hook2),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       1,
		}, {
			ResourceKey: kube.GetResourceKey(hook3),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       2,
		}, {
			ResourceKey: kube.GetResourceKey(obj),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       3,
		}},
			metav1.Now(),
		))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{obj, hook1, hook2, hook3},
		Target: []*unstructured.Unstructured{obj, nil, nil, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1, hook2, hook3}
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1, hook2, hook3)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})

	syncCtx.Terminate(context.Background())
	phase, message, results := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Equal(t, "Operation terminated", message)
	require.Len(t, results, 4)
	assert.Equal(t, kube.GetResourceKey(hook1), results[0].ResourceKey)
	assert.Equal(t, synccommon.OperationFailed, results[0].HookPhase)
	assert.Equal(t, "Terminated", results[0].Message)
	assert.Equal(t, kube.GetResourceKey(hook2), results[1].ResourceKey)
	assert.Equal(t, synccommon.OperationFailed, results[1].HookPhase)
	assert.Equal(t, "Terminated", results[1].Message)
	assert.Equal(t, kube.GetResourceKey(hook3), results[2].ResourceKey)
	assert.Equal(t, synccommon.OperationFailed, results[2].HookPhase)
	assert.Equal(t, "Terminated", results[2].Message)
	assert.Equal(t, 3, updatedCount)
	assert.Equal(t, 3, deletedCount)
}

func TestTerminate_Hooks_Running_Healthy(t *testing.T) {
	hook1 := newHook("hook-1", synccommon.HookTypeSync, synccommon.HookDeletePolicyBeforeHookCreation)
	hook2 := newHook("hook-2", synccommon.HookTypeSync, synccommon.HookDeletePolicyHookFailed)
	hook3 := newHook("hook-3", synccommon.HookTypeSync, synccommon.HookDeletePolicyHookSucceeded)

	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			hook1.GetName(): health.HealthStatusHealthy,
			hook2.GetName(): health.HealthStatusHealthy,
			hook3.GetName(): health.HealthStatusHealthy,
		})),
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       0,
		}, {
			ResourceKey: kube.GetResourceKey(hook2),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       1,
		}, {
			ResourceKey: kube.GetResourceKey(hook3),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       2,
		}, {
			ResourceKey: kube.GetResourceKey(obj),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       3,
		}},
			metav1.Now(),
		))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{obj, hook1, hook2, hook3},
		Target: []*unstructured.Unstructured{obj, nil, nil, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1, hook2, hook3}
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1, hook2, hook3)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})

	syncCtx.Terminate(context.Background())
	phase, message, results := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Equal(t, "Operation terminated", message)
	require.Len(t, results, 4)
	assert.Equal(t, kube.GetResourceKey(hook1), results[0].ResourceKey)
	assert.Equal(t, synccommon.OperationSucceeded, results[0].HookPhase)
	assert.Equal(t, "test", results[0].Message)
	assert.Equal(t, kube.GetResourceKey(hook2), results[1].ResourceKey)
	assert.Equal(t, synccommon.OperationSucceeded, results[1].HookPhase)
	assert.Equal(t, "test", results[1].Message)
	assert.Equal(t, kube.GetResourceKey(hook3), results[2].ResourceKey)
	assert.Equal(t, synccommon.OperationSucceeded, results[2].HookPhase)
	assert.Equal(t, "test", results[2].Message)
	assert.Equal(t, 3, updatedCount)
	assert.Equal(t, 1, deletedCount)

	_, err := syncCtx.getResource(context.Background(), &syncTask{liveObj: hook2})
	require.Error(t, err, "Expected resource to be deleted")
	assert.True(t, apierrors.IsNotFound(err))
}

func TestTerminate_Hooks_Completed(t *testing.T) {
	hook1 := newHook("hook-1", synccommon.HookTypeSync, synccommon.HookDeletePolicyBeforeHookCreation)
	hook2 := newHook("hook-2", synccommon.HookTypeSync, synccommon.HookDeletePolicyHookFailed)
	hook3 := newHook("hook-3", synccommon.HookTypeSync, synccommon.HookDeletePolicyHookSucceeded)

	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			hook1.GetName(): health.HealthStatusHealthy,
			hook2.GetName(): health.HealthStatusHealthy,
			hook3.GetName(): health.HealthStatusHealthy,
		})),
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationSucceeded,
			Message:     "hook1 completed",
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       0,
		}, {
			ResourceKey: kube.GetResourceKey(hook2),
			HookPhase:   synccommon.OperationFailed,
			Message:     "hook2 failed",
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       1,
		}, {
			ResourceKey: kube.GetResourceKey(hook3),
			HookPhase:   synccommon.OperationError,
			Message:     "hook3 error",
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       2,
		}, {
			ResourceKey: kube.GetResourceKey(obj),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       3,
		}},
			metav1.Now(),
		))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{obj, hook1, hook2, hook3},
		Target: []*unstructured.Unstructured{obj, nil, nil, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1, hook2, hook3}
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1, hook2, hook3)
	syncCtx.dynamicIf = fakeDynamicClient
	updatedCount := 0
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		// Removing the finalizers
		updatedCount++
		return false, nil, nil
	})
	deletedCount := 0
	fakeDynamicClient.PrependReactor("delete", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		deletedCount++
		return false, nil, nil
	})

	syncCtx.Terminate(context.Background())
	phase, message, results := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationFailed, phase)
	assert.Equal(t, "Operation terminated", message)
	require.Len(t, results, 4)
	assert.Equal(t, kube.GetResourceKey(hook1), results[0].ResourceKey)
	assert.Equal(t, synccommon.OperationSucceeded, results[0].HookPhase)
	assert.Equal(t, "hook1 completed", results[0].Message)
	assert.Equal(t, kube.GetResourceKey(hook2), results[1].ResourceKey)
	assert.Equal(t, synccommon.OperationFailed, results[1].HookPhase)
	assert.Equal(t, "hook2 failed", results[1].Message)
	assert.Equal(t, kube.GetResourceKey(hook3), results[2].ResourceKey)
	assert.Equal(t, synccommon.OperationError, results[2].HookPhase)
	assert.Equal(t, "hook3 error", results[2].Message)
	assert.Equal(t, 3, updatedCount)
	assert.Equal(t, 0, deletedCount)
}

func TestTerminate_Hooks_Error(t *testing.T) {
	hook1 := newHook("hook-1", synccommon.HookTypeSync, synccommon.HookDeletePolicyBeforeHookCreation)

	obj := testingutils.NewPod()
	obj.SetNamespace(testingutils.FakeArgoCDNamespace)

	syncCtx := newTestSyncCtx(nil,
		WithHealthOverride(resourceNameHealthOverride(map[string]health.HealthStatusCode{
			hook1.GetName(): health.HealthStatusHealthy,
		})),
		WithInitialState(synccommon.OperationRunning, "", []synccommon.ResourceSyncResult{{
			ResourceKey: kube.GetResourceKey(hook1),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       0,
		}, {
			ResourceKey: kube.GetResourceKey(obj),
			HookPhase:   synccommon.OperationRunning,
			Status:      synccommon.ResultCodeSynced,
			SyncPhase:   synccommon.SyncPhaseSync,
			Order:       1,
		}},
			metav1.Now(),
		))
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{obj, hook1},
		Target: []*unstructured.Unstructured{obj, nil},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook1}
	fakeDynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), hook1)
	syncCtx.dynamicIf = fakeDynamicClient
	fakeDynamicClient.PrependReactor("update", "*", func(_ testcore.Action) (handled bool, ret runtime.Object, err error) {
		return true, nil, apierrors.NewInternalError(errors.New("update failed"))
	})

	syncCtx.Terminate(context.Background())
	phase, message, results := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationError, phase)
	assert.Equal(t, "Operation termination had errors", message)
	require.Len(t, results, 2)
	assert.Equal(t, kube.GetResourceKey(hook1), results[0].ResourceKey)
	assert.Equal(t, synccommon.OperationError, results[0].HookPhase)
	assert.Contains(t, results[0].Message, "update failed")
}

func TestPreserveSyncWarnings(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		existing string
		next     string
		expected string
	}{
		{
			name:     "empty next message leaves replacement skipped",
			existing: `configmap/setup created. Warning: policy warning`,
			next:     "",
			expected: "",
		},
		{
			name:     "no warning in existing returns next unchanged",
			existing: "configmap/setup created",
			next:     "setup created",
			expected: "setup created",
		},
		{
			name:     "preserves warning suffix when health update replaces message",
			existing: `configmap/setup created. Warning: would violate PodSecurity "restricted"`,
			next:     "setup created",
			expected: `setup created. Warning: would violate PodSecurity "restricted"`,
		},
		{
			name:     "preserves multiple warnings across repeated health updates without duplicating",
			existing: "Waiting for job. Warning: warning 1\nWarning: warning 2",
			next:     "Job completed",
			expected: "Job completed. Warning: warning 1\nWarning: warning 2",
		},
		{
			name:     "idempotent when next matches existing base message",
			existing: "setup created. Warning: policy warning",
			next:     "setup created",
			expected: "setup created. Warning: policy warning",
		},
		{
			name:     "preserves warning when existing has no stdout prefix",
			existing: "Warning: policy warning",
			next:     "setup created",
			expected: "setup created. Warning: policy warning",
		},
		{
			name:     "does not duplicate when next already includes the warning",
			existing: "setup created. Warning: policy warning",
			next:     "setup created. Warning: policy warning",
			expected: "setup created. Warning: policy warning",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.expected, preserveSyncWarnings(tc.existing, tc.next))
		})
	}
}

type resourceHealthWithMessageOverride map[string]*health.HealthStatus

func (o resourceHealthWithMessageOverride) GetResourceHealth(obj *unstructured.Unstructured) (*health.HealthStatus, error) {
	if status, ok := o[obj.GetName()]; ok {
		return status, nil
	}
	return nil, nil
}

func TestSync_PreservesWarningsAcrossHookHealthUpdate(t *testing.T) {
	hook := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "setup",
				"namespace": testingutils.FakeArgoCDNamespace,
				"annotations": map[string]any{
					synccommon.AnnotationKeyHook: string(synccommon.HookTypePreSync),
				},
			},
		},
	}
	pod := testingutils.NewPod()
	pod.SetNamespace(testingutils.FakeArgoCDNamespace)

	const applyWarning = `Warning: policy warning on setup`
	syncCtx := newTestSyncCtx(nil)
	syncCtx.resourceOps = &kubetest.MockResourceOps{
		Commands: map[string]kubetest.KubectlOutput{
			"setup": {Output: "configmap/setup created. " + applyWarning},
		},
	}
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil},
		Target: []*unstructured.Unstructured{pod},
	})
	syncCtx.hooks = []*unstructured.Unstructured{hook}

	// Pass 1: PreSync ConfigMap hook is applied and captures the admission warning.
	syncCtx.Sync(context.Background())
	phase, _, results := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	require.Len(t, results, 1)
	assert.Equal(t, "configmap/setup created. "+applyWarning, results[0].Message)

	// Pass 2: Hook is now live; ConfigMap has no health check so getOperationPhase returns "setup created".
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, hook},
		Target: []*unstructured.Unstructured{pod, nil},
	})
	syncCtx.Sync(context.Background())
	phase, _, results = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationSucceeded, phase)
	require.Len(t, results, 2)
	assert.Equal(t, kube.GetResourceKey(hook), results[0].ResourceKey)
	assert.Equal(t, synccommon.OperationSucceeded, results[0].HookPhase)
	assert.Equal(t, "setup created. "+applyWarning, results[0].Message)
}

func TestSync_PreservesWarningsAcrossHealthyHealthMessage(t *testing.T) {
	wave0 := testingutils.NewPod()
	wave0.SetName("wave-0")
	wave0.SetNamespace(testingutils.FakeArgoCDNamespace)
	wave0.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "0"})

	wave1 := testingutils.NewPod()
	wave1.SetName("wave-1")
	wave1.SetNamespace(testingutils.FakeArgoCDNamespace)
	wave1.SetAnnotations(map[string]string{synccommon.AnnotationSyncWave: "1"})

	const applyWarning = `Warning: would violate PodSecurity "restricted"`
	syncCtx := newTestSyncCtx(nil, WithHealthOverride(resourceHealthWithMessageOverride{
		"wave-0": {Status: health.HealthStatusHealthy, Message: "rollout complete"},
		"wave-1": {Status: health.HealthStatusHealthy, Message: ""},
	}))
	syncCtx.resourceOps = &kubetest.MockResourceOps{
		Commands: map[string]kubetest.KubectlOutput{
			"wave-0": {Output: "pod/wave-0 created. " + applyWarning},
		},
	}
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{nil, nil},
		Target: []*unstructured.Unstructured{wave0, wave1},
	})

	// Pass 1: wave 0 is applied with an admission warning; sync waits for wave 0 health.
	syncCtx.Sync(context.Background())
	phase, _, results := syncCtx.GetState()
	assert.Equal(t, synccommon.OperationRunning, phase)
	require.Len(t, results, 1)
	assert.Equal(t, "pod/wave-0 created. "+applyWarning, results[0].Message)

	// Pass 2: wave 0 reports Healthy with a non-empty health message, then wave 1 is applied.
	syncCtx.resources = groupResources(ReconciliationResult{
		Live:   []*unstructured.Unstructured{wave0, nil},
		Target: []*unstructured.Unstructured{wave0, wave1},
	})
	syncCtx.Sync(context.Background())
	phase, _, results = syncCtx.GetState()
	assert.Equal(t, synccommon.OperationSucceeded, phase)
	require.Len(t, results, 2)
	assert.Equal(t, kube.GetResourceKey(wave0), results[0].ResourceKey)
	assert.Equal(t, synccommon.OperationSucceeded, results[0].HookPhase)
	assert.Equal(t, "rollout complete. "+applyWarning, results[0].Message)
}
