package generators

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj/argo-cd/v3/applicationset/utils"
	"github.com/argoproj/argo-cd/v3/common"
	argoprojiov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/test"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

const (
	resourceAPIVersion = "mallard.io/v1"
	resourceKind       = "ducks"
	resourceName       = "quak"
)

func TestGenerateParamsForDuckType(t *testing.T) {
	clusters := []client.Object{
		&corev1.Secret{
			Kind:       "Secret",
			APIVersion: "v1",
			Name:       "staging-01",
			Namespace:  "namespace",
			Labels: map[string]string{
				"argocd.argoproj.io/secret-type": "cluster",
				"environment":                    "staging",
				"org":                            "foo",
			},
			Annotations: map[string]string{
				"foo.argoproj.io": "staging",
			},
			Data: map[string][]byte{
				"config": []byte("{}"),
				"name":   []byte("staging-01"),
				"server": []byte("https://staging-01.example.com"),
			},
			Type: corev1.SecretType("Opaque"),
		},
		&corev1.Secret{
			Kind:       "Secret",
			APIVersion: "v1",
			Name:       "production-01",
			Namespace:  "namespace",
			Labels: map[string]string{
				"argocd.argoproj.io/secret-type": "cluster",
				"environment":                    "production",
				"org":                            "bar",
			},
			Annotations: map[string]string{
				"foo.argoproj.io": "production",
			},
			Data: map[string][]byte{
				"config": []byte("{}"),
				"name":   []byte("production-01"),
				"server": []byte("https://production-01.example.com"),
			},
			Type: corev1.SecretType("Opaque"),
		},
	}

	duckType := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": resourceAPIVersion,
			"kind":       "Duck",
			"metadata": map[string]any{
				"name":      resourceName,
				"namespace": "namespace",
				"labels":    map[string]any{"duck": "all-species"},
			},
			"status": map[string]any{
				"decisions": []any{
					map[string]any{
						"clusterName": "staging-01",
					},
					map[string]any{
						"clusterName": "production-01",
					},
				},
			},
		},
	}

	duckTypeProdOnly := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": resourceAPIVersion,
			"kind":       "Duck",
			"metadata": map[string]any{
				"name":      resourceName,
				"namespace": "namespace",
				"labels":    map[string]any{"duck": "spotted"},
			},
			"status": map[string]any{
				"decisions": []any{
					map[string]any{
						"clusterName": "production-01",
					},
				},
			},
		},
	}

	duckTypeWithNonStringValues := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": resourceAPIVersion,
			"kind":       "Duck",
			"metadata": map[string]any{
				"name":      resourceName,
				"namespace": "namespace",
				"labels":    map[string]any{"duck": "all-species"},
			},
			"status": map[string]any{
				"decisions": []any{
					map[string]any{
						"clusterName": "staging-01",
						"reason":      "",
						"score":       int64(0),
					},
				},
			},
		},
	}

	duckTypeEmpty := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": resourceAPIVersion,
			"kind":       "Duck",
			"metadata": map[string]any{
				"name":      resourceName,
				"namespace": "namespace",
				"labels":    map[string]any{"duck": "canvasback"},
			},
			"status": map[string]any{},
		},
	}

	configMap := &corev1.ConfigMap{
		Name:      "my-configmap",
		Namespace: "namespace",
		Data: map[string]string{
			"apiVersion":    resourceAPIVersion,
			"kind":          resourceKind,
			"statusListKey": "decisions",
			"matchKey":      "clusterName",
		},
	}

	testCases := []struct {
		name          string
		configMapRef  string
		resourceName  string
		labelSelector metav1.LabelSelector
		resource      *unstructured.Unstructured
		values        map[string]string
		expected      []map[string]any
		expectedError error
	}{
		{
			name:          "no duck resource",
			resourceName:  "",
			resource:      duckType,
			values:        nil,
			expected:      []map[string]any{},
			expectedError: errors.New("there is a problem with the definition of the ClusterDecisionResource generator"),
		},
		/*** This does not work with the FAKE runtime client, fieldSelectors are broken.
		{
			name:          "invalid name for duck resource",
			resourceName:  resourceName + "-different",
			resource:      duckType,
			values:        nil,
			expected:      []map[string]string{},
			expectedError: fmt.Errorf("duck.mallard.io \"quak\" not found"),
		},
		***/
		{
			name:         "duck type generator resourceName",
			resourceName: resourceName,
			resource:     duckType,
			values:       nil,
			expected: []map[string]any{
				{"clusterName": "production-01", "metadata.labels.environment": "production", "metadata.labels.org": "bar", "metadata.annotations.foo.argoproj.io": "production", "name": "production-01", "server": "https://production-01.example.com"},

				{"clusterName": "staging-01", "metadata.labels.environment": "staging", "metadata.labels.org": "foo", "metadata.annotations.foo.argoproj.io": "staging", "name": "staging-01", "server": "https://staging-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:         "non-string values in cluster decisions are converted to strings",
			resourceName: resourceName,
			resource:     duckTypeWithNonStringValues,
			values:       nil,
			expected: []map[string]any{
				{"clusterName": "staging-01", "reason": "", "score": "0", "metadata.labels.environment": "staging", "metadata.labels.org": "foo", "metadata.annotations.foo.argoproj.io": "staging", "name": "staging-01", "server": "https://staging-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:         "production-only",
			resourceName: resourceName,
			resource:     duckTypeProdOnly,
			values: map[string]string{
				"foo": "bar",
			},
			expected: []map[string]any{
				{"clusterName": "production-01", "values.foo": "bar", "metadata.labels.environment": "production", "metadata.labels.org": "bar", "metadata.annotations.foo.argoproj.io": "production", "name": "production-01", "server": "https://production-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:          "duck type empty status",
			resourceName:  resourceName,
			resource:      duckTypeEmpty,
			values:        nil,
			expected:      nil,
			expectedError: nil,
		},
		{
			name:          "duck type empty status labelSelector.matchLabels",
			resourceName:  "",
			labelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"duck": "canvasback"}},
			resource:      duckTypeEmpty,
			values:        nil,
			expected:      nil,
			expectedError: nil,
		},
		{
			name:          "duck type generator labelSelector.matchLabels",
			resourceName:  "",
			labelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"duck": "all-species"}},
			resource:      duckType,
			values:        nil,
			expected: []map[string]any{
				{"clusterName": "production-01", "metadata.labels.environment": "production", "metadata.labels.org": "bar", "metadata.annotations.foo.argoproj.io": "production", "name": "production-01", "server": "https://production-01.example.com"},

				{"clusterName": "staging-01", "metadata.labels.environment": "staging", "metadata.labels.org": "foo", "metadata.annotations.foo.argoproj.io": "staging", "name": "staging-01", "server": "https://staging-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:          "production-only labelSelector.matchLabels",
			resourceName:  "",
			resource:      duckTypeProdOnly,
			labelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"duck": "spotted"}},
			values: map[string]string{
				"foo": "bar",
			},
			expected: []map[string]any{
				{"clusterName": "production-01", "values.foo": "bar", "metadata.labels.environment": "production", "metadata.labels.org": "bar", "metadata.annotations.foo.argoproj.io": "production", "name": "production-01", "server": "https://production-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:         "duck type generator labelSelector.matchExpressions",
			resourceName: "",
			labelSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "duck",
					Operator: "In",
					Values:   []string{"all-species", "marbled"},
				},
			}},
			resource: duckType,
			values:   nil,
			expected: []map[string]any{
				{"clusterName": "production-01", "metadata.labels.environment": "production", "metadata.labels.org": "bar", "metadata.annotations.foo.argoproj.io": "production", "name": "production-01", "server": "https://production-01.example.com"},

				{"clusterName": "staging-01", "metadata.labels.environment": "staging", "metadata.labels.org": "foo", "metadata.annotations.foo.argoproj.io": "staging", "name": "staging-01", "server": "https://staging-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:         "duck type generator resourceName and labelSelector.matchExpressions",
			resourceName: resourceName,
			labelSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "duck",
					Operator: "In",
					Values:   []string{"all-species", "marbled"},
				},
			}},
			resource:      duckType,
			values:        nil,
			expected:      nil,
			expectedError: errors.New("there is a problem with the definition of the ClusterDecisionResource generator"),
		},
	}

	// convert []client.Object to []runtime.Object, for use by kubefake package
	runtimeClusters := []runtime.Object{}
	for _, clientCluster := range clusters {
		runtimeClusters = append(runtimeClusters, clientCluster)
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			appClientset := kubefake.NewSimpleClientset(append(runtimeClusters, configMap)...)

			gvrToListKind := map[schema.GroupVersionResource]string{{
				Group:    "mallard.io",
				Version:  "v1",
				Resource: "ducks",
			}: "DuckList"}

			fakeDynClient := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, testCase.resource)

			clusterInformer, err := settings.NewClusterInformer(appClientset, "namespace")
			require.NoError(t, err)

			defer test.StartInformer(clusterInformer)()

			duckTypeGenerator := NewDuckTypeGenerator(t.Context(), fakeDynClient, appClientset, "namespace", clusterInformer)

			applicationSetInfo := argoprojiov1alpha1.ApplicationSet{
				Name: "set",
				Spec: argoprojiov1alpha1.ApplicationSetSpec{},
			}

			got, err := duckTypeGenerator.GenerateParams(&argoprojiov1alpha1.ApplicationSetGenerator{
				ClusterDecisionResource: &argoprojiov1alpha1.DuckTypeGenerator{
					ConfigMapRef:  "my-configmap",
					Name:          testCase.resourceName,
					LabelSelector: testCase.labelSelector,
					Values:        testCase.values,
				},
			}, &applicationSetInfo, nil)

			if testCase.expectedError != nil {
				require.EqualError(t, err, testCase.expectedError.Error())
			} else {
				require.NoError(t, err)
				assert.ElementsMatch(t, testCase.expected, got)
			}
		})
	}
}

