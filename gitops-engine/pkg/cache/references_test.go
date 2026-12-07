package cache

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
)

func Test_isStatefulSetChild(t *testing.T) {
	type args struct {
		un *unstructured.Unstructured
	}

	statefulSet := &appsv1.StatefulSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "StatefulSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "sw-broker",
		},
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "emqx-data",
					},
				},
			},
		},
	}

	// Create a new unstructured object from the JSON string
	un, err := kube.ToUnstructured(statefulSet)
	require.NoErrorf(t, err, "Failed to convert StatefulSet to unstructured: %v", err)

	tests := []struct {
		name      string
		args      args
		wantErr   bool
		checkFunc func(func(kube.ResourceKey) bool) bool
	}{
		{
			name:    "Valid PVC for sw-broker",
			args:    args{un: un},
			wantErr: false,
			checkFunc: func(fn func(kube.ResourceKey) bool) bool {
				// Check a valid PVC name for "sw-broker"
				return fn(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "emqx-data-sw-broker-0"})
			},
		},
		{
			name:    "Invalid PVC for sw-broker",
			args:    args{un: un},
			wantErr: false,
			checkFunc: func(fn func(kube.ResourceKey) bool) bool {
				// Check an invalid PVC name that should belong to "sw-broker-internal"
				return !fn(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "emqx-data-sw-broker-internal-0"})
			},
		},
		{
			name:    "PVC without an ordinal",
			args:    args{un: un},
			wantErr: false,
			checkFunc: func(fn func(kube.ResourceKey) bool) bool {
				return !fn(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "emqx-data-sw-broker-"}) &&
					!fn(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "emqx-data-sw-broker"})
			},
		},
		{
			name:    "Multi-digit ordinal",
			args:    args{un: un},
			wantErr: false,
			checkFunc: func(fn func(kube.ResourceKey) bool) bool {
				return fn(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "emqx-data-sw-broker-12"})
			},
		},
		{
			name:    "Not a core PVC",
			args:    args{un: un},
			wantErr: false,
			checkFunc: func(fn func(kube.ResourceKey) bool) bool {
				return !fn(kube.ResourceKey{Group: "example.com", Kind: "PersistentVolumeClaim", Name: "emqx-data-sw-broker-0"}) &&
					!fn(kube.ResourceKey{Kind: "Pod", Name: "emqx-data-sw-broker-0"})
			},
		},
		{
			name: "Mismatch PVC for sw-broker",
			args: args{un: &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "apps/v1",
					"kind":       "StatefulSet",
					"metadata": map[string]any{
						"name": "sw-broker",
					},
					"spec": map[string]any{
						"volumeClaimTemplates": []any{
							map[string]any{
								"metadata": map[string]any{
									"name": "volume-2",
								},
							},
						},
					},
				},
			}},
			wantErr: false,
			checkFunc: func(fn func(kube.ResourceKey) bool) bool {
				// Check an invalid PVC name for "api-test"
				return !fn(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "volume-2"})
			},
		},
	}

	// Execute test cases
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := isStatefulSetChild(tt.args.un)
			assert.Equal(t, tt.wantErr, err != nil, "isStatefulSetChild() error = %v, wantErr %v", err, tt.wantErr)
			if err == nil {
				assert.True(t, tt.checkFunc(got), "Check function failed for %v", tt.name)
			}
		})
	}
}

func Test_isStatefulSetChild_doesNotRetainManifest(t *testing.T) {
	un, err := kube.ToUnstructured(&appsv1.StatefulSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "StatefulSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "sw-broker",
		},
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "emqx-data",
					},
				},
			},
		},
	})
	require.NoErrorf(t, err, "Failed to convert StatefulSet to unstructured: %v", err)

	matches, err := isStatefulSetChild(un)
	require.NoError(t, err)

	// the closure outlives the cached Resource, so it must not hold the manifest
	un.Object = nil
	assert.True(t, matches(kube.ResourceKey{Kind: kube.PersistentVolumeClaimKind, Name: "emqx-data-sw-broker-0"}))
	assert.False(t, matches(kube.ResourceKey{Kind: kube.PersistentVolumeClaimKind, Name: "emqx-data-sw-broker-internal-0"}))
}

func Benchmark_isStatefulSetChild(b *testing.B) {
	un, err := kube.ToUnstructured(&appsv1.StatefulSet{
		APIVersion: "apps/v1", Kind: kube.StatefulSetKind,
		Name: "sw-broker",
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{Name: "emqx-data"}},
		},
	})
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := isStatefulSetChild(un); err != nil {
			b.Fatal(err)
		}
	}
}

func Test_isStatefulSetChild_NoVolumeClaimTemplates(t *testing.T) {
	for name, spec := range map[string]map[string]any{
		"no templates field": {"serviceName": "db"},
		"empty templates":    {"serviceName": "db", "volumeClaimTemplates": []any{}},
	} {
		t.Run(name, func(t *testing.T) {
			matcher, err := isStatefulSetChild(&unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "StatefulSet",
				"metadata":   map[string]any{"name": "db"},
				"spec":       spec,
			}})
			require.NoError(t, err)
			// No matcher at all: the cache then skips this StatefulSet when it looks for inferred owners.
			assert.Nil(t, matcher)
		})
	}
}

func Test_isStatefulSetChild_NamesAreMatchedLiterally(t *testing.T) {
	matcher, err := isStatefulSetChild(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "StatefulSet",
		"metadata":   map[string]any{"name": "db"},
		"spec": map[string]any{
			"volumeClaimTemplates": []any{map[string]any{"metadata": map[string]any{"name": "data.v1"}}},
		},
	}})
	require.NoError(t, err)
	require.NotNil(t, matcher)
	assert.True(t, matcher(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "data.v1-db-0"}))
	// The dot in the template name is not a wildcard.
	assert.False(t, matcher(kube.ResourceKey{Kind: "PersistentVolumeClaim", Name: "dataXv1-db-0"}))
}
