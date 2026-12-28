package cache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	extensionsv1beta1 "k8s.io/api/extensions/v1beta1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	testcore "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
)

func init() {
	err := apiextensions.AddToScheme(scheme.Scheme)
	if err != nil {
		panic(err)
	}
}

func mustToUnstructured(obj any) *unstructured.Unstructured {
	un, err := kube.ToUnstructured(obj)
	if err != nil {
		panic(err)
	}
	return un
}

func strToUnstructured(jsonStr string) *unstructured.Unstructured {
	obj := make(map[string]any)
	err := yaml.Unmarshal([]byte(jsonStr), &obj)
	if err != nil {
		panic(err)
	}
	return &unstructured.Unstructured{Object: obj}
}

var (
	testCreationTime, _ = time.Parse(time.RFC3339, "2018-09-20T06:47:27Z")

	testService = strToUnstructured(fmt.Sprintf(`
  apiVersion: v1
  kind: Service
  metadata:
    name: helm-guestbook
    namespace: default
    resourceVersion: "123"
    uid: "4"
    creationTimestamp: "%s"
  spec:
    selector:
      app: guestbook
    type: LoadBalancer
  status:
    loadBalancer:
      ingress:
      - hostname: localhost`, testCreationTime.UTC().Format(time.RFC3339)))
)

func newCluster(tb testing.TB, objs ...runtime.Object) *clusterCache {
	tb.Helper()
	cache := newClusterWithOptions(tb, []UpdateSettingsFunc{}, objs...)

	tb.Cleanup(func() {
		cache.Invalidate()
	})

	return cache
}

func newClusterWithOptions(_ testing.TB, opts []UpdateSettingsFunc, objs ...runtime.Object) *clusterCache {
	client := fake.NewSimpleDynamicClient(scheme.Scheme, objs...)
	reactor := client.ReactionChain[0]
	client.PrependReactor("list", "*", func(action testcore.Action) (handled bool, ret runtime.Object, err error) {
		handled, ret, err = reactor.React(action)
		if err != nil || !handled {
			return handled, ret, fmt.Errorf("reactor failed: %w", err)
		}
		// make sure list response have resource version
		ret.(metav1.ListInterface).SetResourceVersion("123")
		return handled, ret, nil
	})

	apiResources := []kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Pod"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}, {
		GroupKind:            schema.GroupKind{Group: "apps", Kind: "ReplicaSet"},
		GroupVersionResource: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}, {
		GroupKind:            schema.GroupKind{Group: "apps", Kind: "Deployment"},
		GroupVersionResource: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}, {
		GroupKind:            schema.GroupKind{Group: "apps", Kind: "StatefulSet"},
		GroupVersionResource: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}, {
		GroupKind:            schema.GroupKind{Group: "extensions", Kind: "ReplicaSet"},
		GroupVersionResource: schema.GroupVersionResource{Group: "extensions", Version: "v1beta1", Resource: "replicasets"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}}

	opts = append([]UpdateSettingsFunc{
		SetKubectl(&kubetest.MockKubectlCmd{APIResources: apiResources, DynamicClient: client}),
	}, opts...)

	cache := NewClusterCache(
		&rest.Config{Host: "https://test"},
		opts...,
	)
	return cache
}

func (c *clusterCache) WithAPIResources(newApiResources []kube.APIResourceInfo) *clusterCache {
	apiResources := c.kubectl.(*kubetest.MockKubectlCmd).APIResources
	apiResources = append(apiResources, newApiResources...)
	c.kubectl.(*kubetest.MockKubectlCmd).APIResources = apiResources
	return c
}

func getChildren(cluster *clusterCache, un *unstructured.Unstructured) []*Resource {
	hierarchy := make([]*Resource, 0)
	cluster.IterateHierarchyV2([]kube.ResourceKey{kube.GetResourceKey(un)}, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
		hierarchy = append(hierarchy, child)
		return true
	})
	return hierarchy[1:]
}

// Benchmark_sync is meant to simulate cluster initialization when populateResourceInfoHandler does nontrivial work.
func Benchmark_sync(t *testing.B) {
	resources := []runtime.Object{}
	for i := range 100 {
		resources = append(resources, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("pod-%d", i),
				Namespace: "default",
			},
		}, &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("rs-%d", i),
				Namespace: "default",
			},
		}, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("deploy-%d", i),
				Namespace: "default",
			},
		}, &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("sts-%d", i),
				Namespace: "default",
			},
		})
	}

	c := newCluster(t, resources...)

	c.populateResourceInfoHandler = func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		time.Sleep(10 * time.Microsecond)
		return nil, false
	}

	t.ResetTimer()

	for n := 0; n < t.N; n++ {
		err := c.sync()
		require.NoError(t, err)
	}
}

// Benchmark_sync_CrossNamespace tests sync performance with cross-namespace relationships.
// This measures the one-time cost of building cross-namespace indexes during cache synchronization.
func Benchmark_sync_CrossNamespace(b *testing.B) {
	testCases := []struct {
		name                         string
		totalNamespaces              int
		resourcesPerNamespace        int
		namespacesWithCrossNS        int // Number of namespaces with cross-NS children
		crossNSResourcesPerNamespace int // Cross-NS children in each affected namespace
	}{
		// Baseline
		{"50NS_0pct_100perNS", 50, 100, 0, 0},

		// Primary dimension: Percentage of namespaces with cross-NS children
		{"50NS_2pct_100perNS", 50, 100, 1, 10},
		{"50NS_10pct_100perNS", 50, 100, 5, 10},
		{"50NS_20pct_100perNS", 50, 100, 10, 10},
	}

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			resources := []runtime.Object{}

			// Create cluster-scoped parents (ClusterRoles)
			numClusterParents := 100
			clusterUIDs := make(map[string]types.UID)
			for i := range numClusterParents {
				uid := types.UID(fmt.Sprintf("cluster-uid-%d", i))
				clusterUIDs[fmt.Sprintf("cluster-role-%d", i)] = uid
				resources = append(resources, &rbacv1.ClusterRole{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("cluster-role-%d", i),
						UID:  uid,
					},
				})
			}

			// Create namespaced resources
			for ns := 0; ns < tc.totalNamespaces; ns++ {
				namespace := fmt.Sprintf("namespace-%d", ns)
				hasCrossNS := ns < tc.namespacesWithCrossNS
				regularPods := tc.resourcesPerNamespace
				crossNSPods := 0

				if hasCrossNS {
					regularPods = tc.resourcesPerNamespace - tc.crossNSResourcesPerNamespace
					crossNSPods = tc.crossNSResourcesPerNamespace
				}

				// Regular pods without cross-namespace parents
				for i := 0; i < regularPods; i++ {
					resources = append(resources, &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("pod-%d", i),
							Namespace: namespace,
							UID:       types.UID(fmt.Sprintf("pod-uid-%d-%d", ns, i)),
						},
					})
				}

				// Pods with cross-namespace parents
				for i := 0; i < crossNSPods; i++ {
					clusterRoleName := fmt.Sprintf("cluster-role-%d", i%numClusterParents)
					resources = append(resources, &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("cross-ns-pod-%d", i),
							Namespace: namespace,
							UID:       types.UID(fmt.Sprintf("cross-ns-pod-uid-%d-%d", ns, i)),
							OwnerReferences: []metav1.OwnerReference{{
								APIVersion: "rbac.authorization.k8s.io/v1",
								Kind:       "ClusterRole",
								Name:       clusterRoleName,
								UID:        clusterUIDs[clusterRoleName],
							}},
						},
					})
				}
			}

			// Need to add API resources for ClusterRole
			c := newCluster(b, resources...).WithAPIResources([]kube.APIResourceInfo{{
				GroupKind:            schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"},
				GroupVersionResource: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
				Meta:                 metav1.APIResource{Namespaced: false},
			}})

			b.ResetTimer()
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				err := c.sync()
				require.NoError(b, err)
			}
		})
	}
}

func TestEnsureSynced(t *testing.T) {
	t.Parallel()
	obj1 := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "helm-guestbook1",
			Namespace: "default1",
		},
	}
	obj2 := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "helm-guestbook2",
			Namespace: "default2",
		},
	}

	cluster := newCluster(t, obj1, obj2)
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	cluster.lock.Lock()
	defer cluster.lock.Unlock()

	assert.Len(t, cluster.resources, 2)
	var names []string
	for k := range cluster.resources {
		names = append(names, k.Name)
	}
	assert.ElementsMatch(t, []string{"helm-guestbook1", "helm-guestbook2"}, names)
}

func TestStatefulSetOwnershipInferred(t *testing.T) {
	t.Parallel()
	var opts []UpdateSettingsFunc
	opts = append(opts, func(c *clusterCache) {
		c.batchEventsProcessing = true
		c.eventProcessingInterval = 1 * time.Millisecond
	})

	sts := &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: kube.StatefulSetKind},
		ObjectMeta: metav1.ObjectMeta{UID: "123", Name: "web", Namespace: "default"},
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{
					Name: "www",
				},
			}},
		},
	}

	tests := []struct {
		name          string
		cluster       *clusterCache
		pvc           *corev1.PersistentVolumeClaim
		expectedRefs  []metav1.OwnerReference
		expectNoOwner bool
	}{
		{
			name:    "STSTemplateNameNotMatching",
			cluster: newCluster(t, sts),
			pvc: &corev1.PersistentVolumeClaim{
				TypeMeta:   metav1.TypeMeta{Kind: kube.PersistentVolumeClaimKind},
				ObjectMeta: metav1.ObjectMeta{Name: "www1-web-0", Namespace: "default"},
			},
			expectNoOwner: true,
		},
		{
			name:    "MatchingSTSExists",
			cluster: newCluster(t, sts),
			pvc: &corev1.PersistentVolumeClaim{
				TypeMeta:   metav1.TypeMeta{Kind: kube.PersistentVolumeClaimKind},
				ObjectMeta: metav1.ObjectMeta{Name: "www-web-0", Namespace: "default"},
			},
			expectedRefs: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: kube.StatefulSetKind, Name: "web", UID: "123"}},
		},
		{
			name:    "STSTemplateNameNotMatchingWithBatchProcessing",
			cluster: newClusterWithOptions(t, opts, sts),
			pvc: &corev1.PersistentVolumeClaim{
				TypeMeta:   metav1.TypeMeta{Kind: kube.PersistentVolumeClaimKind},
				ObjectMeta: metav1.ObjectMeta{Name: "www1-web-0", Namespace: "default"},
			},
			expectNoOwner: true,
		},
		{
			name:    "MatchingSTSExistsWithBatchProcessing",
			cluster: newClusterWithOptions(t, opts, sts),
			pvc: &corev1.PersistentVolumeClaim{
				TypeMeta:   metav1.TypeMeta{Kind: kube.PersistentVolumeClaimKind},
				ObjectMeta: metav1.ObjectMeta{Name: "www-web-0", Namespace: "default"},
			},
			expectedRefs: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: kube.StatefulSetKind, Name: "web", UID: "123"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.cluster.EnsureSynced()
			require.NoError(t, err)

			pvc := mustToUnstructured(tc.pvc)
			tc.cluster.recordEvent(watch.Added, pvc)

			require.Eventually(t, func() bool {
				tc.cluster.lock.Lock()
				defer tc.cluster.lock.Unlock()

				resource := tc.cluster.resources[kube.GetResourceKey(pvc)]
				if resource == nil {
					return false // Resource not ready yet, keep retrying
				}
				refs := resource.OwnerRefs
				if tc.expectNoOwner {
					return len(refs) == 0
				}
				return assert.ElementsMatch(t, refs, tc.expectedRefs)
			}, 5*time.Second, 20*time.Millisecond, "Expected PVC to have correct owner reference")
		})
	}
}

// TestStatefulSetPVC_ParentToChildrenIndex verifies that inferred StatefulSet → PVC
// relationships are correctly captured in the parentUIDToChildren index during initial sync.
//
// The index is updated inline when inferred owner refs are added in setNode()
// (see the inferred parent handling section in clusterCache.setNode).
func TestStatefulSetPVC_ParentToChildrenIndex(t *testing.T) {
	t.Parallel()
	stsUID := types.UID("sts-uid-123")

	// StatefulSet with volumeClaimTemplate named "data"
	sts := &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: kube.StatefulSetKind},
		ObjectMeta: metav1.ObjectMeta{UID: stsUID, Name: "web", Namespace: "default"},
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "data"},
			}},
		},
	}

	// PVCs that match the StatefulSet's volumeClaimTemplate pattern: <template>-<sts>-<ordinal>
	// These have NO explicit owner references - the relationship is INFERRED
	pvc0 := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kube.PersistentVolumeClaimKind},
		ObjectMeta: metav1.ObjectMeta{UID: "pvc-0-uid", Name: "data-web-0", Namespace: "default"},
	}
	pvc1 := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kube.PersistentVolumeClaimKind},
		ObjectMeta: metav1.ObjectMeta{UID: "pvc-1-uid", Name: "data-web-1", Namespace: "default"},
	}

	// Create cluster with all resources
	// Must add PersistentVolumeClaim to API resources since it's not in the default set
	cluster := newCluster(t, sts, pvc0, pvc1).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: kube.PersistentVolumeClaimKind},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	// Verify the parentUIDToChildren index contains the inferred relationships
	cluster.lock.RLock()
	defer cluster.lock.RUnlock()

	pvc0Key := kube.ResourceKey{Group: "", Kind: kube.PersistentVolumeClaimKind, Namespace: "default", Name: "data-web-0"}
	pvc1Key := kube.ResourceKey{Group: "", Kind: kube.PersistentVolumeClaimKind, Namespace: "default", Name: "data-web-1"}

	children, ok := cluster.parentUIDToChildren[stsUID]
	require.True(t, ok, "StatefulSet should have entry in parentUIDToChildren index")
	require.Contains(t, children, pvc0Key, "PVC data-web-0 should be in StatefulSet's children (inferred relationship)")
	require.Contains(t, children, pvc1Key, "PVC data-web-1 should be in StatefulSet's children (inferred relationship)")

	// Also verify the OwnerRefs were set correctly on the PVCs
	pvc0Resource := cluster.resources[pvc0Key]
	require.NotNil(t, pvc0Resource)
	require.Len(t, pvc0Resource.OwnerRefs, 1, "PVC0 should have inferred owner ref")
	require.Equal(t, stsUID, pvc0Resource.OwnerRefs[0].UID, "PVC0 owner should be the StatefulSet")

	pvc1Resource := cluster.resources[pvc1Key]
	require.NotNil(t, pvc1Resource)
	require.Len(t, pvc1Resource.OwnerRefs, 1, "PVC1 should have inferred owner ref")
	require.Equal(t, stsUID, pvc1Resource.OwnerRefs[0].UID, "PVC1 owner should be the StatefulSet")
}

// TestStatefulSetPVC_WatchEvent_IndexUpdated verifies that when a PVC is added
// via watch event (after initial sync), both the inferred owner reference AND
// the parentUIDToChildren index are updated correctly.
//
// This tests the inline index update logic in setNode() which updates the index
// immediately when inferred owner refs are added.
func TestStatefulSetPVC_WatchEvent_IndexUpdated(t *testing.T) {
	t.Parallel()
	stsUID := types.UID("sts-uid-456")

	// StatefulSet with volumeClaimTemplate
	sts := &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: kube.StatefulSetKind},
		ObjectMeta: metav1.ObjectMeta{UID: stsUID, Name: "db", Namespace: "default"},
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "storage"},
			}},
		},
	}

	// Create cluster with ONLY the StatefulSet - PVC will be added via watch event
	cluster := newCluster(t, sts).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: kube.PersistentVolumeClaimKind},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	// PVC that matches the StatefulSet's volumeClaimTemplate pattern
	// Added via watch event AFTER initial sync
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kube.PersistentVolumeClaimKind},
		ObjectMeta: metav1.ObjectMeta{UID: "pvc-watch-uid", Name: "storage-db-0", Namespace: "default"},
	}

	// Simulate watch event adding the PVC
	cluster.lock.Lock()
	cluster.setNode(cluster.newResource(mustToUnstructured(pvc)))
	cluster.lock.Unlock()

	cluster.lock.RLock()
	defer cluster.lock.RUnlock()

	pvcKey := kube.ResourceKey{Group: "", Kind: kube.PersistentVolumeClaimKind, Namespace: "default", Name: "storage-db-0"}

	// Verify the OwnerRef IS correctly set
	pvcResource := cluster.resources[pvcKey]
	require.NotNil(t, pvcResource, "PVC should exist in cache")
	require.Len(t, pvcResource.OwnerRefs, 1, "PVC should have inferred owner ref from StatefulSet")
	require.Equal(t, stsUID, pvcResource.OwnerRefs[0].UID, "Owner should be the StatefulSet")

	// Verify the index IS updated for inferred refs via watch events
	children, indexUpdated := cluster.parentUIDToChildren[stsUID]
	require.True(t, indexUpdated, "Index should be updated when inferred refs are added via watch events")
	require.Contains(t, children, pvcKey, "PVC should be in StatefulSet's children (inferred relationship)")
}