func TestGenerateParamsForDuckTypeGoTemplate(t *testing.T) {
	clusters := []client.Object{
		&corev1.Secret{
			Kind:       "Secret",
			APIVersion: "v1",
			Name:       "staging-01",
			Namespace:  "namespace",
			Labels: map[string]string{
				"argocd.argoproj.io/secret-type": "cluster",
				"environment":                    "staging",
				"org":                            "foo",
			},
			Annotations: map[string]string{
				"foo.argoproj.io": "staging",
			},
			Data: map[string][]byte{
				"config": []byte("{}"),
				"name":   []byte("staging-01"),
				"server": []byte("https://staging-01.example.com"),
			},
			Type: corev1.SecretType("Opaque"),
		},
		&corev1.Secret{
			Kind:       "Secret",
			APIVersion: "v1",
			Name:       "production-01",
			Namespace:  "namespace",
			Labels: map[string]string{
				"argocd.argoproj.io/secret-type": "cluster",
				"environment":                    "production",
				"org":                            "bar",
			},
			Annotations: map[string]string{
				"foo.argoproj.io": "production",
			},
			Data: map[string][]byte{
				"config": []byte("{}"),
				"name":   []byte("production-01"),
				"server": []byte("https://production-01.example.com"),
			},
			Type: corev1.SecretType("Opaque"),
		},
	}

	duckType := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": resourceAPIVersion,
			"kind":       "Duck",
			"metadata": map[string]any{
				"name":      resourceName,
				"namespace": "namespace",
				"labels":    map[string]any{"duck": "all-species"},
			},
			"status": map[string]any{
				"decisions": []any{
					map[string]any{
						"clusterName": "staging-01",
					},
					map[string]any{
						"clusterName": "production-01",
					},
				},
			},
		},
	}

	duckTypeProdOnly := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": resourceAPIVersion,
			"kind":       "Duck",
			"metadata": map[string]any{
				"name":      resourceName,
				"namespace": "namespace",
				"labels":    map[string]any{"duck": "spotted"},
			},
			"status": map[string]any{
				"decisions": []any{
					map[string]any{
						"clusterName": "production-01",
					},
				},
			},
		},
	}

	duckTypeEmpty := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": resourceAPIVersion,
			"kind":       "Duck",
			"metadata": map[string]any{
				"name":      resourceName,
				"namespace": "namespace",
				"labels":    map[string]any{"duck": "canvasback"},
			},
			"status": map[string]any{},
		},
	}

	configMap := &corev1.ConfigMap{
		Name:      "my-configmap",
		Namespace: "namespace",
		Data: map[string]string{
			"apiVersion":    resourceAPIVersion,
			"kind":          resourceKind,
			"statusListKey": "decisions",
			"matchKey":      "clusterName",
		},
	}

	testCases := []struct {
		name          string
		configMapRef  string
		resourceName  string
		labelSelector metav1.LabelSelector
		resource      *unstructured.Unstructured
		values        map[string]string
		expected      []map[string]any
		expectedError error
	}{
		{
			name:          "no duck resource",
			resourceName:  "",
			resource:      duckType,
			values:        nil,
			expected:      []map[string]any{},
			expectedError: errors.New("there is a problem with the definition of the ClusterDecisionResource generator"),
		},
		/*** This does not work with the FAKE runtime client, fieldSelectors are broken.
		{
			name:          "invalid name for duck resource",
			resourceName:  resourceName + "-different",
			resource:      duckType,
			values:        nil,
			expected:      []map[string]string{},
			expectedError: fmt.Errorf("duck.mallard.io \"quak\" not found"),
		},
		***/
		{
			name:         "duck type generator resourceName",
			resourceName: resourceName,
			resource:     duckType,
			values:       nil,
			expected: []map[string]any{
				{"clusterName": "production-01", "metadata": map[string]any{"labels": map[string]string{"environment": "production", "org": "bar"}, "annotations": map[string]string{"foo.argoproj.io": "production"}}, "name": "production-01", "server": "https://production-01.example.com"},

				{"clusterName": "staging-01", "metadata": map[string]any{"labels": map[string]string{"environment": "staging", "org": "foo"}, "annotations": map[string]string{"foo.argoproj.io": "staging"}}, "name": "staging-01", "server": "https://staging-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:         "production-only",
			resourceName: resourceName,
			resource:     duckTypeProdOnly,
			values: map[string]string{
				"foo": "bar",
			},
			expected: []map[string]any{
				{"clusterName": "production-01", "values": map[string]string{"foo": "bar"}, "metadata": map[string]any{"labels": map[string]string{"environment": "production", "org": "bar"}, "annotations": map[string]string{"foo.argoproj.io": "production"}}, "name": "production-01", "server": "https://production-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:          "duck type empty status",
			resourceName:  resourceName,
			resource:      duckTypeEmpty,
			values:        nil,
			expected:      nil,
			expectedError: nil,
		},
		{
			name:          "duck type empty status labelSelector.matchLabels",
			resourceName:  "",
			labelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"duck": "canvasback"}},
			resource:      duckTypeEmpty,
			values:        nil,
			expected:      nil,
			expectedError: nil,
		},
		{
			name:          "duck type generator labelSelector.matchLabels",
			resourceName:  "",
			labelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"duck": "all-species"}},
			resource:      duckType,
			values:        nil,
			expected: []map[string]any{
				{"clusterName": "production-01", "metadata": map[string]any{"labels": map[string]string{"environment": "production", "org": "bar"}, "annotations": map[string]string{"foo.argoproj.io": "production"}}, "name": "production-01", "server": "https://production-01.example.com"},

				{"clusterName": "staging-01", "metadata": map[string]any{"labels": map[string]string{"environment": "staging", "org": "foo"}, "annotations": map[string]string{"foo.argoproj.io": "staging"}}, "name": "staging-01", "server": "https://staging-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:          "production-only labelSelector.matchLabels",
			resourceName:  "",
			resource:      duckTypeProdOnly,
			labelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"duck": "spotted"}},
			values: map[string]string{
				"foo": "bar",
			},
			expected: []map[string]any{
				{"clusterName": "production-01", "values": map[string]string{"foo": "bar"}, "metadata": map[string]any{"labels": map[string]string{"environment": "production", "org": "bar"}, "annotations": map[string]string{"foo.argoproj.io": "production"}}, "name": "production-01", "server": "https://production-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:         "duck type generator labelSelector.matchExpressions",
			resourceName: "",
			labelSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "duck",
					Operator: "In",
					Values:   []string{"all-species", "marbled"},
				},
			}},
			resource: duckType,
			values:   nil,
			expected: []map[string]any{
				{"clusterName": "production-01", "metadata": map[string]any{"labels": map[string]string{"environment": "production", "org": "bar"}, "annotations": map[string]string{"foo.argoproj.io": "production"}}, "name": "production-01", "server": "https://production-01.example.com"},

				{"clusterName": "staging-01", "metadata": map[string]any{"labels": map[string]string{"environment": "staging", "org": "foo"}, "annotations": map[string]string{"foo.argoproj.io": "staging"}}, "name": "staging-01", "server": "https://staging-01.example.com"},
			},
			expectedError: nil,
		},
		{
			name:         "duck type generator resourceName and labelSelector.matchExpressions",
			resourceName: resourceName,
			labelSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "duck",
					Operator: "In",
					Values:   []string{"all-species", "marbled"},
				},
			}},
			resource:      duckType,
			values:        nil,
			expected:      nil,
			expectedError: errors.New("there is a problem with the definition of the ClusterDecisionResource generator"),
		},
	}

	// convert []client.Object to []runtime.Object, for use by kubefake package
	runtimeClusters := []runtime.Object{}
	for _, clientCluster := range clusters {
		runtimeClusters = append(runtimeClusters, clientCluster)
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			appClientset := kubefake.NewSimpleClientset(append(runtimeClusters, configMap)...)

			gvrToListKind := map[schema.GroupVersionResource]string{{
				Group:    "mallard.io",
				Version:  "v1",
				Resource: "ducks",
			}: "DuckList"}

			fakeDynClient := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, testCase.resource)

			clusterInformer, err := settings.NewClusterInformer(appClientset, "namespace")
			require.NoError(t, err)

			defer test.StartInformer(clusterInformer)()

			duckTypeGenerator := NewDuckTypeGenerator(t.Context(), fakeDynClient, appClientset, "namespace", clusterInformer)

			applicationSetInfo := argoprojiov1alpha1.ApplicationSet{
				Name: "set",
				Spec: argoprojiov1alpha1.ApplicationSetSpec{
					GoTemplate: true,
				},
			}

			got, err := duckTypeGenerator.GenerateParams(&argoprojiov1alpha1.ApplicationSetGenerator{
				ClusterDecisionResource: &argoprojiov1alpha1.DuckTypeGenerator{
					ConfigMapRef:  "my-configmap",
					Name:          testCase.resourceName,
					LabelSelector: testCase.labelSelector,
					Values:        testCase.values,
				},
			}, &applicationSetInfo, nil)

			if testCase.expectedError != nil {
				require.EqualError(t, err, testCase.expectedError.Error())
			} else {
				require.NoError(t, err)
				assert.ElementsMatch(t, testCase.expected, got)
			}
		})
	}
}

