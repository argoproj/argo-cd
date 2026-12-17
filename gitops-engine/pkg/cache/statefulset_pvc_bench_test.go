package cache

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
)

// statefulSetNamespaceFixture returns the StatefulSets and their PVCs of one namespace.
func statefulSetNamespaceFixture(tb testing.TB, statefulSets, replicas int) (stss, pvcs []*unstructured.Unstructured) {
	tb.Helper()
	for i := range statefulSets {
		name := fmt.Sprintf("db-%d", i)
		labels := map[string]string{"app": name}
		sts, err := kube.ToUnstructured(&appsv1.StatefulSet{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: kube.StatefulSetKind},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("sts-" + name), ResourceVersion: "1", Labels: labels},
			Spec: appsv1.StatefulSetSpec{
				Replicas:    new(int32(replicas)),
				ServiceName: name,
				Selector:    &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name:         "db",
						Image:        "example.com/db:1.0",
						Env:          []corev1.EnvVar{{Name: "A", Value: "a"}, {Name: "B", Value: "b"}},
						Ports:        []corev1.ContainerPort{{Name: "db", ContainerPort: 5432}},
						VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
					}}},
				},
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}},
			},
			Status: appsv1.StatefulSetStatus{Replicas: int32(replicas), ReadyReplicas: int32(replicas)},
		})
		require.NoError(tb, err)
		stss = append(stss, sts)
		for r := range replicas {
			pvcName := fmt.Sprintf("data-%s-%d", name, r)
			pvc, err := kube.ToUnstructured(&corev1.PersistentVolumeClaim{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kube.PersistentVolumeClaimKind},
				ObjectMeta: metav1.ObjectMeta{Name: pvcName, Namespace: "default", UID: types.UID("pvc-" + pvcName), ResourceVersion: "1"},
			})
			require.NoError(tb, err)
			pvcs = append(pvcs, pvc)
		}
	}
	return stss, pvcs
}

var statefulSetNamespaceCases = []struct{ statefulSets, replicas int }{
	{10, 3},
	{200, 3},
	{1, 500},
}

// BenchmarkStatefulSetEvent measures handling one StatefulSet watch event in a namespace that
// holds other StatefulSets and their PVCs.
func BenchmarkStatefulSetEvent(b *testing.B) {
	for _, tc := range statefulSetNamespaceCases {
		b.Run(fmt.Sprintf("statefulSets=%d/replicas=%d", tc.statefulSets, tc.replicas), func(b *testing.B) {
			stss, pvcs := statefulSetNamespaceFixture(b, tc.statefulSets, tc.replicas)
			c := NewClusterCache(&rest.Config{Host: "https://example.com"})
			for _, un := range append(pvcs, stss...) {
				c.setNode(c.newResource(un))
			}
			require.Len(b, c.resources[kube.GetResourceKey(pvcs[0])].OwnerRefs, 1)
			b.ReportAllocs()
			for b.Loop() {
				c.setNode(c.newResource(stss[0]))
			}
		})
	}
}

// BenchmarkStatefulSetNamespaceLoad measures loading a namespace of StatefulSets and their PVCs
// into an empty cache, as the initial sync does.
func BenchmarkStatefulSetNamespaceLoad(b *testing.B) {
	for _, tc := range statefulSetNamespaceCases {
		b.Run(fmt.Sprintf("statefulSets=%d/replicas=%d", tc.statefulSets, tc.replicas), func(b *testing.B) {
			stss, pvcs := statefulSetNamespaceFixture(b, tc.statefulSets, tc.replicas)
			all := append(pvcs, stss...)
			b.ReportAllocs()
			for b.Loop() {
				c := NewClusterCache(&rest.Config{Host: "https://example.com"})
				for _, un := range all {
					c.setNode(c.newResource(un))
				}
			}
		})
	}
}

// BenchmarkStatefulSetEvent_NoClaimTemplates measures handling a watch event of a StatefulSet that
// has no volume claim templates, in a namespace that holds other StatefulSets, their PVCs and pods.
func BenchmarkStatefulSetEvent_NoClaimTemplates(b *testing.B) {
	for _, tc := range statefulSetNamespaceCases {
		b.Run(fmt.Sprintf("statefulSets=%d/replicas=%d", tc.statefulSets, tc.replicas), func(b *testing.B) {
			stss, pvcs := statefulSetNamespaceFixture(b, tc.statefulSets, tc.replicas)
			c := NewClusterCache(&rest.Config{Host: "https://example.com"})
			for _, un := range append(pvcs, stss...) {
				c.setNode(c.newResource(un))
			}
			for i := range pvcs {
				podName := fmt.Sprintf("pod-%d", i)
				pod, err := kube.ToUnstructured(&corev1.Pod{
					TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kube.PodKind},
					ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: "default", UID: types.UID(podName), ResourceVersion: "1"},
				})
				require.NoError(b, err)
				c.setNode(c.newResource(pod))
			}
			withoutTemplates := stss[0].DeepCopy()
			withoutTemplates.SetName("no-claim-templates")
			withoutTemplates.SetUID("sts-no-claim-templates")
			unstructured.RemoveNestedField(withoutTemplates.Object, "spec", "volumeClaimTemplates")
			b.ReportAllocs()
			for b.Loop() {
				c.setNode(c.newResource(withoutTemplates))
			}
		})
	}
}

// BenchmarkStatefulSetPVCEvent measures handling one PVC watch event in a namespace that holds
// StatefulSets and their PVCs.
func BenchmarkStatefulSetPVCEvent(b *testing.B) {
	for _, tc := range statefulSetNamespaceCases {
		b.Run(fmt.Sprintf("statefulSets=%d/replicas=%d", tc.statefulSets, tc.replicas), func(b *testing.B) {
			stss, pvcs := statefulSetNamespaceFixture(b, tc.statefulSets, tc.replicas)
			c := NewClusterCache(&rest.Config{Host: "https://example.com"})
			for _, un := range append(pvcs, stss...) {
				c.setNode(c.newResource(un))
			}
			b.ReportAllocs()
			for b.Loop() {
				c.setNode(c.newResource(pvcs[0]))
			}
		})
	}
}