func TestReplaceResourceCacheTreatsUIDChangeAsDeleteAndAdd(t *testing.T) {
	t.Parallel()
	sts := func(uid types.UID, resourceVersion string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: kube.StatefulSetKind},
			ObjectMeta: metav1.ObjectMeta{UID: uid, ResourceVersion: resourceVersion, Name: "web", Namespace: "default"},
			Spec: appsv1.StatefulSetSpec{
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
					ObjectMeta: metav1.ObjectMeta{Name: "data"},
				}},
			},
		}
	}
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kube.PersistentVolumeClaimKind},
		ObjectMeta: metav1.ObjectMeta{UID: "pvc-uid", Name: "data-web-0", Namespace: "default"},
	}
	cluster := newCluster(t, sts("old-uid", "1"), pvc).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: kube.PersistentVolumeClaimKind},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}})
	require.NoError(t, cluster.EnsureSynced())

	var dispatched []string
	cluster.OnResourceUpdated(func(newRes, oldRes *Resource, _ map[kube.ResourceKey]*Resource) {
		switch {
		case newRes == nil:
			dispatched = append(dispatched, "delete "+string(oldRes.Ref.UID))
		case oldRes == nil:
			dispatched = append(dispatched, "add "+string(newRes.Ref.UID))
		default:
			dispatched = append(dispatched, "update "+string(oldRes.Ref.UID)+" to "+string(newRes.Ref.UID))
		}
	})

	cluster.lock.Lock()
	defer cluster.lock.Unlock()
	replacement := cluster.newResource(mustToUnstructured(sts("new-uid", "2")))
	cluster.replaceResourceCache(schema.GroupKind{Group: "apps", Kind: kube.StatefulSetKind}, []*Resource{replacement}, "")

	pvcKey := kube.NewResourceKey("", kube.PersistentVolumeClaimKind, "default", "data-web-0")
	pvcResource := cluster.resources[pvcKey]
	require.NotNil(t, pvcResource)
	require.Len(t, pvcResource.OwnerRefs, 1, "PVC must not keep an inferred owner ref to the replaced StatefulSet")
	require.Equal(t, types.UID("new-uid"), pvcResource.OwnerRefs[0].UID)
	require.NotContains(t, cluster.parentUIDToChildren, types.UID("old-uid"))
	require.Contains(t, cluster.parentUIDToChildren[types.UID("new-uid")], pvcKey)
	require.Equal(t, []string{"delete old-uid", "add new-uid"}, dispatched, "handlers must see the replaced StatefulSet as a delete followed by an add")
}

func TestEnsureSyncedSingleNamespace(t *testing.T) {
	t.Parallel()
	obj1 := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "helm-guestbook1",
			Namespace: "default1",
		},
	}
	obj2 := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "helm-guestbook2",
			Namespace: "default2",
		},
	}

	cluster := newCluster(t, obj1, obj2)
	cluster.namespaces = []string{"default1"}
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	cluster.lock.Lock()
	defer cluster.lock.Unlock()

	assert.Len(t, cluster.resources, 1)
	var names []string
	for k := range cluster.resources {
		names = append(names, k.Name)
	}
	assert.ElementsMatch(t, []string{"helm-guestbook1"}, names)
}

func TestGetChildren(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	rsChildren := getChildren(cluster, mustToUnstructured(testRS()))
	assert.Equal(t, []*Resource{{
		Ref: corev1.ObjectReference{
			Kind:       "Pod",
			Namespace:  "default",
			Name:       "helm-guestbook-pod-1",
			APIVersion: "v1",
			UID:        "1",
		},
		OwnerRefs: []metav1.OwnerReference{{
			APIVersion: "apps/v1",
			Kind:       "ReplicaSet",
			Name:       "helm-guestbook-rs",
			UID:        "2",
		}},
		ResourceVersion: "123",
		CreationTimestamp: &metav1.Time{
			Time: testCreationTime.Local(),
		},
	}}, rsChildren)
	deployChildren := getChildren(cluster, mustToUnstructured(testDeploy()))

	assert.Equal(t, append([]*Resource{{
		Ref: corev1.ObjectReference{
			Kind:       "ReplicaSet",
			Namespace:  "default",
			Name:       "helm-guestbook-rs",
			APIVersion: "apps/v1",
			UID:        "2",
		},
		ResourceVersion: "123",
		OwnerRefs:       []metav1.OwnerReference{{APIVersion: "apps/v1beta1", Kind: "Deployment", Name: "helm-guestbook", UID: "3"}},
		CreationTimestamp: &metav1.Time{
			Time: testCreationTime.Local(),
		},
	}}, rsChildren...), deployChildren)
}

func TestGetManagedLiveObjs(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	targetDeploy := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  labels:
    app: helm-guestbook`)

	managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	require.NoError(t, err)
	assert.Equal(t, map[kube.ResourceKey]*unstructured.Unstructured{
		kube.NewResourceKey("apps", "Deployment", "default", "helm-guestbook"): mustToUnstructured(testDeploy()),
	}, managedObjs)
}

// A target whose live object isn't managed (e.g. missing the tracking label)
// is still returned.
func TestGetManagedLiveObjs_UnmanagedTarget(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))
	require.NoError(t, cluster.EnsureSynced())

	targetDeploy := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  namespace: default`)

	managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(*Resource) bool {
		return false
	})
	require.NoError(t, err)
	assert.Equal(t, map[kube.ResourceKey]*unstructured.Unstructured{
		kube.NewResourceKey("apps", "Deployment", "default", "helm-guestbook"): mustToUnstructured(testDeploy()),
	}, managedObjs)
}

// GetManagedLiveObjs returns cached resources without copying them, which is
// only safe while nothing it reads after unlocking changes in place. Run it
// against setOwnerRef, the in-place writer, so -race flags a regression.
func TestGetManagedLiveObjs_ConcurrentOwnerRefUpdates(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))
	require.NoError(t, cluster.EnsureSynced())

	targets := []*unstructured.Unstructured{mustToUnstructured(testDeploy()), mustToUnstructured(testRS())}
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "owner-uid"}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for add := true; ; add = !add {
			select {
			case <-stop:
				return
			default:
			}
			cluster.lock.Lock()
			for _, r := range cluster.resources {
				r.setOwnerRef(owner, add)
			}
			cluster.lock.Unlock()
		}
	})
	for range 200 {
		_, err := cluster.GetManagedLiveObjs(targets, func(*Resource) bool { return true })
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()
}

// A panicking isManaged must not leave the read lock held, or the next writer
// blocks forever.
func TestGetManagedLiveObjs_PanickingIsManagedReleasesLock(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	// isManaged is only asked about top-level resources that have a manifest
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (any, bool) {
		return nil, true
	}))
	require.NoError(t, cluster.EnsureSynced())

	assert.Panics(t, func() {
		_, _ = cluster.GetManagedLiveObjs(nil, func(*Resource) bool { panic("boom") })
	})
	if !cluster.lock.TryLock() {
		cluster.lock.RUnlock() // undo the leak so cleanup doesn't hang
		t.Fatal("read lock leaked after isManaged panicked")
	}
	cluster.lock.Unlock()
}

func TestGetManagedLiveObjsNamespacedModeClusterLevelResource(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))
	cluster.namespaces = []string{"default", "production"}

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	targetDeploy := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  labels:
    app: helm-guestbook`)

	managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	assert.Nil(t, managedObjs)
	assert.EqualError(t, err, "cluster level Deployment \"helm-guestbook\" can not be managed when in namespaced mode")
}

func TestGetManagedLiveObjsNamespacedModeClusterLevelResource_ClusterResourceEnabled(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))
	cluster.namespaces = []string{"default", "production"}
	cluster.clusterResources = true

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	clusterLevelRes := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  labels:
    app: helm-guestbook`)

	cluster.clusterResources = true
	_, err = cluster.GetManagedLiveObjs([]*unstructured.Unstructured{clusterLevelRes}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	require.NoError(t, err)

	otherNamespaceRes := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  namespace: some-other-namespace
  labels:
    app: helm-guestbook`)

	cluster.clusterResources = true
	_, err = cluster.GetManagedLiveObjs([]*unstructured.Unstructured{otherNamespaceRes}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	assert.EqualError(t, err, "namespace \"some-other-namespace\" for Deployment \"helm-guestbook\" is not managed")
}

func TestGetManagedLiveObjsAllNamespaces(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))
	cluster.namespaces = nil

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	targetDeploy := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  namespace: production
  labels:
    app: helm-guestbook`)

	managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	require.NoError(t, err)
	assert.Equal(t, map[kube.ResourceKey]*unstructured.Unstructured{
		kube.NewResourceKey("apps", "Deployment", "default", "helm-guestbook"): mustToUnstructured(testDeploy()),
	}, managedObjs)
}

func TestGetManagedLiveObjsValidNamespace(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))
	cluster.namespaces = []string{"default", "production"}

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	targetDeploy := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  namespace: production
  labels:
    app: helm-guestbook`)

	managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	require.NoError(t, err)
	assert.Equal(t, map[kube.ResourceKey]*unstructured.Unstructured{
		kube.NewResourceKey("apps", "Deployment", "default", "helm-guestbook"): mustToUnstructured(testDeploy()),
	}, managedObjs)
}

func TestGetManagedLiveObjsInvalidNamespace(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
		return nil, true
	}))
	cluster.namespaces = []string{"default", "develop"}

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	targetDeploy := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  namespace: production
  labels:
    app: helm-guestbook`)

	managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	assert.Nil(t, managedObjs)
	assert.EqualError(t, err, "namespace \"production\" for Deployment \"helm-guestbook\" is not managed")
}

func TestGetManagedLiveObjsFailedConversion(t *testing.T) {
	t.Parallel()
	cronTabGroup := "stable.example.com"

	testCases := []struct {
		name                         string
		localConvertFails            bool
		expectConvertToVersionCalled bool
		expectGetResourceCalled      bool
	}{
		{
			name:                         "local convert fails, so GetResource is called",
			localConvertFails:            true,
			expectConvertToVersionCalled: true,
			expectGetResourceCalled:      true,
		},
		{
			name:                         "local convert succeeds, so GetResource is not called",
			localConvertFails:            false,
			expectConvertToVersionCalled: true,
			expectGetResourceCalled:      false,
		},
	}

	for _, testCase := range testCases {
		testCaseCopy := testCase
		t.Run(testCaseCopy.name, func(t *testing.T) {
			t.Parallel()
			var err error
			cluster := newCluster(t, testCRD(), testCronTab()).
				WithAPIResources([]kube.APIResourceInfo{
					{
						GroupKind:            schema.GroupKind{Group: cronTabGroup, Kind: "CronTab"},
						GroupVersionResource: schema.GroupVersionResource{Group: cronTabGroup, Version: "v1", Resource: "crontabs"},
						Meta:                 metav1.APIResource{Namespaced: true},
					},
				})
			cluster.Invalidate(SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
				return nil, true
			}))
			cluster.namespaces = []string{"default"}

			err = cluster.EnsureSynced()
			require.NoError(t, err)

			// The target asks for another version than the cached one, so that a conversion is needed.
			targetDeploy := strToUnstructured(`
apiVersion: stable.example.com/v2
kind: CronTab
metadata:
  name: test-crontab
  namespace: default`)

			convertToVersionWasCalled := false
			getResourceWasCalled := false
			cluster.kubectl.(*kubetest.MockKubectlCmd).
				WithConvertToVersionFunc(func(obj *unstructured.Unstructured, _ string, _ string) (*unstructured.Unstructured, error) {
					convertToVersionWasCalled = true

					if testCaseCopy.localConvertFails {
						return nil, errors.New("failed to convert resource client-side")
					}

					return obj, nil
				}).
				WithGetResourceFunc(func(_ context.Context, _ *rest.Config, _ schema.GroupVersionKind, _ string, _ string) (*unstructured.Unstructured, error) {
					getResourceWasCalled = true
					return testCronTab(), nil
				})

			managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(_ *Resource) bool {
				return true
			})
			require.NoError(t, err)
			assert.Equal(t, testCaseCopy.expectConvertToVersionCalled, convertToVersionWasCalled)
			assert.Equal(t, testCaseCopy.expectGetResourceCalled, getResourceWasCalled)
			assert.Equal(t, map[kube.ResourceKey]*unstructured.Unstructured{
				kube.NewResourceKey(cronTabGroup, "CronTab", "default", "test-crontab"): mustToUnstructured(testCronTab()),
			}, managedObjs)
		})
	}
}

func TestChildDeletedEvent(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	cluster.recordEvent(watch.Deleted, mustToUnstructured(testPod1()))

	rsChildren := getChildren(cluster, mustToUnstructured(testRS()))
	assert.Equal(t, []*Resource{}, rsChildren)
}

// TestResyncClearsStaleNamespaceIndex reproduces the "ghost resource" bug where a resource that
// disappeared from the cluster between full resyncs stayed orphaned in nsIndex. This causes the
// resource to show up in the application tree forever, even if it has already been deleted.
func TestResyncClearsStaleNamespaceIndex(t *testing.T) {
	t.Parallel()
	pod := testPod1()
	cluster := newCluster(t, pod, testRS(), testDeploy())
	require.NoError(t, cluster.EnsureSynced())

	podKey := kube.GetResourceKey(mustToUnstructured(pod))

	// Sanity check: the pod is initially indexed in both resources and nsIndex.
	cluster.lock.RLock()
	_, inResources := cluster.resources[podKey]
	_, inNSIndex := cluster.nsIndex[podKey.Namespace][podKey]
	cluster.lock.RUnlock()
	require.True(t, inResources, "pod should be in resources after initial sync")
	require.True(t, inNSIndex, "pod should be in nsIndex after initial sync")

	// Simulate the pod disappearing from the cluster while its delete event is missed: it is gone
	// from the API server's list responses, but no watch.Deleted event is ever delivered.
	dynClient := cluster.kubectl.(*kubetest.MockKubectlCmd).DynamicClient.(*fake.FakeDynamicClient)
	require.NoError(t, dynClient.Tracker().Delete(
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
		pod.Namespace, pod.Name,
	))

	// A full resync (periodic cluster resync or Invalidate + EnsureSynced) rebuilds the cache.
	// Use this instead of directly calling cluster.sync() to avoid races.
	cluster.Invalidate()
	require.NoError(t, cluster.EnsureSynced())

	cluster.lock.RLock()
	_, inResources = cluster.resources[podKey]
	_, inNSIndex = cluster.nsIndex[podKey.Namespace][podKey]
	cluster.lock.RUnlock()
	assert.False(t, inResources, "stale pod must not remain in resources after resync")
	assert.False(t, inNSIndex, "stale pod must not remain in nsIndex after resync")

	// The stale pod must not be rendered as a child during hierarchy traversal.
	for _, child := range getChildren(cluster, mustToUnstructured(testRS())) {
		assert.NotEqual(t, podKey, child.ResourceKey(), "stale pod must not appear in the resource hierarchy")
	}
}

func TestProcessNewChildEvent(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testRS(), testDeploy())
	err := cluster.EnsureSynced()
	require.NoError(t, err)
	newPod := strToUnstructured(`
  apiVersion: v1
  kind: Pod
  metadata:
    uid: "5"
    name: helm-guestbook-pod-1-new
    namespace: default
    ownerReferences:
    - apiVersion: apps/v1
      kind: ReplicaSet
      name: helm-guestbook-rs
      uid: "2"
    resourceVersion: "123"`)

	cluster.recordEvent(watch.Added, newPod)

	rsChildren := getChildren(cluster, mustToUnstructured(testRS()))
	sort.Slice(rsChildren, func(i, j int) bool {
		return rsChildren[i].Ref.Name < rsChildren[j].Ref.Name
	})
	assert.Equal(t, []*Resource{{
		Ref: corev1.ObjectReference{
			Kind:       "Pod",
			Namespace:  "default",
			Name:       "helm-guestbook-pod-1",
			APIVersion: "v1",
			UID:        "1",
		},
		OwnerRefs: []metav1.OwnerReference{{
			APIVersion: "apps/v1",
			Kind:       "ReplicaSet",
			Name:       "helm-guestbook-rs",
			UID:        "2",
		}},
		ResourceVersion: "123",
		CreationTimestamp: &metav1.Time{
			Time: testCreationTime.Local(),
		},
	}, {
		Ref: corev1.ObjectReference{
			Kind:       "Pod",
			Namespace:  "default",
			Name:       "helm-guestbook-pod-1-new",
			APIVersion: "v1",
			UID:        "5",
		},
		OwnerRefs: []metav1.OwnerReference{{
			APIVersion: "apps/v1",
			Kind:       "ReplicaSet",
			Name:       "helm-guestbook-rs",
			UID:        "2",
		}},
		ResourceVersion: "123",
	}}, rsChildren)
}

func TestWatchCacheUpdated(t *testing.T) {
	t.Parallel()
	removed := testPod1()
	removed.SetName(removed.GetName() + "-removed-pod")

	updated := testPod1()
	updated.SetName(updated.GetName() + "-updated-pod")
	updated.SetResourceVersion("updated-pod-version")

	cluster := newCluster(t, removed, updated)
	err := cluster.EnsureSynced()

	require.NoError(t, err)

	added := testPod1()
	added.SetName(added.GetName() + "-new-pod")

	podGroupKind := testPod1().GroupVersionKind().GroupKind()

	cluster.lock.Lock()
	defer cluster.lock.Unlock()
	cluster.replaceResourceCache(podGroupKind, []*Resource{cluster.newResource(mustToUnstructured(updated)), cluster.newResource(mustToUnstructured(added))}, "")

	_, ok := cluster.resources[getResourceKey(t, removed)]
	assert.False(t, ok)
}

func TestNamespaceModeReplace(t *testing.T) {
	t.Parallel()
	ns1Pod := testPod1()
	ns1Pod.SetNamespace("ns1")
	ns1Pod.SetName("pod1")

	ns2Pod := testPod1()
	ns2Pod.SetNamespace("ns2")
	podGroupKind := testPod1().GroupVersionKind().GroupKind()

	cluster := newCluster(t, ns1Pod, ns2Pod)
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	cluster.lock.Lock()
	defer cluster.lock.Unlock()

	cluster.replaceResourceCache(podGroupKind, nil, "ns1")

	_, ok := cluster.resources[getResourceKey(t, ns1Pod)]
	assert.False(t, ok)

	_, ok = cluster.resources[getResourceKey(t, ns2Pod)]
	assert.True(t, ok)
}