func TestAddClusterMetadataParamsExcludesReservedAnnotations(t *testing.T) {
	t.Parallel()

	cluster := &utils.ClusterSpecifier{
		Name:   "production-01",
		Server: "https://production-01.example.com",
		Labels: map[string]string{"environment": "production"},
		Annotations: map[string]string{
			"foo.argoproj.io":                                "production",
			argoprojiov1alpha1.AnnotationKeyRefresh:          string(argoprojiov1alpha1.RefreshTypeNormal),
			argoprojiov1alpha1.AnnotationKeyRefreshTimestamp: "2026-01-01T00:00:00Z",
			argoprojiov1alpha1.AnnotationKeyHydrate:          string(argoprojiov1alpha1.RefreshTypeNormal),
			argoprojiov1alpha1.AnnotationKeyHydrateTimestamp: "2026-01-01T00:00:00Z",
			common.AnnotationKeyAppInstance:                  "argocd:argoproj.io/Secret:argocd/production-01",
			common.AnnotationInstallationID:                  "my-install",
			corev1.LastAppliedConfigAnnotation:               "{}",
		},
	}

	t.Run("fasttemplate", func(t *testing.T) {
		t.Parallel()
		params := map[string]any{}
		addClusterMetadataParams(false, params, cluster.Labels, cluster.Annotations)

		assert.Equal(t, map[string]any{
			"metadata.annotations.foo.argoproj.io": "production",
			"metadata.labels.environment":          "production",
		}, params)
	})

	t.Run("goTemplate", func(t *testing.T) {
		t.Parallel()
		params := map[string]any{}
		addClusterMetadataParams(true, params, cluster.Labels, cluster.Annotations)

		assert.Equal(t, map[string]any{
			"metadata": map[string]any{
				"annotations": map[string]string{"foo.argoproj.io": "production"},
				"labels":      map[string]string{"environment": "production"},
			},
		}, params)
	})
}

func TestAddClusterMetadataParamsClusterWithoutLabels(t *testing.T) {
	t.Parallel()

	cluster := &utils.ClusterSpecifier{
		Name:   "production-01",
		Server: "https://production-01.example.com",
	}

	t.Run("fasttemplate", func(t *testing.T) {
		t.Parallel()
		params := map[string]any{}
		addClusterMetadataParams(false, params, cluster.Labels, cluster.Annotations)

		assert.Empty(t, params)
	})

	t.Run("goTemplate", func(t *testing.T) {
		t.Parallel()
		params := map[string]any{}
		addClusterMetadataParams(true, params, cluster.Labels, cluster.Annotations)

		assert.Equal(t, map[string]any{
			"metadata": map[string]any{
				"annotations": map[string]string{},
				"labels":      map[string]string{},
			},
		}, params)

		for _, tmpl := range []string{
			`{{ if .metadata.labels }}labels{{ else }}none{{ end }}`,
			`{{ range $k, $v := .metadata.annotations }}{{ $k }}{{ end }}`,
		} {
			_, err := (&utils.Render{}).Replace(tmpl, params, true, []string{"missingkey=error"})
			require.NoError(t, err, tmpl)
		}
	})
}