func TestGetDuplicatedChildren(t *testing.T) {
	t.Parallel()
	extensionsRS := testExtensionsRS()
	cluster := newCluster(t, testDeploy(), testRS(), extensionsRS)
	err := cluster.EnsureSynced()

	require.NoError(t, err)

	// Get children multiple times to make sure the right child is picked up every time.
	for range 5 {
		children := getChildren(cluster, mustToUnstructured(testDeploy()))
		assert.Len(t, children, 1)
		assert.Equal(t, "apps/v1", children[0].Ref.APIVersion)
		assert.Equal(t, kube.ReplicaSetKind, children[0].Ref.Kind)
		assert.Equal(t, testRS().GetName(), children[0].Ref.Name)
	}
}

func TestGetClusterInfo(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t)
	apiResources := []kube.APIResourceInfo{{GroupKind: schema.GroupKind{Group: "test", Kind: "test kind"}}}
	cluster.apiResources.Store(&apiResources)
	version := "v1.16"
	cluster.serverVersion.Store(&version)
	info := cluster.GetClusterInfo()
	assert.Equal(t, ClusterInfo{
		Server:       cluster.config.Host,
		APIResources: apiResources,
		K8SVersion:   version,
	}, info)
}

func TestDeleteAPIResource(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t)
	apiResources := []kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "test", Kind: "test kind"},
		GroupVersionResource: schema.GroupVersionResource{Version: "v1"},
	}}
	cluster.apiResources.Store(&apiResources)

	cluster.deleteAPIResource(kube.APIResourceInfo{GroupKind: schema.GroupKind{Group: "wrong group", Kind: "wrong kind"}})
	assert.Len(t, cluster.GetAPIResources(), 1)
	cluster.deleteAPIResource(kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: "test", Kind: "test kind"},
		GroupVersionResource: schema.GroupVersionResource{Version: "wrong version"},
	})
	assert.Len(t, cluster.GetAPIResources(), 1)

	cluster.deleteAPIResource(kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: "test", Kind: "test kind"},
		GroupVersionResource: schema.GroupVersionResource{Version: "v1"},
	})
	assert.Empty(t, cluster.GetAPIResources())
	assert.Len(t, apiResources, 1, "the published slice must be replaced, not edited in place")
}

func TestAppendAPIResource(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t)

	resourceInfo := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: "test", Kind: "test kind"},
		GroupVersionResource: schema.GroupVersionResource{Version: "v1"},
	}

	cluster.appendAPIResource(resourceInfo)
	assert.ElementsMatch(t, []kube.APIResourceInfo{resourceInfo}, cluster.GetAPIResources())

	// make sure same group, kind version is not added twice
	cluster.appendAPIResource(resourceInfo)
	assert.ElementsMatch(t, []kube.APIResourceInfo{resourceInfo}, cluster.GetAPIResources())
}

func TestIsAPIServiceAvailable(t *testing.T) {
	t.Parallel()

	apiService := func(conditions []any) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiregistration.k8s.io/v1",
			"kind":       "APIService",
			"metadata":   map[string]any{"name": "v1beta1.metrics.k8s.io"},
			"spec":       map[string]any{"group": "metrics.k8s.io", "version": "v1beta1"},
		}}
		if conditions != nil {
			obj.Object["status"] = map[string]any{"conditions": conditions}
		}
		return obj
	}

	testCases := []struct {
		name     string
		obj      *unstructured.Unstructured
		expected bool
	}{
		{
			name:     "no status",
			obj:      apiService(nil),
			expected: false,
		},
		{
			name:     "no conditions",
			obj:      apiService([]any{}),
			expected: false,
		},
		{
			name: "available true",
			obj: apiService([]any{
				map[string]any{"type": "Available", "status": "True"},
			}),
			expected: true,
		},
		{
			name: "available false",
			obj: apiService([]any{
				map[string]any{"type": "Available", "status": "False"},
			}),
			expected: false,
		},
		{
			name: "unrelated condition only",
			obj: apiService([]any{
				map[string]any{"type": "SomethingElse", "status": "True"},
			}),
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.expected, isAPIServiceAvailable(tc.obj))
		})
	}
}

func ExampleNewClusterCache_resourceUpdatedEvents() {
	// kubernetes cluster config here
	config := &rest.Config{}

	clusterCache := NewClusterCache(config)
	// Ensure cluster is synced before using it
	if err := clusterCache.EnsureSynced(); err != nil {
		panic(err)
	}
	unsubscribe := clusterCache.OnResourceUpdated(func(newRes *Resource, oldRes *Resource, _ map[kube.ResourceKey]*Resource) {
		switch {
		case newRes == nil:
			fmt.Printf("%s deleted\n", oldRes.Ref.String())
		case oldRes == nil:
			fmt.Printf("%s created\n", newRes.Ref.String())
		default:
			fmt.Printf("%s updated\n", newRes.Ref.String())
		}
	})
	defer unsubscribe()
	// observe resource modifications for 1 minute
	time.Sleep(time.Minute)
}

func getResourceKey(t *testing.T, obj runtime.Object) kube.ResourceKey {
	t.Helper()
	gvk := obj.GetObjectKind().GroupVersionKind()
	m, err := meta.Accessor(obj)
	require.NoError(t, err)
	return kube.NewResourceKey(gvk.Group, gvk.Kind, m.GetNamespace(), m.GetName())
}

func testPod1() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "helm-guestbook-pod-1",
			Namespace:         "default",
			UID:               "1",
			ResourceVersion:   "123",
			CreationTimestamp: metav1.NewTime(testCreationTime),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "ReplicaSet",
					Name:       "helm-guestbook-rs",
					UID:        "2",
				},
			},
		},
	}
}

// Similar to pod1, but owner reference lacks uid
func testPod2() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "helm-guestbook-pod-2",
			Namespace:         "default",
			UID:               "4",
			ResourceVersion:   "123",
			CreationTimestamp: metav1.NewTime(testCreationTime),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "ReplicaSet",
					Name:       "helm-guestbook-rs",
				},
			},
		},
	}
}

func testCRD() *apiextensions.CustomResourceDefinition {
	return &apiextensions.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "crontabs.stable.example.com",
		},
		Spec: apiextensions.CustomResourceDefinitionSpec{
			Group: "stable.example.com",
			Versions: []apiextensions.CustomResourceDefinitionVersion{
				{
					Name:    "v1",
					Served:  true,
					Storage: true,
					Schema: &apiextensions.CustomResourceValidation{
						OpenAPIV3Schema: &apiextensions.JSONSchemaProps{
							Type: "object",
							Properties: map[string]apiextensions.JSONSchemaProps{
								"cronSpec": {Type: "string"},
								"image":    {Type: "string"},
								"replicas": {Type: "integer"},
							},
						},
					},
				},
			},
			Scope: "Namespaced",
			Names: apiextensions.CustomResourceDefinitionNames{
				Plural:     "crontabs",
				Singular:   "crontab",
				ShortNames: []string{"ct"},
				Kind:       "CronTab",
			},
		},
	}
}

func testCronTab() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "stable.example.com/v1",
		"kind":       "CronTab",
		"metadata": map[string]any{
			"name":      "test-crontab",
			"namespace": "default",
		},
		"spec": map[string]any{
			"cronSpec": "* * * * */5",
			"image":    "my-awesome-cron-image",
		},
	}}
}

func testExtensionsRS() *extensionsv1beta1.ReplicaSet {
	return &extensionsv1beta1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "extensions/v1beta1",
			Kind:       "ReplicaSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "helm-guestbook-rs",
			Namespace:         "default",
			UID:               "2",
			ResourceVersion:   "123",
			CreationTimestamp: metav1.NewTime(testCreationTime),
			Annotations: map[string]string{
				"deployment.kubernetes.io/revision": "2",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1beta1",
					Kind:       "Deployment",
					Name:       "helm-guestbook",
					UID:        "3",
				},
			},
		},
	}
}

func testRS() *appsv1.ReplicaSet {
	return &appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "ReplicaSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "helm-guestbook-rs",
			Namespace:         "default",
			UID:               "2",
			ResourceVersion:   "123",
			CreationTimestamp: metav1.NewTime(testCreationTime),
			Annotations: map[string]string{
				"deployment.kubernetes.io/revision": "2",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1beta1",
					Kind:       "Deployment",
					Name:       "helm-guestbook",
					UID:        "3",
				},
			},
		},
		Spec:   appsv1.ReplicaSetSpec{},
		Status: appsv1.ReplicaSetStatus{},
	}
}

func testDeploy() *appsv1.Deployment {
	return &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "helm-guestbook",
			Namespace:         "default",
			UID:               "3",
			ResourceVersion:   "123",
			CreationTimestamp: metav1.NewTime(testCreationTime),
			Labels: map[string]string{
				"app.kubernetes.io/instance": "helm-guestbook",
			},
		},
	}
}

func TestIterateHierarchyV2(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1(), testPod2(), testRS(), testExtensionsRS(), testDeploy())
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	t.Run("IterateAll", func(t *testing.T) {
		t.Parallel()
		startKeys := []kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(testDeploy()))}
		keys := []kube.ResourceKey{}
		cluster.IterateHierarchyV2(startKeys, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, child.ResourceKey())
			return true
		})

		assert.ElementsMatch(t,
			[]kube.ResourceKey{
				kube.GetResourceKey(mustToUnstructured(testPod1())),
				kube.GetResourceKey(mustToUnstructured(testPod2())),
				kube.GetResourceKey(mustToUnstructured(testRS())),
				kube.GetResourceKey(mustToUnstructured(testDeploy())),
			},
			keys)
	})

	t.Run("ExitAtRoot", func(t *testing.T) {
		t.Parallel()
		startKeys := []kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(testDeploy()))}
		keys := []kube.ResourceKey{}
		cluster.IterateHierarchyV2(startKeys, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, child.ResourceKey())
			return false
		})

		assert.ElementsMatch(t,
			[]kube.ResourceKey{
				kube.GetResourceKey(mustToUnstructured(testDeploy())),
			},
			keys)
	})

	t.Run("DescendFromStartKeyAfterRejectedStartKey", func(t *testing.T) {
		t.Parallel()
		// The first start key is turned down, so the namespace graph is first needed for the second.
		startKeys := []kube.ResourceKey{
			kube.GetResourceKey(mustToUnstructured(testPod1())),
			kube.GetResourceKey(mustToUnstructured(testDeploy())),
		}
		keys := []kube.ResourceKey{}
		cluster.IterateHierarchyV2(startKeys, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, child.ResourceKey())
			return child.ResourceKey().Kind != kube.PodKind
		})

		assert.ElementsMatch(t,
			[]kube.ResourceKey{
				kube.GetResourceKey(mustToUnstructured(testPod1())),
				kube.GetResourceKey(mustToUnstructured(testDeploy())),
				kube.GetResourceKey(mustToUnstructured(testRS())),
				kube.GetResourceKey(mustToUnstructured(testPod1())),
				kube.GetResourceKey(mustToUnstructured(testPod2())),
			},
			keys)
	})

	t.Run("ExitAtSecondLevelChild", func(t *testing.T) {
		t.Parallel()
		startKeys := []kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(testDeploy()))}
		keys := []kube.ResourceKey{}
		cluster.IterateHierarchyV2(startKeys, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, child.ResourceKey())
			return child.ResourceKey().Kind != kube.ReplicaSetKind
		})

		assert.ElementsMatch(t,
			[]kube.ResourceKey{
				kube.GetResourceKey(mustToUnstructured(testDeploy())),
				kube.GetResourceKey(mustToUnstructured(testRS())),
			},
			keys)
	})

	t.Run("ExitAtThirdLevelChild", func(t *testing.T) {
		t.Parallel()
		startKeys := []kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(testDeploy()))}
		keys := []kube.ResourceKey{}
		cluster.IterateHierarchyV2(startKeys, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, child.ResourceKey())
			return child.ResourceKey().Kind != kube.PodKind
		})

		assert.ElementsMatch(t,
			[]kube.ResourceKey{
				kube.GetResourceKey(mustToUnstructured(testDeploy())),
				kube.GetResourceKey(mustToUnstructured(testRS())),
				kube.GetResourceKey(mustToUnstructured(testPod1())),
				kube.GetResourceKey(mustToUnstructured(testPod2())),
			},
			keys)
	})

	t.Run("IterateAllStartFromMultiple", func(t *testing.T) {
		t.Parallel()
		startKeys := []kube.ResourceKey{
			kube.GetResourceKey(mustToUnstructured(testRS())),
			kube.GetResourceKey(mustToUnstructured(testDeploy())),
		}
		keys := []kube.ResourceKey{}
		cluster.IterateHierarchyV2(startKeys, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, child.ResourceKey())
			return true
		})

		assert.ElementsMatch(t,
			[]kube.ResourceKey{
				kube.GetResourceKey(mustToUnstructured(testPod1())),
				kube.GetResourceKey(mustToUnstructured(testPod2())),
				kube.GetResourceKey(mustToUnstructured(testRS())),
				kube.GetResourceKey(mustToUnstructured(testDeploy())),
			},
			keys)
	})

	// After uid is backfilled for owner of pod2, it should appear in results here as well.
	t.Run("IterateStartFromExtensionsRS", func(t *testing.T) {
		t.Parallel()
		startKeys := []kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(testExtensionsRS()))}
		keys := []kube.ResourceKey{}
		cluster.IterateHierarchyV2(startKeys, func(child *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, child.ResourceKey())
			return true
		})

		assert.ElementsMatch(t,
			[]kube.ResourceKey{
				kube.GetResourceKey(mustToUnstructured(testPod1())),
				kube.GetResourceKey(mustToUnstructured(testPod2())),
				kube.GetResourceKey(mustToUnstructured(testExtensionsRS())),
			},
			keys)
	})
}

// TestIterateHierarchyV2_ConcurrentUIDBackfill stresses concurrent IterateHierarchyV2 calls
// on shared cluster state with empty owner-ref UIDs. UID resolution uses local copies during
// buildGraph and must not mutate cached OwnerRefs. Run with -race to verify:
//
//	go test -race -run TestIterateHierarchyV2_ConcurrentUIDBackfill ./gitops-engine/pkg/cache/
func TestIterateHierarchyV2_ConcurrentUIDBackfill(t *testing.T) {
	// Several pods with name-only owner refs exercise the empty-UID resolution path.
	extraPods := make([]runtime.Object, 0, 8)
	for i := range 8 {
		extraPods = append(extraPods, &corev1.Pod{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: metav1.ObjectMeta{
				Name:              fmt.Sprintf("helm-guestbook-pod-extra-%d", i),
				Namespace:         "default",
				UID:               types.UID(fmt.Sprintf("extra-pod-%d", i)),
				ResourceVersion:   "123",
				CreationTimestamp: metav1.NewTime(testCreationTime),
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1",
					Kind:       "ReplicaSet",
					Name:       "helm-guestbook-rs",
				}},
			},
		})
	}

	objs := []runtime.Object{testPod1(), testPod2(), testRS(), testExtensionsRS(), testDeploy()}
	objs = append(objs, extraPods...)
	cluster := newCluster(t, objs...)
	require.NoError(t, cluster.EnsureSynced())

	// Empty owner-ref UIDs are resolved locally during traversal, not written to the cache.
	for _, key := range []kube.ResourceKey{
		kube.GetResourceKey(mustToUnstructured(testPod2())),
		getResourceKey(t, extraPods[0]),
	} {
		res := cluster.resources[key]
		require.NotNil(t, res)
		require.Len(t, res.OwnerRefs, 1)
		require.Empty(t, res.OwnerRefs[0].UID, "%s owner ref UID must remain empty in cache", key.Name)
	}

	// Different entry points all traverse the same namespace graph concurrently.
	startKeys := [][]kube.ResourceKey{
		{kube.GetResourceKey(mustToUnstructured(testDeploy()))},
		{kube.GetResourceKey(mustToUnstructured(testRS()))},
		{kube.GetResourceKey(mustToUnstructured(testPod2()))},
	}

	const (
		goroutines = 64
		iterations = 50
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := range goroutines {
		go func(worker int) {
			defer wg.Done()
			<-start
			keys := startKeys[worker%len(startKeys)]
			for range iterations {
				cluster.IterateHierarchyV2(keys, func(_ *Resource, _ map[kube.ResourceKey]*Resource) bool {
					return true
				})
			}
		}(i)
	}
	close(start)
	wg.Wait()
}

func testClusterParent() *corev1.Namespace {
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Namespace",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-cluster-parent",
			UID:             "cluster-parent-123",
			ResourceVersion: "123",
		},
	}
}

func testNamespacedChild() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "namespaced-child",
			Namespace:       "test-namespace",
			UID:             "namespaced-child-456",
			ResourceVersion: "123",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "test-cluster-parent",
				UID:        "cluster-parent-123",
			}},
		},
	}
}

func testClusterChild() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "rbac.authorization.k8s.io/v1",
			Kind:       "ClusterRole",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "cluster-child",
			UID:             "cluster-child-789",
			ResourceVersion: "123",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "test-cluster-parent",
				UID:        "cluster-parent-123",
			}},
		},
	}
}

func TestIterateHierarchyV2_ClusterScopedParent_FindsAllChildren(t *testing.T) {
	t.Parallel()
	// Test that cluster-scoped parents automatically find all their children (both cluster-scoped and namespaced)
	// This is the core behavior of the new implementation - cross-namespace relationships are always tracked
	cluster := newCluster(t, testClusterParent(), testNamespacedChild(), testClusterChild()).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}, {
		GroupKind:            schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"},
		GroupVersionResource: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	keys := []kube.ResourceKey{}
	cluster.IterateHierarchyV2(
		[]kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(testClusterParent()))},
		func(resource *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, resource.ResourceKey())
			return true
		},
	)

	// Should find the parent and all its children (both cluster-scoped and namespaced)
	expected := []kube.ResourceKey{
		kube.GetResourceKey(mustToUnstructured(testClusterParent())),
		kube.GetResourceKey(mustToUnstructured(testClusterChild())),
		kube.GetResourceKey(mustToUnstructured(testNamespacedChild())),
	}
	assert.ElementsMatch(t, expected, keys)
}

func TestIterateHierarchyV2_MultiLevelClusterScoped_FindsNamespacedGrandchildren(t *testing.T) {
	t.Parallel()
	// Test 3-level hierarchy: ClusterScoped -> ClusterScoped -> Namespaced
	// This test the scenario where:
	//   Provider (managed) -> ProviderRevision (dynamic) -> Deployment (namespaced)
	// The namespaced grandchildren should be found even when only the root is passed as a key.

	// Level 1: Cluster-scoped parent (like Provider - this is the "managed" resource)
	clusterParent := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Namespace",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "root-cluster-parent",
			UID:             "root-parent-uid",
			ResourceVersion: "1",
		},
	}

	// Level 2: Cluster-scoped intermediate (like ProviderRevision - dynamically created, NOT managed)
	clusterIntermediate := &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "rbac.authorization.k8s.io/v1",
			Kind:       "ClusterRole",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "intermediate-cluster-child",
			UID:             "intermediate-uid",
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "root-cluster-parent",
				UID:        "root-parent-uid",
			}},
		},
	}

	// Level 3: Namespaced grandchild (like Deployment owned by ProviderRevision)
	namespacedGrandchild := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "namespaced-grandchild",
			Namespace:       "some-namespace",
			UID:             "grandchild-uid",
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "rbac.authorization.k8s.io/v1",
				Kind:       "ClusterRole",
				Name:       "intermediate-cluster-child",
				UID:        "intermediate-uid",
			}},
		},
	}

	cluster := newCluster(t, clusterParent, clusterIntermediate, namespacedGrandchild).WithAPIResources([]kube.APIResourceInfo{
		{
			GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
			GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
			Meta:                 metav1.APIResource{Namespaced: false},
		},
		{
			GroupKind:            schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"},
			GroupVersionResource: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
			Meta:                 metav1.APIResource{Namespaced: false},
		},
	})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	// Only pass the root cluster-scoped parent as a key (simulating managed resources)
	// The intermediate and grandchild should be discovered through traversal
	keys := []kube.ResourceKey{}
	cluster.IterateHierarchyV2(
		[]kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(clusterParent))},
		func(resource *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, resource.ResourceKey())
			return true
		},
	)

	// Should find all 3 levels: parent, intermediate, AND the namespaced grandchild
	expected := []kube.ResourceKey{
		kube.GetResourceKey(mustToUnstructured(clusterParent)),
		kube.GetResourceKey(mustToUnstructured(clusterIntermediate)),
		kube.GetResourceKey(mustToUnstructured(namespacedGrandchild)), // This is the bug - currently NOT found
	}
	assert.ElementsMatch(t, expected, keys)
}

func TestIterateHierarchyV2_ClusterScopedParentOnly_InferredUID(t *testing.T) {
	t.Parallel()
	// Test that passing only a cluster-scoped parent finds children even with inferred UIDs.
	// This should never happen but we coded defensively for this case, and at worst it would link a child
	// to the wrong parent if there were multiple parents with the same name (i.e. deleted and recreated).
	namespacedChildNoUID := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "namespaced-child-no-uid",
			Namespace:       "test-namespace",
			UID:             "namespaced-child-789",
			ResourceVersion: "123",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "test-cluster-parent",
				// Note: No UID here - will need to be inferred
			}},
		},
	}

	cluster := newCluster(t, testClusterParent(), namespacedChildNoUID, testClusterChild()).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}, {
		GroupKind:            schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"},
		GroupVersionResource: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	keys := []kube.ResourceKey{}
	// Test with all namespaces - need to pass both cluster parent and namespaced children
	// as explicit keys to find them all
	cluster.IterateHierarchyV2(
		[]kube.ResourceKey{
			kube.GetResourceKey(mustToUnstructured(testClusterParent())),
			kube.GetResourceKey(mustToUnstructured(namespacedChildNoUID)),
		},
		func(resource *Resource, _ map[kube.ResourceKey]*Resource) bool {
			keys = append(keys, resource.ResourceKey())
			return true
		},
	)

	// Should find the parent and all its children, even with inferred UID
	assert.ElementsMatch(t, []kube.ResourceKey{
		kube.GetResourceKey(mustToUnstructured(testClusterParent())),
		kube.GetResourceKey(mustToUnstructured(namespacedChildNoUID)),
		kube.GetResourceKey(mustToUnstructured(testClusterChild())),
	}, keys)
}

func TestOrphanedChildrenCleanup(t *testing.T) {
	t.Parallel()
	// Test that parent-to-children index is properly cleaned up when resources are deleted
	clusterParent := testClusterParent()
	namespacedChild := testNamespacedChild()

	cluster := newCluster(t, clusterParent, namespacedChild).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	// Verify child is tracked in parentUIDToChildren index
	cluster.lock.RLock()
	childKey := kube.GetResourceKey(mustToUnstructured(namespacedChild))
	parentUID := clusterParent.GetUID()

	// Check that the child is in parentUIDToChildren
	children, ok := cluster.parentUIDToChildren[parentUID]
	require.True(t, ok, "parent should have entry in parentUIDToChildren")
	require.Contains(t, children, childKey, "child should be in parent's children list")
	cluster.lock.RUnlock()

	// Delete the child
	cluster.lock.Lock()
	cluster.onNodeRemoved(childKey)
	cluster.lock.Unlock()

	// Verify cleanup: child removed from parentUIDToChildren
	cluster.lock.RLock()
	children, ok = cluster.parentUIDToChildren[parentUID]
	if ok {
		assert.NotContains(t, children, childKey, "child should be removed from parent's children list")
	}
	cluster.lock.RUnlock()

	// Re-add the child and verify it re-populates correctly
	cluster.lock.Lock()
	cluster.setNode(cluster.newResource(mustToUnstructured(namespacedChild)))
	cluster.lock.Unlock()

	cluster.lock.RLock()
	children, ok = cluster.parentUIDToChildren[parentUID]
	require.True(t, ok, "parent should be back in parentUIDToChildren")
	require.Contains(t, children, childKey, "child should be back in parent's children list")
	cluster.lock.RUnlock()
}

func TestOrphanedChildrenIndex_OwnerRefLifecycle(t *testing.T) {
	t.Parallel()
	// Test realistic scenarios of owner references being added and removed
	clusterParent := testClusterParent()

	// Start with a child that has NO owner reference
	childNoOwner := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "child-no-owner",
			Namespace:       "test-namespace",
			UID:             "child-uid-123",
			ResourceVersion: "1",
			// No OwnerReferences
		},
	}

	cluster := newCluster(t, clusterParent, childNoOwner).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	childKey := kube.GetResourceKey(mustToUnstructured(childNoOwner))
	parentUID := clusterParent.GetUID()

	// Verify child is NOT tracked initially (no owner ref)
	cluster.lock.RLock()
	children, ok := cluster.parentUIDToChildren[parentUID]
	if ok {
		assert.NotContains(t, children, childKey, "child without owner ref should not be in parentUIDToChildren")
	}
	cluster.lock.RUnlock()

	// Simulate controller adding owner reference (e.g., adoption)
	childWithOwner := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "child-no-owner",
			Namespace:       "test-namespace",
			UID:             "child-uid-123",
			ResourceVersion: "2",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "test-cluster-parent",
				UID:        "cluster-parent-123",
			}},
		},
	}

	cluster.lock.Lock()
	cluster.setNode(cluster.newResource(mustToUnstructured(childWithOwner)))
	cluster.lock.Unlock()

	// Verify child is NOW tracked (owner ref added)
	cluster.lock.RLock()
	children, ok = cluster.parentUIDToChildren[parentUID]
	require.True(t, ok, "parent should have entry in parentUIDToChildren after adding owner ref")
	require.Contains(t, children, childKey, "child should be in parent's children list after adding owner ref")
	cluster.lock.RUnlock()

	// Simulate removing owner reference (e.g., parent deletion with orphanDependents: true)
	childWithoutOwnerAgain := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "child-no-owner",
			Namespace:       "test-namespace",
			UID:             "child-uid-123",
			ResourceVersion: "3",
			// OwnerReferences removed
		},
	}

	cluster.lock.Lock()
	cluster.setNode(cluster.newResource(mustToUnstructured(childWithoutOwnerAgain)))
	cluster.lock.Unlock()

	// Verify child is NO LONGER tracked (owner ref removed)
	cluster.lock.RLock()
	children, ok = cluster.parentUIDToChildren[parentUID]
	if ok {
		assert.NotContains(t, children, childKey, "child should be removed from parentUIDToChildren after removing owner ref")
	}
	cluster.lock.RUnlock()

	// Verify empty entry cleanup: parent entry should be cleaned up if it has no children
	cluster.lock.RLock()
	children, ok = cluster.parentUIDToChildren[parentUID]
	if ok {
		assert.Empty(t, children, "parent's children list should be empty or cleaned up")
	}
	cluster.lock.RUnlock()
}

// Test_watchEvents_Deadlock validates that starting watches will not create a deadlock
// caused by using improper locking in various callback methods when there is a high load on the
// system.
func Test_watchEvents_Deadlock(t *testing.T) {
	// deadlock lock is used to simulate a user function calling the cluster cache while holding a lock
	// and using this lock in callbacks such as OnPopulateResourceInfoHandler.
	deadlock := sync.RWMutex{}

	hasDeadlock := false
	res1 := testPod1()
	res2 := testRS()

	cluster := newClusterWithOptions(t, []UpdateSettingsFunc{
		// Set low blocking semaphore
		SetListSemaphore(semaphore.NewWeighted(1)),
		// Resync watches often to use the semaphore and trigger the rate limiting behavior
		SetResyncTimeout(500 * time.Millisecond),
		// Use new resource handler to run code in the list callbacks
		SetPopulateResourceInfoHandler(func(un *unstructured.Unstructured, _ bool) (info any, cacheManifest bool) {
			if un.GroupVersionKind().GroupKind() == res1.GroupVersionKind().GroupKind() ||
				un.GroupVersionKind().GroupKind() == res2.GroupVersionKind().GroupKind() {
				// Create a bottleneck for resources holding the semaphore
				time.Sleep(2 * time.Second)
			}

			//// Uncommenting the following code will simulate a different deadlock on purpose caused by
			//// client code holding a lock and trying to acquire the same lock in the event callback.
			//// It provides an easy way to validate if the test detect deadlocks as expected.
			//// If the test fails with this code commented, a deadlock do exist in the codebase.
			// deadlock.RLock()
			// defer deadlock.RUnlock()

			return
		}),
	}, res1, res2, testDeploy())
	defer func() {
		// Invalidate() is a blocking method and cannot be called safely in case of deadlock
		if !hasDeadlock {
			cluster.Invalidate()
		}
	}()

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	for i := range 2 {
		done := make(chan bool, 1)
		go func() {
			// Stop the watches, so startMissingWatches will restart them
			cluster.stopWatching(res1.GroupVersionKind().GroupKind(), res1.Namespace)
			cluster.stopWatching(res2.GroupVersionKind().GroupKind(), res2.Namespace)

			// calling startMissingWatches to simulate that a CRD event was received
			// TODO: how to simulate real watch events and test the full watchEvents function?
			err = runSynced(&cluster.lock, func() error {
				deadlock.Lock()
				defer deadlock.Unlock()
				return cluster.startMissingWatches()
			})
			require.NoError(t, err)
			done <- true
		}()
		select {
		case v := <-done:
			require.True(t, v)
		case <-time.After(10 * time.Second):
			hasDeadlock = true
			t.Errorf("timeout reached on attempt %d. It is possible that a deadlock occurred", i)
			// Tip: to debug the deadlock, increase the timer to a value higher than X in "go test -timeout X"
			// This will make the test panic with the goroutines information
			t.FailNow()
		}
	}
}

// Regression: startMissingWatches panicked on the nil apisMeta left by Invalidate.
// It must also start no watches, since nothing may sync or cancel them later.
func TestStartMissingWatches_DoesNothingAfterInvalidate(t *testing.T) {
	cluster := newCluster(t)
	cluster.lock.Lock()
	defer cluster.lock.Unlock()
	cluster.apisMeta = nil

	require.NotPanics(t, func() { require.NoError(t, cluster.startMissingWatches()) })
	assert.Nil(t, cluster.apisMeta)
}

// Regression: a partial discovery that omits a watched kind dropped it from
// namespacedResources while its watch kept running.
func TestStartMissingWatches_KeepsScopeOfWatchedKindsOmittedByDiscovery(t *testing.T) {
	cluster := newCluster(t)
	require.NoError(t, cluster.EnsureSynced())
	podGK := schema.GroupKind{Kind: "Pod"}
	namespaced, err := cluster.IsNamespaced(podGK)
	require.NoError(t, err)
	require.True(t, namespaced)

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	partial := slices.DeleteFunc(slices.Clone(mock.APIResources), func(api kube.APIResourceInfo) bool {
		return api.GroupKind == podGK
	})
	mock.WithGetAPIResourcesFunc(func(*rest.Config, bool, kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		return partial, nil
	})

	require.NoError(t, runSynced(&cluster.lock, cluster.startMissingWatches))

	namespaced, err = cluster.IsNamespaced(podGK)
	require.NoError(t, err)
	assert.True(t, namespaced)
}

// A scope reported by discovery must survive a later partial discovery that
// omits the kind, instead of the scope the watch was started with.
func TestStartMissingWatches_KeepsLatestScopeOmittedByDiscovery(t *testing.T) {
	cluster := newCluster(t)
	require.NoError(t, cluster.EnsureSynced())
	podGK := schema.GroupKind{Kind: "Pod"}
	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	base := slices.Clone(mock.APIResources)
	clusterScoped := slices.Clone(base)
	for i := range clusterScoped {
		if clusterScoped[i].GroupKind == podGK {
			clusterScoped[i].Meta.Namespaced = false
		}
	}
	withoutPod := slices.DeleteFunc(slices.Clone(base), func(api kube.APIResourceInfo) bool {
		return api.GroupKind == podGK
	})
	discovered := clusterScoped
	mock.WithGetAPIResourcesFunc(func(*rest.Config, bool, kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		return discovered, nil
	})

	require.NoError(t, runSynced(&cluster.lock, cluster.startMissingWatches))
	discovered = withoutPod
	require.NoError(t, runSynced(&cluster.lock, cluster.startMissingWatches))

	namespaced, err := cluster.IsNamespaced(podGK)
	require.NoError(t, err)
	assert.False(t, namespaced)
}

// A watch whose permission check fails under RespectRbacStrict didn't start:
// startMissingWatches must not leave it in apisMeta, or the kind is skipped by
// later attempts and by the GET fallback of GetManagedLiveObjs.
func TestStartMissingWatches_PermissionCheckErrorLeavesNoWatch(t *testing.T) {
	cronTabGroup := testCRD().Spec.Group
	cronTabAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: cronTabGroup, Kind: "CronTab"},
		GroupVersionResource: schema.GroupVersionResource{Group: cronTabGroup, Version: "v1", Resource: "crontabs"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}
	cluster := newClusterWithOptions(t, []UpdateSettingsFunc{SetRespectRBAC(RespectRbacStrict)}, testCronTab())
	t.Cleanup(func() { cluster.Invalidate() })
	require.NoError(t, cluster.EnsureSynced())

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	mock.APIResources = append(slices.Clone(mock.APIResources), cronTabAPI)
	mock.DynamicClient.(*fake.FakeDynamicClient).PrependReactor("list", "crontabs", func(testcore.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(cronTabAPI.GroupVersionResource.GroupResource(), "", errors.New("forbidden"))
	})
	// The SelfSubjectAccessReview fails.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	cluster.lock.Lock()
	defer cluster.lock.Unlock()
	cluster.config = &rest.Config{Host: server.URL}
	require.ErrorContains(t, cluster.startMissingWatches(), "failed to check permissions")
	assert.NotContains(t, cluster.apisMeta, cronTabAPI.GroupKind)
}

// When RBAC forbids listing a new kind in one of the managed namespaces,
// startMissingWatches must skip the kind without leaving a watch running in
// another namespace: its cancel func would be lost with the apisMeta entry.
func TestStartMissingWatches_RestrictedNamespaceLeavesNoWatch(t *testing.T) {
	cronTabGroup := testCRD().Spec.Group
	cronTabAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: cronTabGroup, Kind: "CronTab"},
		GroupVersionResource: schema.GroupVersionResource{Group: cronTabGroup, Version: "v1", Resource: "crontabs"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}
	cronTab := func(ns string) *unstructured.Unstructured {
		return strToUnstructured(fmt.Sprintf(`
apiVersion: stable.example.com/v1
kind: CronTab
metadata:
  name: test-crontab
  namespace: %s
  resourceVersion: "1"`, ns))
	}
	for _, denied := range []string{"ns1", "ns2"} {
		t.Run("denied in "+denied, func(t *testing.T) {
			cluster := newClusterWithOptions(t, []UpdateSettingsFunc{
				SetNamespaces([]string{"ns1", "ns2"}),
				SetRespectRBAC(RespectRbacNormal),
			}, cronTab("ns1"), cronTab("ns2"))
			t.Cleanup(func() { cluster.Invalidate() })
			require.NoError(t, cluster.EnsureSynced())

			mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
			mock.APIResources = append(slices.Clone(mock.APIResources), cronTabAPI)
			client := mock.DynamicClient.(*fake.FakeDynamicClient)
			client.PrependReactor("list", "crontabs", func(action testcore.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() != denied {
					return false, nil, nil
				}
				return true, nil, apierrors.NewForbidden(cronTabAPI.GroupVersionResource.GroupResource(), "", errors.New("forbidden"))
			})
			var watchersMu sync.Mutex
			var watchers []*watch.FakeWatcher
			client.PrependWatchReactor("crontabs", func(testcore.Action) (bool, watch.Interface, error) {
				w := watch.NewFake()
				watchersMu.Lock()
				watchers = append(watchers, w)
				watchersMu.Unlock()
				return true, w, nil
			})
			client.ClearActions()

			require.NoError(t, runSynced(&cluster.lock, cluster.startMissingWatches))

			cluster.lock.RLock()
			assert.NotContains(t, cluster.apisMeta, cronTabAPI.GroupKind)
			for key := range cluster.resources {
				assert.NotEqual(t, "CronTab", key.Kind, "%s is cached without a watch", key)
			}
			cluster.lock.RUnlock()
			_, err := cluster.IsNamespaced(cronTabAPI.GroupKind)
			require.Error(t, err)
			for _, action := range client.Actions() {
				if action.GetResource().Resource == "crontabs" && action.GetVerb() == "list" {
					assert.LessOrEqual(t, action.GetNamespace(), denied, "listed %s after the denial", action.GetNamespace())
				}
			}
			assert.Eventually(t, func() bool {
				watchersMu.Lock()
				defer watchersMu.Unlock()
				for _, w := range watchers {
					if !w.IsStopped() {
						return false
					}
				}
				return true
			}, 5*time.Second, 50*time.Millisecond, "a CronTab watch is still running")
		})
	}
}

// Regression: stopWatching left the GroupKind in namespacedResources.
func TestStopWatching_RemovesNamespacedResourcesEntry(t *testing.T) {
	pod := testPod1()
	gk := pod.GroupVersionKind().GroupKind()
	cluster := newCluster(t, pod)
	require.NoError(t, cluster.EnsureSynced())
	_, err := cluster.IsNamespaced(gk)
	require.NoError(t, err)
	before := cluster.loadNamespacedResources() // as a concurrent IsNamespaced might hold it

	cluster.stopWatching(gk, pod.Namespace)

	_, err = cluster.IsNamespaced(gk)
	assert.True(t, apierrors.IsNotFound(err), "got %v", err)
	assert.Contains(t, before, gk, "the published map must be replaced, not edited in place")
}

// Regression: sync filled the published namespacedResources map in place while
// IsNamespaced read it without the lock. Run with -race.
func TestIsNamespaced_ConcurrentWithResync(t *testing.T) {
	pod := testPod1()
	gk := pod.GroupVersionKind().GroupKind()
	cluster := newCluster(t, pod)
	require.NoError(t, cluster.EnsureSynced())

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				_, _ = cluster.IsNamespaced(gk)
			}
		}
	})
	cluster.Invalidate()
	require.NoError(t, cluster.EnsureSynced())
	close(done)
	wg.Wait()

	namespaced, err := cluster.IsNamespaced(gk)
	require.NoError(t, err)
	assert.True(t, namespaced)
}

// Regression: sync and CRD events wrote these fields while their getters read
// them without the lock. Run with -race.
func TestDiscoveryGetters_ConcurrentWithResync(t *testing.T) {
	crdInfo := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: "example.com", Kind: "Widget"},
		GroupVersionResource: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"},
	}
	getters := map[string]func(c *clusterCache){
		"GetServerVersion": func(c *clusterCache) { _ = c.GetServerVersion() },
		"GetAPIResources": func(c *clusterCache) {
			for _, r := range c.GetAPIResources() {
				_ = r.GroupKind
			}
		},
		"NewOpenAPISchemaResolver": func(c *clusterCache) { _ = c.NewOpenAPISchemaResolver() },
		"GetClusterInfo":           func(c *clusterCache) { _ = c.GetClusterInfo() },
	}
	for name, get := range getters {
		t.Run(name, func(t *testing.T) {
			cluster := newCluster(t, testPod1())
			require.NoError(t, cluster.EnsureSynced())

			done := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				for {
					select {
					case <-done:
						return
					default:
						get(cluster)
					}
				}
			})
			cluster.Invalidate(SetConfig(&rest.Config{Host: "https://other"}))
			require.NoError(t, cluster.EnsureSynced())
			// As the CRD watch does.
			require.NoError(t, runSynced(&cluster.lock, func() error {
				cluster.appendAPIResource(crdInfo)
				return nil
			}))
			require.NoError(t, runSynced(&cluster.lock, func() error {
				cluster.deleteAPIResource(cluster.GetAPIResources()[0])
				return nil
			}))
			close(done)
			wg.Wait()

			assert.NotEmpty(t, cluster.GetAPIResources())
		})
	}
}

func TestCRDVersionsToAPIResources(t *testing.T) {
	crd := func(extraSpec map[string]any) *unstructured.Unstructured {
		spec := map[string]any{
			"group":    "example.com",
			"names":    map[string]any{"kind": "Dummy", "plural": "dummies", "singular": "dummy"},
			"scope":    "Namespaced",
			"versions": []any{map[string]any{"name": "v1", "served": true, "storage": true}},
		}
		maps.Copy(spec, extraSpec)
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1",
			"kind":       "CustomResourceDefinition",
			"metadata":   map[string]any{"name": "dummies.example.com"},
			"spec":       spec,
		}}
	}
	cluster := newCluster(t)

	resources, err := cluster.crdVersionsToAPIResources(crd(nil), false)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	assert.Equal(t, "Dummy.example.com", resources[0].GroupKind.String())

	// spec.versions decodes before the bad field, so a partial result is possible.
	resources, err = cluster.crdVersionsToAPIResources(crd(map[string]any{"preserveUnknownFields": "not-a-bool"}), false)
	require.Error(t, err)
	assert.Nil(t, resources)

	// servedOnly skips the versions the cluster doesn't serve.
	mixed := crd(map[string]any{"versions": []any{
		map[string]any{"name": "v1alpha1", "served": false, "storage": false},
		map[string]any{"name": "v1", "served": true, "storage": true},
	}})
	versions := func(resources []kube.APIResourceInfo) []string {
		var vs []string
		for _, r := range resources {
			vs = append(vs, r.GroupVersionResource.Version)
		}
		return vs
	}
	resources, err = cluster.crdVersionsToAPIResources(mixed, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1"}, versions(resources))
	resources, err = cluster.crdVersionsToAPIResources(mixed, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1alpha1", "v1"}, versions(resources))
}

// lockProbe arms kubectl hooks on cluster that record whether c.lock is held
// when GetAPIResources (startMissingWatches) runs. Arm it after EnsureSynced,
// since sync calls it too.
type lockProbe struct {
	held, notHeld atomic.Int32
}

func armLockProbe(cluster *clusterCache) *lockProbe {
	p := &lockProbe{}
	record := func() {
		if cluster.lock.TryLock() {
			cluster.lock.Unlock()
			p.notHeld.Add(1)
			return
		}
		p.held.Add(1)
	}
	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	apis := mock.APIResources
	mock.WithGetAPIResourcesFunc(func(*rest.Config, bool, kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		record()
		return apis, nil
	})
	return p
}

func (p *lockProbe) assertHeld(t *testing.T, calls int32) {
	t.Helper()
	assert.Equal(t, calls, p.held.Load(), "kubectl calls made with c.lock held")
	assert.Zero(t, p.notHeld.Load(), "kubectl calls made without c.lock")
}

// TestHandleCRDEvent_LockContract checks that handleCRDEvent, called without
// c.lock, holds the lock during startMissingWatches and that the callee
// doesn't take it again: the non-reentrant lock would
// deadlock and the test would time out.
func TestHandleCRDEvent_LockContract(t *testing.T) {
	t.Parallel()
	// Not newCluster: its cleanup calls Invalidate, which would wait forever on
	// the lock a deadlocked handleCRDEvent still holds.
	cluster := newClusterWithOptions(t, nil)
	deadlocked := false
	t.Cleanup(func() {
		if !deadlocked {
			cluster.Invalidate()
		}
	})
	require.NoError(t, cluster.EnsureSynced())
	probe := armLockProbe(cluster)

	crd := strToUnstructured(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: dummies.example.com
spec:
  group: example.com
  scope: Namespaced
  names:
    kind: Dummy
    plural: dummies
    singular: dummy
  versions:
  - name: v1`)
	require.True(t, kube.IsCRD(crd), "sanity: the fixture must be recognised as a CRD")

	// All three event types take the same locking path as the watch loop.
	for _, event := range []watch.EventType{watch.Added, watch.Modified, watch.Deleted} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			cluster.handleCRDEvent(watchEngineOf(cluster), event, crd)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			deadlocked = true
			t.Fatalf("handleCRDEvent(%s) did not return; store.lock is likely acquired twice", event)
		}
	}
	// Added and Modified: startMissingWatches. Deleted: nothing.
	probe.assertHeld(t, 2)

	for _, api := range cluster.GetAPIResources() {
		assert.NotEqual(t, "Dummy", api.GroupKind.Kind, "the deleted CRD must not remain in apiResources")
	}
}

// TestReconcileAPIServiceWatches_LockContract checks that
// reconcileAPIServiceWatches, called without c.lock, holds the lock during
// startMissingWatches without taking it twice.
func TestReconcileAPIServiceWatches_LockContract(t *testing.T) {
	t.Parallel()
	// Not newCluster, for the same reason as TestHandleCRDEvent_LockContract.
	cluster := newClusterWithOptions(t, nil)
	deadlocked := false
	t.Cleanup(func() {
		if !deadlocked {
			cluster.Invalidate()
		}
	})
	require.NoError(t, cluster.EnsureSynced())
	probe := armLockProbe(cluster)

	done := make(chan struct{})
	go func() {
		defer close(done)
		// waitForGroup=false reconciles once, without the backoff.
		cluster.reconcileAPIServiceWatches(watchEngineOf(cluster), "example.com", false)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		deadlocked = true
		t.Fatal("reconcileAPIServiceWatches did not return; store.lock is likely acquired twice")
	}
	probe.assertHeld(t, 1)
}

// The cache must not load OpenAPI schemas itself: resolvers are created on
// demand and use the current rest config.
func TestNewOpenAPISchemaResolver(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, testPod1())
	var configs []*rest.Config
	cluster.kubectl.(*kubetest.MockKubectlCmd).WithOpenAPISchemaResolverFunc(func(config *rest.Config) kube.OpenAPISchemaResolver {
		configs = append(configs, config)
		return (&kubetest.FakeOpenAPIClient{}).NewOpenAPISchemaResolver()
	})
	require.NoError(t, cluster.EnsureSynced())
	crd := strToUnstructured(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: dummies.example.com
spec:
  group: example.com
  scope: Namespaced
  names: {kind: Dummy, plural: dummies, singular: dummy}
  versions:
  - name: v1`)
	for _, event := range []watch.EventType{watch.Added, watch.Modified, watch.Deleted} {
		cluster.handleCRDEvent(watchEngineOf(cluster), event, crd)
	}
	cluster.reconcileAPIServiceWatches(watchEngineOf(cluster), "example.com", false)
	assert.Empty(t, configs, "sync and API events must not create schema resolvers")

	require.NotNil(t, cluster.NewOpenAPISchemaResolver())
	newConfig := &rest.Config{Host: "https://new"}
	cluster.Invalidate(SetConfig(newConfig))
	require.NotNil(t, cluster.NewOpenAPISchemaResolver())
	require.Len(t, configs, 2)
	assert.Same(t, newConfig, configs[1])
}

// TestHandleCRDRelist_LockContract checks that handleCRDRelist, called without
// c.lock, holds the lock during mergeDiscoveredAPIResources and
// startMissingWatches without taking it twice.
func TestHandleCRDRelist_LockContract(t *testing.T) {
	t.Parallel()
	// Not newCluster, for the same reason as TestHandleCRDEvent_LockContract.
	cluster := newClusterWithOptions(t, nil)
	deadlocked := false
	t.Cleanup(func() {
		if !deadlocked {
			cluster.Invalidate()
		}
	})
	require.NoError(t, cluster.EnsureSynced())
	probe := armLockProbe(cluster)

	done := make(chan struct{})
	go func() {
		defer close(done)
		cluster.handleCRDRelist(watchEngineOf(cluster))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		deadlocked = true
		t.Fatal("handleCRDRelist did not return; store.lock is likely acquired twice")
	}
	// GetAPIResources for mergeDiscoveredAPIResources and startMissingWatches.
	probe.assertHeld(t, 2)
}

func TestMergeDiscoveredAPIResources(t *testing.T) {
	t.Parallel()
	apiResource := func(group, kind, version string) kube.APIResourceInfo {
		return kube.APIResourceInfo{
			GroupKind:            schema.GroupKind{Group: group, Kind: kind},
			GroupVersionResource: schema.GroupVersionResource{Group: group, Version: version, Resource: strings.ToLower(kind) + "s"},
		}
	}
	cluster := newCluster(t)
	// Known from an Added CRD event, not served by discovery yet.
	fromEvent := apiResource("example.com", "Dummy", "v1")
	existing := []kube.APIResourceInfo{apiResource("", "Pod", "v1"), fromEvent}
	cluster.apiResources.Store(&existing)
	cluster.kubectl.(*kubetest.MockKubectlCmd).APIResources = []kube.APIResourceInfo{
		apiResource("", "Pod", "v1"),
		apiResource("stable.example.com", "CronTab", "v1"),
		apiResource("stable.example.com", "CronTab", "v2"),
	}

	var added []kube.APIResourceInfo
	require.NoError(t, runSynced(&cluster.lock, func() (err error) {
		added, err = cluster.mergeDiscoveredAPIResources()
		return err
	}))

	assert.ElementsMatch(t, []kube.APIResourceInfo{
		apiResource("stable.example.com", "CronTab", "v1"),
		apiResource("stable.example.com", "CronTab", "v2"),
	}, added)
	assert.ElementsMatch(t, []kube.APIResourceInfo{
		apiResource("", "Pod", "v1"),
		fromEvent,
		apiResource("stable.example.com", "CronTab", "v1"),
		apiResource("stable.example.com", "CronTab", "v2"),
	}, cluster.GetAPIResources())
	assert.Len(t, existing, 2, "the previously published slice must not be modified")
}

// TestHandleCRDRelist_DiscoveryError checks that when discovery keeps failing
// after a re-list, handleCRDRelist gives up after its bounded retries, so the
// CRD watch still opens, and keeps the apiResources already published.
func TestHandleCRDRelist_DiscoveryError(t *testing.T) {
	t.Parallel()
	cluster := newClusterWithOptions(t, nil)
	t.Cleanup(func() {
		cluster.Invalidate()
	})
	require.NoError(t, cluster.EnsureSynced())
	before := cluster.GetAPIResources()
	require.NotEmpty(t, before)

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	mock.WithGetAPIResourcesFunc(func(*rest.Config, bool, kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		return nil, errors.New("discovery unavailable")
	})

	require.Error(t, runSynced(&cluster.lock, func() error {
		_, err := cluster.mergeDiscoveredAPIResources()
		return err
	}))
	cluster.handleCRDRelist(watchEngineOf(cluster))

	assert.Equal(t, before, cluster.GetAPIResources())
}

// TestHandleCRDRelist_PublishesEveryWatchedKind covers a CRD that becomes
// served between the two discovery calls of handleCRDRelist: every kind that
// gets a watch must also be in apiResources, and CronTab must get a watch.
func TestHandleCRDRelist_PublishesEveryWatchedKind(t *testing.T) {
	t.Parallel()
	cronTabGroup := testCRD().Spec.Group
	cronTabAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: cronTabGroup, Kind: "CronTab"},
		GroupVersionResource: schema.GroupVersionResource{Group: cronTabGroup, Version: "v1", Resource: "crontabs"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}
	// testCronTab registers CronTab in the fake dynamic client, so its watch can start.
	cluster := newClusterWithOptions(t, nil, testCronTab())
	t.Cleanup(func() { cluster.Invalidate() })
	require.NoError(t, cluster.EnsureSynced())

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	baseAPIs := slices.Clone(mock.APIResources)
	var calls atomic.Int32
	// CronTab is served from the second discovery call on.
	mock.WithGetAPIResourcesFunc(func(*rest.Config, bool, kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		if calls.Add(1) >= 2 {
			return append(slices.Clone(baseAPIs), cronTabAPI), nil
		}
		return slices.Clone(baseAPIs), nil
	})

	cluster.handleCRDRelist(watchEngineOf(cluster))

	// Round 1 publishes CronTab without a watch, round 2 starts it.
	assert.Equal(t, int32(4), calls.Load(), "handleCRDRelist must run two rounds of discovery")
	published := map[schema.GroupKind]bool{}
	for _, api := range cluster.GetAPIResources() {
		published[api.GroupKind] = true
	}
	cluster.lock.Lock()
	defer cluster.lock.Unlock()
	for gk := range cluster.apisMeta {
		assert.True(t, published[gk], "%s is watched but missing from apiResources", gk)
	}
	assert.Contains(t, cluster.apisMeta, cronTabAPI.GroupKind, "CronTab is published but not watched")
}

// TestHandleCRDRelist_RetriesFailedWatchStart covers a watch that fails to
// start during a re-list for a kind already in apiResources: the merge adds
// nothing, so handleCRDRelist must retry the watch start itself.
func TestHandleCRDRelist_RetriesFailedWatchStart(t *testing.T) {
	t.Parallel()
	cronTabGroup := testCRD().Spec.Group
	cronTabAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: cronTabGroup, Kind: "CronTab"},
		GroupVersionResource: schema.GroupVersionResource{Group: cronTabGroup, Version: "v1", Resource: "crontabs"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}
	cluster := newClusterWithOptions(t, nil, testCronTab())
	t.Cleanup(func() { cluster.Invalidate() })
	require.NoError(t, cluster.EnsureSynced())

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	apis := append(slices.Clone(mock.APIResources), cronTabAPI)
	// Already published, as from an Added CRD event.
	published := slices.Clone(apis)
	cluster.apiResources.Store(&published)
	var failStart atomic.Bool
	failStart.Store(true)
	mock.WithGetAPIResourcesFunc(func(_ *rest.Config, preferred bool, _ kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		// Only startMissingWatches asks for preferred versions.
		if preferred && failStart.CompareAndSwap(true, false) {
			return nil, errors.New("discovery unavailable")
		}
		return slices.Clone(apis), nil
	})

	cluster.handleCRDRelist(watchEngineOf(cluster))

	assert.False(t, failStart.Load(), "sanity: the first watch start must have failed")
	cluster.lock.RLock()
	defer cluster.lock.RUnlock()
	assert.Contains(t, cluster.apisMeta, cronTabAPI.GroupKind, "the failed watch start must be retried")
}

// TestHandleCRDEvent_ModifiedAddsMissingAPIResource covers a CRD re-listed
// before discovery served it: the re-list merge skips it, and the next watch
// only delivers Modified events for it. Its kind must still reach apiResources,
// once.
func TestHandleCRDEvent_ModifiedAddsMissingAPIResource(t *testing.T) {
	t.Parallel()
	cluster := newClusterWithOptions(t, nil)
	t.Cleanup(func() {
		cluster.Invalidate()
	})
	require.NoError(t, cluster.EnsureSynced())

	crd := strToUnstructured(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: dummies.example.com
spec:
  group: example.com
  scope: Namespaced
  names:
    kind: Dummy
    plural: dummies
    singular: dummy
  versions:
  - name: v1
    served: true
    storage: true`)
	countDummy := func() int {
		n := 0
		for _, api := range cluster.GetAPIResources() {
			if api.GroupKind == (schema.GroupKind{Group: "example.com", Kind: "Dummy"}) && api.GroupVersionResource.Version == "v1" {
				n++
			}
		}
		return n
	}
	require.Zero(t, countDummy())

	cluster.handleCRDEvent(watchEngineOf(cluster), watch.Modified, crd)
	assert.Equal(t, 1, countDummy())

	cluster.handleCRDEvent(watchEngineOf(cluster), watch.Modified, crd)
	assert.Equal(t, 1, countDummy(), "a repeated Modified event must not duplicate the API resource")
}

// TestHandleCRDEvent_SkipsUnservedVersions checks that Added and Modified
// events only publish the CRD versions the cluster serves, and that Deleted
// removes every version, including one published before it stopped being
// served and one the final spec no longer lists.
func TestHandleCRDEvent_SkipsUnservedVersions(t *testing.T) {
	t.Parallel()
	crd := strToUnstructured(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: dummies.example.com
spec:
  group: example.com
  scope: Namespaced
  names:
    kind: Dummy
    plural: dummies
    singular: dummy
  versions:
  - name: v1alpha1
    served: false
    storage: false
  - name: v1
    served: true
    storage: true`)
	dummyVersions := func(cluster *clusterCache) []string {
		var vs []string
		for _, api := range cluster.GetAPIResources() {
			if api.GroupKind == (schema.GroupKind{Group: "example.com", Kind: "Dummy"}) {
				vs = append(vs, api.GroupVersionResource.Version)
			}
		}
		return vs
	}

	for _, event := range []watch.EventType{watch.Added, watch.Modified} {
		t.Run(string(event), func(t *testing.T) {
			t.Parallel()
			cluster := newClusterWithOptions(t, nil)
			t.Cleanup(func() {
				cluster.Invalidate()
			})
			require.NoError(t, cluster.EnsureSynced())

			cluster.handleCRDEvent(watchEngineOf(cluster), event, crd)
			assert.Equal(t, []string{"v1"}, dummyVersions(cluster))
		})
	}

	t.Run(string(watch.Deleted), func(t *testing.T) {
		t.Parallel()
		cluster := newClusterWithOptions(t, nil)
		t.Cleanup(func() {
			cluster.Invalidate()
		})
		require.NoError(t, cluster.EnsureSynced())
		all, err := cluster.crdVersionsToAPIResources(crd, false)
		require.NoError(t, err)
		// Published by an earlier event, then dropped from the spec.
		dropped := all[0]
		dropped.GroupVersionResource.Version = "v1beta1"
		all = append(all, dropped)
		require.NoError(t, runSynced(&cluster.lock, func() error {
			for i := range all {
				cluster.appendAPIResource(all[i])
			}
			return nil
		}))
		require.ElementsMatch(t, []string{"v1alpha1", "v1beta1", "v1"}, dummyVersions(cluster))

		cluster.handleCRDEvent(watchEngineOf(cluster), watch.Deleted, crd)
		assert.Empty(t, dummyVersions(cluster))
	})
}

// TestWatchEvents_CRDRelistAddsMissedAPIResources reproduces a CRD whose Added
// event is never processed: the CRD watch delivers nothing, so the CRD only
// shows up when the watch resync re-lists CRDs. Its kind must still reach
// apiResources (and so Helm's --api-versions) without a full sync.
func TestWatchEvents_CRDRelistAddsMissedAPIResources(t *testing.T) {
	t.Parallel()
	crdAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: "apiextensions.k8s.io", Kind: kube.CustomResourceDefinitionKind},
		GroupVersionResource: schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}
	cronTabGroup := testCRD().Spec.Group
	cronTabAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: cronTabGroup, Kind: "CronTab"},
		GroupVersionResource: schema.GroupVersionResource{Group: cronTabGroup, Version: "v1", Resource: "crontabs"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}
	// Unstructured, so the fake dynamic client can list apiextensions.k8s.io/v1
	// (testCRD() only registers the internal version).
	cronTabCRD := strToUnstructured(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: crontabs.stable.example.com
  resourceVersion: "1"
spec:
  group: stable.example.com
  scope: Namespaced
  names:
    kind: CronTab
    plural: crontabs
    singular: crontab
  versions:
  - name: v1
    served: true
    storage: true`)
	cluster := newClusterWithOptions(t, []UpdateSettingsFunc{SetWatchResyncTimeout(100 * time.Millisecond)}, cronTabCRD, testCronTab())
	t.Cleanup(func() { cluster.Invalidate() })

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	baseAPIs := append(slices.Clone(mock.APIResources), crdAPI)
	var cronTabServed atomic.Bool
	mock.WithGetAPIResourcesFunc(func(*rest.Config, bool, kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		if cronTabServed.Load() {
			return append(slices.Clone(baseAPIs), cronTabAPI), nil
		}
		return slices.Clone(baseAPIs), nil
	})
	// The CRD watch never delivers an event, as if the CronTab CRD's Added
	// event had been dropped when the previous watch stopped.
	mock.DynamicClient.(*fake.FakeDynamicClient).PrependWatchReactor("customresourcedefinitions", func(testcore.Action) (bool, watch.Interface, error) {
		return true, watch.NewFake(), nil
	})

	require.NoError(t, cluster.EnsureSynced())
	hasCronTab := func() bool {
		return slices.ContainsFunc(cluster.GetAPIResources(), func(r kube.APIResourceInfo) bool {
			return r.GroupKind == cronTabAPI.GroupKind
		})
	}
	require.False(t, hasCronTab(), "sanity: CronTab must not be served before the CRD is established")

	// The CronTab CRD is now served, but no CRD event reports it.
	cronTabServed.Store(true)

	assert.Eventually(t, hasCronTab, 5*time.Second, 50*time.Millisecond,
		"CronTab must reach apiResources once the CRD watch re-lists CRDs")
}

// TestWatchEvents_CRDRelistRetriesFailedMerge covers a re-list whose API
// resource merge fails once: the merge must be retried, instead of watching on
// with the CRD's kind missing from apiResources.
func TestWatchEvents_CRDRelistRetriesFailedMerge(t *testing.T) {
	t.Parallel()
	crdAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: "apiextensions.k8s.io", Kind: kube.CustomResourceDefinitionKind},
		GroupVersionResource: schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}
	cronTabGroup := testCRD().Spec.Group
	cronTabAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: cronTabGroup, Kind: "CronTab"},
		GroupVersionResource: schema.GroupVersionResource{Group: cronTabGroup, Version: "v1", Resource: "crontabs"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}
	cronTabCRD := strToUnstructured(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: crontabs.stable.example.com
  resourceVersion: "1"
spec:
  group: stable.example.com
  scope: Namespaced
  names:
    kind: CronTab
    plural: crontabs
    singular: crontab
  versions:
  - name: v1
    served: true
    storage: true`)
	// No periodic resync: only the watch failure below re-lists CRDs.
	cluster := newClusterWithOptions(t, []UpdateSettingsFunc{SetWatchResyncTimeout(0)}, cronTabCRD, testCronTab())
	t.Cleanup(func() { cluster.Invalidate() })

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	baseAPIs := append(slices.Clone(mock.APIResources), crdAPI)
	var cronTabServed, failMerge atomic.Bool
	mock.WithGetAPIResourcesFunc(func(_ *rest.Config, preferred bool, _ kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		if !cronTabServed.Load() {
			return slices.Clone(baseAPIs), nil
		}
		// The merge is the only unfiltered, non-preferred call after the sync.
		if !preferred && failMerge.CompareAndSwap(true, false) {
			return nil, errors.New("discovery unavailable")
		}
		return append(slices.Clone(baseAPIs), cronTabAPI), nil
	})
	crdWatchers := make(chan *watch.FakeWatcher, 10)
	mock.DynamicClient.(*fake.FakeDynamicClient).PrependWatchReactor("customresourcedefinitions", func(testcore.Action) (bool, watch.Interface, error) {
		w := watch.NewFake()
		crdWatchers <- w
		return true, w, nil
	})

	require.NoError(t, cluster.EnsureSynced())
	var first *watch.FakeWatcher
	select {
	case first = <-crdWatchers:
	case <-time.After(5 * time.Second):
		t.Fatal("the CRD watch did not start")
	}

	cronTabServed.Store(true)
	failMerge.Store(true)
	// Not an *unstructured.Unstructured: the watch stops and re-lists CRDs.
	first.Error(&metav1.Status{Code: http.StatusGone, Reason: metav1.StatusReasonExpired})

	assert.Eventually(t, func() bool {
		return slices.ContainsFunc(cluster.GetAPIResources(), func(r kube.APIResourceInfo) bool {
			return r.GroupKind == cronTabAPI.GroupKind
		})
	}, 5*time.Second, 50*time.Millisecond, "CronTab must reach apiResources once the failed merge is retried")
	assert.False(t, failMerge.Load(), "sanity: the merge must have failed once")
}

// TestWatchEvents_CRDRelistReopensWatchWhenMergeKeepsFailing covers a re-list
// while all-version discovery keeps failing: the CRD watch must still reopen,
// to handle CRD events, instead of listing CRDs again in a loop.
func TestWatchEvents_CRDRelistReopensWatchWhenMergeKeepsFailing(t *testing.T) {
	t.Parallel()
	crdAPI := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Group: "apiextensions.k8s.io", Kind: kube.CustomResourceDefinitionKind},
		GroupVersionResource: schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}
	crd := strToUnstructured(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: crontabs.stable.example.com
  resourceVersion: "1"
spec:
  group: stable.example.com
  scope: Namespaced
  names: {kind: CronTab, plural: crontabs, singular: crontab}
  versions:
  - {name: v1, served: true, storage: true}`)
	cluster := newClusterWithOptions(t, []UpdateSettingsFunc{SetWatchResyncTimeout(0)}, crd)
	t.Cleanup(func() { cluster.Invalidate() })

	mock := cluster.kubectl.(*kubetest.MockKubectlCmd)
	baseAPIs := append(slices.Clone(mock.APIResources), crdAPI)
	var mergeBroken atomic.Bool
	mock.WithGetAPIResourcesFunc(func(_ *rest.Config, preferred bool, _ kube.ResourceFilter) ([]kube.APIResourceInfo, error) {
		if !preferred && mergeBroken.Load() {
			return nil, errors.New("discovery unavailable")
		}
		return slices.Clone(baseAPIs), nil
	})
	client := mock.DynamicClient.(*fake.FakeDynamicClient)
	crdWatchers := make(chan *watch.FakeWatcher, 10)
	client.PrependWatchReactor("customresourcedefinitions", func(testcore.Action) (bool, watch.Interface, error) {
		w := watch.NewFake()
		crdWatchers <- w
		return true, w, nil
	})
	nextWatcher := func() *watch.FakeWatcher {
		t.Helper()
		select {
		case w := <-crdWatchers:
			return w
		case <-time.After(5 * time.Second):
			t.Fatal("the CRD watch did not open")
			return nil
		}
	}

	require.NoError(t, cluster.EnsureSynced())
	first := nextWatcher()
	var crdLists atomic.Int32
	client.PrependReactor("list", "customresourcedefinitions", func(testcore.Action) (bool, runtime.Object, error) {
		crdLists.Add(1)
		return false, nil, nil
	})

	mergeBroken.Store(true)
	// Not an *unstructured.Unstructured: the watch stops and re-lists CRDs.
	first.Error(&metav1.Status{Code: http.StatusGone, Reason: metav1.StatusReasonExpired})

	nextWatcher()
	assert.Equal(t, int32(1), crdLists.Load(), "CRDs must be listed once, not again until the merge succeeds")
}

func buildTestResourceMap() map[kube.ResourceKey]*Resource {
	ns := make(map[kube.ResourceKey]*Resource)
	for i := range 100000 {
		name := fmt.Sprintf("test-%d", i)
		ownerName := fmt.Sprintf("test-%d", i/10)
		uid := uuid.New().String()
		key := kube.ResourceKey{
			Namespace: "default",
			Name:      name,
			Kind:      "Pod",
		}
		resourceYaml := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  namespace: default
  name: %s
  uid: %s`, name, uid)
		if i/10 != 0 {
			owner := ns[kube.ResourceKey{
				Namespace: "default",
				Name:      ownerName,
				Kind:      "Pod",
			}]
			ownerUid := owner.Ref.UID
			resourceYaml += fmt.Sprintf(`
  ownerReferences:
  - apiVersion: v1
    kind: Pod
    name: %s
    uid: %s`, ownerName, ownerUid)
		}
		ns[key] = cacheTest.newResource(strToUnstructured(resourceYaml))
	}
	return ns
}

func BenchmarkBuildGraph(b *testing.B) {
	testResources := buildTestResourceMap()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		buildGraph(testResources)
	}
}

func graphTestResource(apiVersion, kind, name, uid string, owners ...metav1.OwnerReference) *Resource {
	return &Resource{
		Ref:       corev1.ObjectReference{APIVersion: apiVersion, Kind: kind, Namespace: "default", Name: name, UID: types.UID(uid)},
		OwnerRefs: owners,
	}
}

func graphTestNamespace(resources ...*Resource) map[kube.ResourceKey]*Resource {
	ns := map[kube.ResourceKey]*Resource{}
	for _, r := range resources {
		ns[r.ResourceKey()] = r
	}
	return ns
}

// realisticNamespace has n resources shaped like a namespace of deployed
// apps: per 10 resources, a Deployment owning 3 ReplicaSets (revision
// history), one owning 3 Pods, plus a Service, its Endpoints (inferred,
// UID-less owner ref) and an unowned ConfigMap.
func realisticNamespace(n int) map[kube.ResourceKey]*Resource {
	var resources []*Resource
	for i := range n / 10 {
		app := fmt.Sprintf("app-%d", i)
		deploy := graphTestResource("apps/v1", "Deployment", app, app+"-deploy")
		resources = append(resources, deploy)
		for r := range 3 {
			rs := graphTestResource("apps/v1", "ReplicaSet", fmt.Sprintf("%s-%d", app, r), fmt.Sprintf("%s-rs-%d", app, r), deploy.toOwnerRef())
			resources = append(resources, rs)
			if r == 0 {
				for p := range 3 {
					resources = append(resources, graphTestResource("v1", "Pod", fmt.Sprintf("%s-%d", rs.Ref.Name, p), fmt.Sprintf("%s-pod-%d", app, p), rs.toOwnerRef()))
				}
			}
		}
		resources = append(resources,
			graphTestResource("v1", "Service", app, app+"-svc"),
			graphTestResource("v1", "Endpoints", app, app+"-ep", metav1.OwnerReference{APIVersion: "v1", Kind: "Service", Name: app}),
			graphTestResource("v1", "ConfigMap", app, app+"-cm"),
		)
	}
	return graphTestNamespace(resources...)
}

func BenchmarkBuildGraph_Realistic(b *testing.B) {
	for _, n := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("resources=%d", n), func(b *testing.B) {
			ns := realisticNamespace(n)
			b.ReportAllocs()
			for b.Loop() {
				buildGraph(ns)
			}
		})
	}
}

func TestBuildGraph(t *testing.T) {
	t.Parallel()
	// nsNodes is a map, so which of several same-UID resources buildGraph
	// meets first varies; repeat to cover both orders.
	const runs = 20

	t.Run("links a child to every parent sharing its owner's UID", func(t *testing.T) {
		t.Parallel()
		appsRS := graphTestResource("apps/v1", "ReplicaSet", "rs", "rs-uid")
		extensionsRS := graphTestResource("extensions/v1beta1", "ReplicaSet", "rs", "rs-uid")
		pod := graphTestResource("v1", "Pod", "pod", "pod-uid", appsRS.toOwnerRef())
		ns := graphTestNamespace(appsRS, extensionsRS, pod)
		for range runs {
			graph := buildGraph(ns)
			assert.Same(t, pod, graph[appsRS.ResourceKey()]["pod-uid"])
			assert.Same(t, pod, graph[extensionsRS.ResourceKey()]["pod-uid"])
		}
	})

	t.Run("keeps the lowest key among children sharing a UID", func(t *testing.T) {
		t.Parallel()
		deploy := graphTestResource("apps/v1", "Deployment", "web", "deploy-uid")
		appsRS := graphTestResource("apps/v1", "ReplicaSet", "rs", "rs-uid", deploy.toOwnerRef())
		extensionsRS := graphTestResource("extensions/v1beta1", "ReplicaSet", "rs", "rs-uid", deploy.toOwnerRef())
		ns := graphTestNamespace(deploy, appsRS, extensionsRS)
		for range runs {
			children := buildGraph(ns)[deploy.ResourceKey()]
			require.Len(t, children, 1)
			assert.Same(t, appsRS, children["rs-uid"])
		}
	})

	t.Run("resolves owner refs without a UID by name", func(t *testing.T) {
		t.Parallel()
		svc := graphTestResource("v1", "Service", "web", "svc-uid")
		ep := graphTestResource("v1", "Endpoints", "web", "ep-uid", metav1.OwnerReference{APIVersion: "v1", Kind: "Service", Name: "web"})
		graph := buildGraph(graphTestNamespace(svc, ep))
		assert.Same(t, ep, graph[svc.ResourceKey()]["ep-uid"])
		assert.Empty(t, ep.OwnerRefs[0].UID, "resolution must not write to the cached owner ref")
	})

	t.Run("links every owned resource in the realistic namespace", func(t *testing.T) {
		t.Parallel()
		graph := buildGraph(realisticNamespace(100))
		// Per 10 resources: Deployment→3 RS, RS→3 Pods, Service→Endpoints.
		assert.Len(t, graph, 3*10)
		edges := 0
		for _, children := range graph {
			edges += len(children)
		}
		assert.Equal(t, 7*10, edges)
	})
}

func BenchmarkIterateHierarchyV2(b *testing.B) {
	cluster := newCluster(b)
	testResources := buildTestResourceMap()
	for _, resource := range testResources {
		cluster.setNode(resource)
	}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		cluster.IterateHierarchyV2([]kube.ResourceKey{
			{Namespace: "default", Name: "test-1", Kind: "Pod"},
		}, func(_ *Resource, _ map[kube.ResourceKey]*Resource) bool {
			return true
		})
	}
}

// BenchmarkIterateHierarchyV2_RejectAllStartKeys covers callers such as the orphaned resources
// pass, which start from every top-level resource of a namespace and turn most of them down.
func BenchmarkIterateHierarchyV2_RejectAllStartKeys(b *testing.B) {
	cluster := newCluster(b)
	testResources := buildTestResourceMap()
	var startKeys []kube.ResourceKey
	for key, resource := range testResources {
		cluster.setNode(resource)
		if len(resource.OwnerRefs) == 0 {
			startKeys = append(startKeys, key)
		}
	}
	b.ResetTimer()
	for b.Loop() {
		cluster.IterateHierarchyV2(startKeys, func(_ *Resource, _ map[kube.ResourceKey]*Resource) bool {
			return false
		})
	}
}

// buildClusterParentTestResourceMap creates test resources with configurable namespace distribution.
// Parameters:
//   - clusterParents: number of cluster-scoped parent resources (ClusterRoles)
//   - totalNamespaces: total number of namespaces to create
//   - namespacesWithCrossNS: how many of those namespaces contain cross-namespace children
//   - resourcesPerNamespace: resources in each namespace
//   - crossNSResourcesPerNamespace: how many cross-namespace children in each affected namespace
func buildClusterParentTestResourceMap(
	clusterParents, totalNamespaces, namespacesWithCrossNS, resourcesPerNamespace, crossNSResourcesPerNamespace int,
) map[kube.ResourceKey]*Resource {
	resources := make(map[kube.ResourceKey]*Resource)

	// Create cluster-scoped parents (ClusterRoles)
	clusterParentUIDs := make(map[string]string)
	for i := range clusterParents {
		clusterRoleName := fmt.Sprintf("cluster-role-%d", i)
		uid := uuid.New().String()
		clusterParentUIDs[clusterRoleName] = uid

		key := kube.ResourceKey{
			Group:     "rbac.authorization.k8s.io",
			Kind:      "ClusterRole",
			Namespace: "",
			Name:      clusterRoleName,
		}

		resourceYaml := fmt.Sprintf(`
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: %s
  uid: %s
rules:
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list"]`, clusterRoleName, uid)

		resources[key] = cacheTest.newResource(strToUnstructured(resourceYaml))
	}

	// Generate namespace names
	namespaces := make([]string, totalNamespaces)
	for i := range totalNamespaces {
		namespaces[i] = fmt.Sprintf("ns-%d", i)
	}

	// For each namespace
	for nsIdx, namespace := range namespaces {
		hasCrossNS := nsIdx < namespacesWithCrossNS
		regularPodsInNS := resourcesPerNamespace
		crossNSPodsInNS := 0

		if hasCrossNS {
			regularPodsInNS = resourcesPerNamespace - crossNSResourcesPerNamespace
			crossNSPodsInNS = crossNSResourcesPerNamespace
		}

		// Create regular namespaced resources (Pods)
		for i := 0; i < regularPodsInNS; i++ {
			name := fmt.Sprintf("pod-%s-%d", namespace, i)
			uid := uuid.New().String()

			key := kube.ResourceKey{
				Namespace: namespace,
				Name:      name,
				Kind:      "Pod",
			}

			resourceYaml := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  namespace: %s
  name: %s
  uid: %s`, namespace, name, uid)

			resources[key] = cacheTest.newResource(strToUnstructured(resourceYaml))
		}

		// Create cross-namespace children if this namespace has them
		for i := 0; i < crossNSPodsInNS; i++ {
			podName := fmt.Sprintf("cross-ns-pod-%s-%d", namespace, i)
			clusterRoleIndex := i % clusterParents
			clusterRoleName := fmt.Sprintf("cluster-role-%d", clusterRoleIndex)
			parentUID := clusterParentUIDs[clusterRoleName]
			uid := uuid.New().String()

			key := kube.ResourceKey{
				Namespace: namespace,
				Name:      podName,
				Kind:      "Pod",
			}

			resourceYaml := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
  uid: %s
  ownerReferences:
  - apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRole
    name: %s
    uid: %s`, podName, namespace, uid, clusterRoleName, parentUID)

			resources[key] = cacheTest.newResource(strToUnstructured(resourceYaml))
		}
	}

	return resources
}

// BenchmarkIterateHierarchyV2_ClusterParentTraversal benchmarks full hierarchy traversal
// starting from cluster-scoped parents with varying percentages of namespaces containing
// cross-namespace children. This tests the actual performance impact of the cross-namespace
// relationship tracking feature.
func BenchmarkIterateHierarchyV2_ClusterParentTraversal(b *testing.B) {
	testCases := []struct {
		name                         string
		totalNamespaces              int
		resourcesPerNamespace        int
		namespacesWithCrossNS        int // Number of namespaces with cross-NS children
		crossNSResourcesPerNamespace int // Cross-NS children in each affected namespace
	}{
		// Baseline: 0% of namespaces have cross-NS children
		{"50NS_0pct_100perNS", 50, 100, 0, 0},

		// Primary dimension: Percentage of namespaces with cross-NS children
		// 5,000 total resources (50 NS × 100 resources/NS), 10 cross-NS children per affected namespace
		{"50NS_2pct_100perNS_10cross", 50, 100, 1, 10},   // 2% of namespaces (1/50)
		{"50NS_4pct_100perNS_10cross", 50, 100, 2, 10},   // 4% of namespaces (2/50)
		{"50NS_10pct_100perNS_10cross", 50, 100, 5, 10},  // 10% of namespaces (5/50)
		{"50NS_20pct_100perNS_10cross", 50, 100, 10, 10}, // 20% of namespaces (10/50)

		// Secondary dimension: Within a namespace, % of resources that are cross-NS
		// 5,000 total resources, 2% of namespaces (1/50) have cross-NS children
		{"50NS_2pct_100perNS_10cross", 50, 100, 1, 10}, // 10% of namespace resources (10/100)
		{"50NS_2pct_100perNS_25cross", 50, 100, 1, 25}, // 25% of namespace resources (25/100)
		{"50NS_2pct_100perNS_50cross", 50, 100, 1, 50}, // 50% of namespace resources (50/100)

		// Edge cases
		{"100NS_1pct_100perNS_10cross", 100, 100, 1, 10},  // 1% of namespaces (1/100) - extreme clustering
		{"50NS_100pct_100perNS_10cross", 50, 100, 50, 10}, // 100% of namespaces - worst case
	}

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			cluster := newCluster(b).WithAPIResources([]kube.APIResourceInfo{{
				GroupKind:            schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"},
				GroupVersionResource: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
				Meta:                 metav1.APIResource{Namespaced: false},
			}, {
				GroupKind:            schema.GroupKind{Group: "", Kind: "Pod"},
				GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
				Meta:                 metav1.APIResource{Namespaced: true},
			}})

			// CRITICAL: Initialize namespacedResources so setNode will populate orphanedChildren index
			namespaced := map[schema.GroupKind]bool{
				{Group: "", Kind: "Pod"}:                                  true,
				{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}: false,
			}
			cluster.namespacedResources.Store(&namespaced)

			clusterParents := 100 // Fixed number of cluster-scoped resources

			testResources := buildClusterParentTestResourceMap(
				clusterParents,
				tc.totalNamespaces,
				tc.namespacesWithCrossNS,
				tc.resourcesPerNamespace,
				tc.crossNSResourcesPerNamespace,
			)

			// Add resources to cache - this will populate orphanedChildren index
			for _, resource := range testResources {
				cluster.setNode(resource)
			}

			// Verify indexes are populated (sanity check)
			if tc.namespacesWithCrossNS > 0 {
				if len(cluster.parentUIDToChildren) == 0 {
					b.Fatal("parentUIDToChildren index not populated - benchmark setup is broken")
				}
			}

			// Always start from a cluster-scoped parent to test cross-namespace traversal
			startKey := kube.ResourceKey{
				Group:     "rbac.authorization.k8s.io",
				Kind:      "ClusterRole",
				Namespace: "",
				Name:      "cluster-role-0",
			}

			b.ResetTimer()
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				cluster.IterateHierarchyV2([]kube.ResourceKey{startKey}, func(_ *Resource, _ map[kube.ResourceKey]*Resource) bool {
					return true
				})
			}
		})
	}
}

// BenchmarkIterateHierarchyV2_MultiLevelClusterScoped tests the performance of
// multi-level cluster-scoped hierarchies: ClusterScoped -> ClusterScoped -> Namespaced
func BenchmarkIterateHierarchyV2_MultiLevelClusterScoped(b *testing.B) {
	testCases := []struct {
		name                    string
		intermediateChildren    int // Number of intermediate cluster-scoped children per root
		namespacedGrandchildren int // Number of namespaced grandchildren per intermediate
		totalNamespaces         int
	}{
		// Baseline: no multi-level hierarchy
		{"NoMultiLevel", 0, 0, 10},
		// Typical Crossplane scenario: 1 ProviderRevision per Provider, few Deployments
		{"1Intermediate_5Grandchildren", 1, 5, 10},
		// Multiple ProviderRevisions per Provider
		{"5Intermediate_5Grandchildren", 5, 5, 10},
		// Larger hierarchy
		{"10Intermediate_10Grandchildren", 10, 10, 20},
		// Stress test
		{"20Intermediate_20Grandchildren", 20, 20, 50},
	}

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			cluster := newCluster(b).WithAPIResources([]kube.APIResourceInfo{{
				GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
				GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
				Meta:                 metav1.APIResource{Namespaced: false},
			}, {
				GroupKind:            schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"},
				GroupVersionResource: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
				Meta:                 metav1.APIResource{Namespaced: false},
			}, {
				GroupKind:            schema.GroupKind{Group: "", Kind: "Pod"},
				GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
				Meta:                 metav1.APIResource{Namespaced: true},
			}})

			namespaced := map[schema.GroupKind]bool{
				{Group: "", Kind: "Pod"}:                                  true,
				{Group: "", Kind: "Namespace"}:                            false,
				{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}: false,
			}
			cluster.namespacedResources.Store(&namespaced)

			// Create root cluster-scoped parent (Namespace, simulating Provider)
			rootUID := uuid.New().String()
			rootYaml := fmt.Sprintf(`
apiVersion: v1
kind: Namespace
metadata:
  name: root-parent
  uid: %s
`, rootUID)
			rootKey := kube.ResourceKey{Kind: "Namespace", Name: "root-parent"}
			cluster.setNode(cacheTest.newResource(strToUnstructured(rootYaml)))

			// Create intermediate cluster-scoped children (ClusterRoles, simulating ProviderRevisions)
			intermediateUIDs := make([]string, tc.intermediateChildren)
			for i := 0; i < tc.intermediateChildren; i++ {
				uid := uuid.New().String()
				intermediateUIDs[i] = uid
				name := fmt.Sprintf("intermediate-%d", i)
				intermediateYaml := fmt.Sprintf(`
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: %s
  uid: %s
  ownerReferences:
  - apiVersion: v1
    kind: Namespace
    name: root-parent
    uid: %s
rules:
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get"]`, name, uid, rootUID)
				cluster.setNode(cacheTest.newResource(strToUnstructured(intermediateYaml)))
			}

			// Create namespaced grandchildren (Pods, simulating Deployments)
			for i := 0; i < tc.intermediateChildren; i++ {
				for j := 0; j < tc.namespacedGrandchildren; j++ {
					nsIdx := (i*tc.namespacedGrandchildren + j) % tc.totalNamespaces
					namespace := fmt.Sprintf("ns-%d", nsIdx)
					podName := fmt.Sprintf("grandchild-%d-%d", i, j)
					podUID := uuid.New().String()
					podYaml := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
  uid: %s
  ownerReferences:
  - apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRole
    name: intermediate-%d
    uid: %s`, podName, namespace, podUID, i, intermediateUIDs[i])
					cluster.setNode(cacheTest.newResource(strToUnstructured(podYaml)))
				}
			}

			b.ResetTimer()
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				cluster.IterateHierarchyV2([]kube.ResourceKey{rootKey}, func(_ *Resource, _ map[kube.ResourceKey]*Resource) bool {
					return true
				})
			}
		})
	}
}

func TestIterateHierarchyV2_NoDuplicatesInSameNamespace(t *testing.T) {
	t.Parallel()
	// Create a parent-child relationship in the same namespace
	parent := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "parent", Namespace: "default", UID: "parent-uid",
		},
	}
	child := &appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "child", Namespace: "default", UID: "child-uid",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "parent", UID: "parent-uid",
			}},
		},
	}

	cluster := newCluster(t, parent, child)
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	visitCount := make(map[string]int)
	cluster.IterateHierarchyV2(
		[]kube.ResourceKey{
			kube.GetResourceKey(mustToUnstructured(parent)),
			kube.GetResourceKey(mustToUnstructured(child)),
		},
		func(resource *Resource, _ map[kube.ResourceKey]*Resource) bool {
			visitCount[resource.Ref.Name]++
			return true
		},
	)

	// Each resource should be visited exactly once
	assert.Equal(t, 1, visitCount["parent"], "parent should be visited once")
	assert.Equal(t, 1, visitCount["child"], "child should be visited once")
}

func TestIterateHierarchyV2_NoDuplicatesCrossNamespace(t *testing.T) {
	t.Parallel()
	// Test that cross-namespace parent-child relationships don't cause duplicates
	visitCount := make(map[string]int)

	cluster := newCluster(t, testClusterParent(), testNamespacedChild(), testClusterChild()).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}, {
		GroupKind:            schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"},
		GroupVersionResource: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	cluster.IterateHierarchyV2(
		[]kube.ResourceKey{
			kube.GetResourceKey(mustToUnstructured(testClusterParent())),
			kube.GetResourceKey(mustToUnstructured(testNamespacedChild())),
			kube.GetResourceKey(mustToUnstructured(testClusterChild())),
		},
		func(resource *Resource, _ map[kube.ResourceKey]*Resource) bool {
			visitCount[resource.Ref.Name]++
			return true
		},
	)

	// Each resource should be visited exactly once, even with cross-namespace relationships
	assert.Equal(t, 1, visitCount["test-cluster-parent"], "cluster parent should be visited once")
	assert.Equal(t, 1, visitCount["namespaced-child"], "namespaced child should be visited once")
	assert.Equal(t, 1, visitCount["cluster-child"], "cluster child should be visited once")
}

func TestIterateHierarchyV2_CircularOwnerReference_NoStackOverflow(t *testing.T) {
	t.Parallel()
	// Test that self-referencing resources (circular ownerReferences) don't cause stack overflow.
	// This reproduces the bug reported in https://github.com/argoproj/argo-cd/issues/26783
	// where a resource with an ownerReference pointing to itself caused infinite recursion.

	// Create a cluster-scoped resource that owns itself (self-referencing)
	selfReferencingResource := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Namespace",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "self-referencing",
			UID:             "self-ref-uid",
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "self-referencing",
				UID:        "self-ref-uid", // Points to itself
			}},
		},
	}

	cluster := newCluster(t, selfReferencingResource).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	visitCount := 0
	// This should complete without stack overflow
	cluster.IterateHierarchyV2(
		[]kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(selfReferencingResource))},
		func(resource *Resource, _ map[kube.ResourceKey]*Resource) bool {
			visitCount++
			return true
		},
	)

	// The self-referencing resource should be visited exactly once
	assert.Equal(t, 1, visitCount, "self-referencing resource should be visited exactly once")
}

func TestIterateHierarchyV2_CircularOwnerChain_NoStackOverflow(t *testing.T) {
	t.Parallel()
	// Test that circular ownership chains (A -> B -> A) don't cause stack overflow.
	// This is a more complex case where two resources own each other.

	resourceA := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Namespace",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "resource-a",
			UID:             "uid-a",
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "resource-b",
				UID:        "uid-b", // A is owned by B
			}},
		},
	}

	resourceB := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Namespace",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "resource-b",
			UID:             "uid-b",
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       "resource-a",
				UID:        "uid-a", // B is owned by A
			}},
		},
	}

	cluster := newCluster(t, resourceA, resourceB).WithAPIResources([]kube.APIResourceInfo{{
		GroupKind:            schema.GroupKind{Group: "", Kind: "Namespace"},
		GroupVersionResource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"},
		Meta:                 metav1.APIResource{Namespaced: false},
	}})
	err := cluster.EnsureSynced()
	require.NoError(t, err)

	visitCount := make(map[string]int)
	// This should complete without stack overflow
	cluster.IterateHierarchyV2(
		[]kube.ResourceKey{kube.GetResourceKey(mustToUnstructured(resourceA))},
		func(resource *Resource, _ map[kube.ResourceKey]*Resource) bool {
			visitCount[resource.Ref.Name]++
			return true
		},
	)

	// Each resource in the circular chain should be visited exactly once
	assert.Equal(t, 1, visitCount["resource-a"], "resource-a should be visited exactly once")
	assert.Equal(t, 1, visitCount["resource-b"], "resource-b should be visited exactly once")
}

// BenchmarkSync_ParentToChildrenIndex measures the overhead of parent-to-children index
// operations during sync. This benchmark was created to investigate performance regression
// reported in https://github.com/argoproj/argo-cd/issues/26863
//
// The index is now maintained with O(1) operations (set-based) and updated inline
// in setNode() for both explicit and inferred owner refs. No rebuild is needed.
//
// This benchmark measures sync performance with resources that have owner references
// to quantify the index-building overhead at different scales.
func BenchmarkSync_ParentToChildrenIndex(b *testing.B) {
	testCases := []struct {
		name             string
		totalResources   int
		pctWithOwnerRefs int // Percentage of resources with owner references
	}{
		// Baseline: no owner refs (index operations are no-ops)
		{"1000res_0pctOwnerRefs", 1000, 0},
		{"5000res_0pctOwnerRefs", 5000, 0},
		{"10000res_0pctOwnerRefs", 10000, 0},

		// Typical case: ~80% of resources have owner refs (pods owned by RS, RS owned by Deployment)
		{"1000res_80pctOwnerRefs", 1000, 80},
		{"5000res_80pctOwnerRefs", 5000, 80},
		{"10000res_80pctOwnerRefs", 10000, 80},

		// Heavy case: all resources have owner refs
		{"1000res_100pctOwnerRefs", 1000, 100},
		{"5000res_100pctOwnerRefs", 5000, 100},
		{"10000res_100pctOwnerRefs", 10000, 100},

		// Stress test: larger scale
		{"20000res_80pctOwnerRefs", 20000, 80},
	}

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			resources := make([]runtime.Object, 0, tc.totalResources)

			// Create parent resources (deployments) - these won't have owner refs
			numParents := max(
				// 10% are parents
				tc.totalResources/10, 1)
			parentUIDs := make([]types.UID, numParents)
			for i := 0; i < numParents; i++ {
				uid := types.UID(fmt.Sprintf("deploy-uid-%d", i))
				parentUIDs[i] = uid
				resources = append(resources, &appsv1.Deployment{
					TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("deploy-%d", i),
						Namespace: "default",
						UID:       uid,
					},
				})
			}

			// Create child resources (pods) - some with owner refs
			numChildren := tc.totalResources - numParents
			numWithOwnerRefs := (numChildren * tc.pctWithOwnerRefs) / 100

			for i := range numChildren {
				pod := &corev1.Pod{
					TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("pod-%d", i),
						Namespace: "default",
						UID:       types.UID(fmt.Sprintf("pod-uid-%d", i)),
					},
				}

				// Add owner refs to the first numWithOwnerRefs pods
				if i < numWithOwnerRefs {
					parentIdx := i % numParents
					pod.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: "apps/v1",
						Kind:       "Deployment",
						Name:       fmt.Sprintf("deploy-%d", parentIdx),
						UID:        parentUIDs[parentIdx],
					}}
				}

				resources = append(resources, pod)
			}

			cluster := newCluster(b, resources...)

			b.ResetTimer()
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				// sync() reinitializes resources, parentUIDToChildren, etc. at the start,
				// so no manual reset is needed here.
				err := cluster.sync()
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkUpdateParentUIDToChildren measures the cost of incremental index updates
// during setNode. This is called for EVERY resource during sync. The index uses
// set-based storage so add/remove operations are O(1) regardless of children count.
func BenchmarkUpdateParentUIDToChildren(b *testing.B) {
	testCases := []struct {
		name              string
		childrenPerParent int
	}{
		{"10children", 10},
		{"50children", 50},
		{"100children", 100},
		{"500children", 500},
		{"1000children", 1000},
	}

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			cluster := newCluster(b)
			err := cluster.EnsureSynced()
			if err != nil {
				b.Fatal(err)
			}

			parentUID := types.UID("parent-uid")

			// Pre-populate with existing children
			childrenSet := make(map[kube.ResourceKey]struct{})
			for i := 0; i < tc.childrenPerParent; i++ {
				childKey := kube.ResourceKey{
					Group:     "",
					Kind:      "Pod",
					Namespace: "default",
					Name:      fmt.Sprintf("existing-child-%d", i),
				}
				childrenSet[childKey] = struct{}{}
			}
			cluster.parentUIDToChildren[parentUID] = childrenSet

			// Create a new child key to add
			newChildKey := kube.ResourceKey{
				Group:     "",
				Kind:      "Pod",
				Namespace: "default",
				Name:      "new-child",
			}

			b.ResetTimer()
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				// Simulate adding a new child - O(1) set insertion
				cluster.addToParentUIDToChildren(parentUID, newChildKey)
				// Remove it so we can add it again in the next iteration
				cluster.removeFromParentUIDToChildren(parentUID, newChildKey)
			}
		})
	}
}

// BenchmarkIncrementalIndexBuild measures the cost of incremental index updates
// via addToParentUIDToChildren during sync. The index uses O(1) set-based operations.
//
// This benchmark was created to investigate issue #26863 and verify the fix.
func BenchmarkIncrementalIndexBuild(b *testing.B) {
	testCases := []struct {
		name              string
		numParents        int
		childrenPerParent int
	}{
		{"100parents_10children", 100, 10},
		{"100parents_50children", 100, 50},
		{"100parents_100children", 100, 100},
		{"1000parents_10children", 1000, 10},
		{"1000parents_100children", 1000, 100},
	}

	for _, tc := range testCases {
		// Benchmark incremental approach (what happens during setNode)
		b.Run(tc.name+"_incremental", func(b *testing.B) {
			cluster := newCluster(b)
			err := cluster.EnsureSynced()
			if err != nil {
				b.Fatal(err)
			}

			// Prepare parent UIDs and child keys
			type childInfo struct {
				parentUID types.UID
				childKey  kube.ResourceKey
			}
			children := make([]childInfo, 0, tc.numParents*tc.childrenPerParent)
			for p := 0; p < tc.numParents; p++ {
				parentUID := types.UID(fmt.Sprintf("parent-%d", p))
				for c := 0; c < tc.childrenPerParent; c++ {
					children = append(children, childInfo{
						parentUID: parentUID,
						childKey: kube.ResourceKey{
							Kind:      "Pod",
							Namespace: "default",
							Name:      fmt.Sprintf("child-%d-%d", p, c),
						},
					})
				}
			}

			b.ResetTimer()
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				// Clear the index
				cluster.parentUIDToChildren = make(map[types.UID]map[kube.ResourceKey]struct{})

				// Simulate incremental adds (O(1) set insertions)
				for _, child := range children {
					cluster.addToParentUIDToChildren(child.parentUID, child.childKey)
				}
			}
		})
	}
}

func TestNewResource_CompressionEnabled_StoresCompressed(t *testing.T) {
	t.Parallel()
	un := mustToUnstructured(testDeploy())

	cluster := newClusterWithOptions(t,
		[]UpdateSettingsFunc{
			SetManifestCompressionEnabled(true),
			SetManifestStorageType(ManifestStorageJSON),
			SetManifestCompressionType(ManifestCompressionGZipBestSpeed),
			SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (any, bool) {
				return nil, true
			}),
		},
	)

	res := cluster.newResource(un)
	assert.True(t, res.HasManifest())
	assert.Nil(t, res.Resource, "raw Resource field must be nil when compression is enabled")
	assert.NotEmpty(t, res.compressedManifest)

	got, err := res.GetManifest()
	require.NoError(t, err)
	assert.Equal(t, un.GetName(), got.GetName())
	assert.Equal(t, un.GetKind(), got.GetKind())
}

func TestNewResource_CompressionDisabled_StoresRaw(t *testing.T) {
	t.Parallel()
	un := mustToUnstructured(testDeploy())

	cluster := newClusterWithOptions(t,
		[]UpdateSettingsFunc{
			SetManifestCompressionEnabled(false),
			SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (any, bool) {
				return nil, true
			}),
		},
	)

	res := cluster.newResource(un)
	assert.True(t, res.HasManifest())
	assert.NotNil(t, res.Resource, "raw Resource field must be set when compression is disabled")
	assert.Empty(t, res.compressedManifest)
}

func TestNewResource_CompressionFailure_FallsBackToRaw(t *testing.T) {
	t.Parallel()
	un := &unstructured.Unstructured{Object: map[string]any{"unsupported": func() {}}}
	cluster := newClusterWithOptions(t,
		[]UpdateSettingsFunc{
			SetManifestCompressionEnabled(true),
			SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (any, bool) {
				return nil, true
			}),
		},
	)

	res := cluster.newResource(un)
	assert.True(t, res.HasManifest())
	assert.Same(t, un, res.Resource)
	assert.Empty(t, res.compressedManifest)
}

func TestGetManagedLiveObjs_CompressionEnabled(t *testing.T) {
	t.Parallel()
	cluster := newClusterWithOptions(t,
		[]UpdateSettingsFunc{
			SetManifestCompressionEnabled(true),
			SetManifestStorageType(ManifestStorageJSON),
			SetManifestCompressionType(ManifestCompressionGZipBestSpeed),
			SetPopulateResourceInfoHandler(func(_ *unstructured.Unstructured, _ bool) (any, bool) {
				return nil, true
			}),
		},
		testPod1(), testRS(), testDeploy(),
	)

	err := cluster.EnsureSynced()
	require.NoError(t, err)

	targetDeploy := strToUnstructured(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: helm-guestbook
  labels:
    app: helm-guestbook`)

	managedObjs, err := cluster.GetManagedLiveObjs([]*unstructured.Unstructured{targetDeploy}, func(r *Resource) bool {
		return len(r.OwnerRefs) == 0
	})
	require.NoError(t, err)
	assert.Equal(t, map[kube.ResourceKey]*unstructured.Unstructured{
		kube.NewResourceKey("apps", "Deployment", "default", "helm-guestbook"): mustToUnstructured(testDeploy()),
	}, managedObjs)
}

func TestAPIResourceLabelSelectorIsAppliedToList(t *testing.T) {
	matching := strToUnstructured(`
  apiVersion: v1
  kind: Pod
  metadata:
    name: matching
    namespace: default
    uid: "1"
    labels:
      foo: bar`)
	notMatching := strToUnstructured(`
  apiVersion: v1
  kind: Pod
  metadata:
    name: not-matching
    namespace: default
    uid: "2"`)

	cluster := newCluster(t, matching, notMatching)
	apiResources := cluster.kubectl.(*kubetest.MockKubectlCmd).APIResources
	for i := range apiResources {
		if apiResources[i].GroupKind.Kind == "Pod" {
			apiResources[i].LabelSelector = "foo=bar"
		}
	}

	require.NoError(t, cluster.EnsureSynced())

	resources := cluster.FindResources("default", func(r *Resource) bool {
		return r.ResourceKey().Kind == "Pod"
	})
	assert.Len(t, resources, 1)
	assert.Contains(t, resources, kube.NewResourceKey("", "Pod", "default", "matching"))
}

func driftPod(name, rv string) *corev1.Pod {
	pod := testPod1()
	pod.SetName(name)
	pod.SetUID(types.UID(name))
	pod.SetResourceVersion(rv)
	pod.SetOwnerReferences(nil)
	return pod
}

func TestRelistDrift(t *testing.T) {
	t.Parallel()
	podGK := schema.GroupKind{Kind: kube.PodKind}
	cluster := newCluster(t, driftPod("same", "100"), driftPod("stale", "100"), driftPod("updated-later", "100"), driftPod("applied-later", "170"))
	require.NoError(t, cluster.EnsureSynced())
	listed := []*Resource{
		cluster.newResource(mustToUnstructured(driftPod("same", "100"))),
		cluster.newResource(mustToUnstructured(driftPod("stale", "120"))),
		cluster.newResource(mustToUnstructured(driftPod("missing", "110"))),
		cluster.newResource(mustToUnstructured(driftPod("updated-later", "160"))),
		cluster.newResource(mustToUnstructured(driftPod("created-later", "200"))),
		cluster.newResource(mustToUnstructured(driftPod("applied-later", "170"))),
	}

	cluster.lock.Lock()
	defer cluster.lock.Unlock()
	e := watchEngineOf(cluster)

	missing, stale, newerMissing, newerStale, ok := e.relistDrift(podGK, listed, "150")
	assert.True(t, ok)
	assert.Equal(t, 1, missing)
	assert.Equal(t, 1, stale)
	assert.Equal(t, 1, newerMissing)
	assert.Equal(t, 1, newerStale, "updated-later only: applied-later matches the cache (defensive, appliedRV normally covers it)")

	_, _, _, _, ok = e.relistDrift(podGK, listed, "")
	assert.False(t, ok, "unknown applied version")
	_, _, _, _, ok = e.relistDrift(schema.GroupKind{Kind: kube.EndpointsKind}, nil, "150")
	assert.False(t, ok, "Endpoints")
	_, _, _, _, ok = e.relistDrift(podGK, []*Resource{cluster.newResource(mustToUnstructured(driftPod("same", "abc")))}, "150")
	assert.False(t, ok, "non-numeric version")
	_, _, _, _, ok = e.relistDrift(podGK, nil, "abc")
	assert.False(t, ok, "non-numeric applied version with an empty relist")
}

func TestProcessEventAdvancesAppliedRV(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t)
	require.NoError(t, cluster.EnsureSynced())
	e := watchEngineOf(cluster)

	appliedRV := "100"
	e.recordEvent(watch.Added, mustToUnstructured(driftPod("a", "120")), &appliedRV)
	assert.Equal(t, "120", appliedRV)
	e.recordEvent(watch.Deleted, mustToUnstructured(driftPod("b", "110")), &appliedRV)
	assert.Equal(t, "120", appliedRV)
	e.recordEvent(watch.Error, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Status", "code": int64(410)}}, &appliedRV)
	assert.Equal(t, "120", appliedRV, "a 410 Status must not stop the relist being measured")
	e.recordEvent(watch.Modified, mustToUnstructured(driftPod("a", "abc")), &appliedRV)
	assert.Empty(t, appliedRV)
	e.recordEvent(watch.Modified, mustToUnstructured(driftPod("a", "130")), &appliedRV)
	assert.Empty(t, appliedRV, "stays unknown until the next relist")
}

func TestCancelledRelistLeavesCacheAlone(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, driftPod("cached", "100"))
	require.NoError(t, cluster.EnsureSynced())
	var calls int
	cluster.OnRelistDrift(func(schema.GroupKind, int, int, int, int) { calls++ })

	client := fake.NewSimpleDynamicClient(scheme.Scheme, driftPod("deleted-since", "110"))
	api := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Kind: kube.PodKind},
		GroupVersionResource: schema.GroupVersionResource{Version: "v1", Resource: "pods"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}
	// Cancel after the last page arrived, as Invalidate or a resync would while the relist waits for the lock.
	ctx, cancel := context.WithCancel(t.Context())
	cluster.lock.Lock()
	cluster.populateResourceInfoHandler = func(*unstructured.Unstructured, bool) (any, bool) {
		cancel()
		return nil, false
	}
	cluster.lock.Unlock()

	appliedRV := "150"
	_, err := watchEngineOf(cluster).loadInitialState(ctx, api, client.Resource(api.GroupVersionResource), "", true, &appliedRV)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, calls)
	assert.Equal(t, "150", appliedRV)
	cluster.lock.RLock()
	defer cluster.lock.RUnlock()
	assert.Contains(t, cluster.resources, kube.NewResourceKey("", kube.PodKind, "default", "cached"))
	assert.NotContains(t, cluster.resources, kube.NewResourceKey("", kube.PodKind, "default", "deleted-since"))
}

func TestRelistReportsDriftAndResetsAppliedRV(t *testing.T) {
	t.Parallel()
	cluster := newCluster(t, driftPod("cached", "100"), driftPod("deleted", "100"))
	require.NoError(t, cluster.EnsureSynced())
	var got [][4]int
	cluster.OnRelistDrift(func(_ schema.GroupKind, missing, stale, newerMissing, newerStale int) {
		got = append(got, [4]int{missing, stale, newerMissing, newerStale})
	})

	client := fake.NewSimpleDynamicClient(scheme.Scheme, driftPod("cached", "100"), driftPod("missed", "110"), driftPod("during-stall", "200"))
	client.PrependReactor("list", "*", func(action testcore.Action) (bool, runtime.Object, error) {
		_, ret, err := client.ReactionChain[1].React(action)
		ret.(metav1.ListInterface).SetResourceVersion("300")
		return true, ret, err
	})
	api := kube.APIResourceInfo{
		GroupKind:            schema.GroupKind{Kind: kube.PodKind},
		GroupVersionResource: schema.GroupVersionResource{Version: "v1", Resource: "pods"},
		Meta:                 metav1.APIResource{Namespaced: true},
	}

	appliedRV := "150"
	rv, err := watchEngineOf(cluster).loadInitialState(t.Context(), api, client.Resource(api.GroupVersionResource), "", true, &appliedRV)
	require.NoError(t, err)
	assert.Equal(t, "300", rv)
	assert.Equal(t, "300", appliedRV)
	assert.Equal(t, [][4]int{{1, 0, 1, 0}}, got, "missing, stale, newerMissing, newerStale")
}
