package utils

import (
	"encoding/json"
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	argodiff "github.com/argoproj/argo-cd/v3/util/argo/diff"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
)

func Test_applyIgnoreDifferences(t *testing.T) {
	t.Parallel()

	appMeta := metav1.TypeMeta{
		APIVersion: v1alpha1.ApplicationSchemaGroupVersionKind.GroupVersion().String(),
		Kind:       v1alpha1.ApplicationSchemaGroupVersionKind.Kind,
	}
	testCases := []struct {
		name              string
		ignoreDifferences v1alpha1.ApplicationSetIgnoreDifferences
		foundApp          string
		generatedApp      string
		expectedApp       string
	}{
		{
			name: "empty ignoreDifferences",
			foundApp: `
spec: {}`,
			generatedApp: `
spec: {}`,
			expectedApp: `
spec: {}`,
		},
		{
			// For this use case: https://github.com/argoproj/argo-cd/issues/9101#issuecomment-1191138278
			name: "ignore target revision with jq",
			ignoreDifferences: v1alpha1.ApplicationSetIgnoreDifferences{
				{JQPathExpressions: []string{".spec.source.targetRevision"}},
			},
			foundApp: `
spec:
  source:
    targetRevision: foo`,
			generatedApp: `
spec:
  source:
    targetRevision: bar`,
			expectedApp: `
spec:
  source:
    targetRevision: foo`,
		},
		{
			// For this use case: https://github.com/argoproj/argo-cd/issues/9101#issuecomment-1103593714
			name: "ignore helm parameter with jq",
			ignoreDifferences: v1alpha1.ApplicationSetIgnoreDifferences{
				{JQPathExpressions: []string{`.spec.source.helm.parameters | select(.name == "image.tag")`}},
			},
			foundApp: `
spec:
  source:
    helm:
      parameters:
      - name: image.tag
        value: test
      - name: another
        value: value`,
			generatedApp: `
spec:
  source:
    helm:
      parameters:
      - name: image.tag
        value: v1.0.0
      - name: another
        value: value`,
			expectedApp: `
spec:
  source:
    helm:
      parameters:
      - name: image.tag
        value: test
      - name: another
        value: value`,
		},
		{
			// For this use case: https://github.com/argoproj/argo-cd/issues/9101#issuecomment-1191138278
			name: "ignore auto-sync in appset when it's not in the cluster with jq",
			ignoreDifferences: v1alpha1.ApplicationSetIgnoreDifferences{
				{JQPathExpressions: []string{".spec.syncPolicy.automated"}},
			},
			foundApp: `
spec:
  syncPolicy:
    retry:
      limit: 5`,
			generatedApp: `
spec:
  syncPolicy:
    automated:
      selfHeal: true
    retry:
      limit: 5`,
			expectedApp: `
spec:
  syncPolicy:
    retry:
      limit: 5`,
		},
		{
			name: "ignore auto-sync in the cluster when it's not in the appset with jq",
			ignoreDifferences: v1alpha1.ApplicationSetIgnoreDifferences{
				{JQPathExpressions: []string{".spec.syncPolicy.automated"}},
			},
			foundApp: `
spec:
  syncPolicy:
    automated:
      selfHeal: true
    retry:
      limit: 5`,
			generatedApp: `
spec:
  syncPolicy:
    retry:
      limit: 5`,
			expectedApp: `
spec:
  syncPolicy:
    automated:
      selfHeal: true
    retry:
      limit: 5`,
		},
		{
			// For this use case: https://github.com/argoproj/argo-cd/issues/9101#issuecomment-1420656537
			name: "ignore a one-off annotation with jq",
			ignoreDifferences: v1alpha1.ApplicationSetIgnoreDifferences{
				{JQPathExpressions: []string{`.metadata.annotations | select(.["foo.bar"] == "baz")`}},
			},
			foundApp: `
metadata:
  annotations:
    foo.bar: baz
    some.other: annotation`,
			generatedApp: `
metadata:
  annotations:
    some.other: annotation`,
			expectedApp: `
metadata:
  annotations:
    foo.bar: baz
    some.other: annotation`,
		},
		{
			// For this use case: https://github.com/argoproj/argo-cd/issues/9101#issuecomment-1515672638
			name: "ignore the source.plugin field with a json pointer",
			ignoreDifferences: v1alpha1.ApplicationSetIgnoreDifferences{
				{JSONPointers: []string{"/spec/source/plugin"}},
			},
			foundApp: `
spec:
  source:
    plugin:
      parameters:
      - name: url
        string: https://example.com`,
			generatedApp: `
spec:
  source:
    plugin:
      parameters:
      - name: url
        string: https://example.com/wrong`,
			expectedApp: `
spec:
  source:
    plugin:
      parameters:
      - name: url
        string: https://example.com`,
		},
		{
			// For this use case: https://github.com/argoproj/argo-cd/pull/14743#issuecomment-1761954799
			name: "ignore parameters added to a multi-source app in the cluster",
			ignoreDifferences: v1alpha1.ApplicationSetIgnoreDifferences{
				{JQPathExpressions: []string{`.spec.sources[] | select(.repoURL | contains("test-repo")).helm.parameters`}},
			},
			foundApp: `
spec:
  sources:
  - repoURL: https://git.example.com/test-org/test-repo
    helm:
      parameters:
      - name: test
        value: hi`,
			generatedApp: `
spec:
  sources:
  - repoURL: https://git.example.com/test-org/test-repo`,
			expectedApp: `
spec:
  sources:
  - repoURL: https://git.example.com/test-org/test-repo
    helm:
      parameters:
      - name: test
        value: hi`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			foundApp := v1alpha1.Application{TypeMeta: appMeta}
			err := yaml.Unmarshal([]byte(tc.foundApp), &foundApp)
			require.NoError(t, err, tc.foundApp)
			generatedApp := v1alpha1.Application{TypeMeta: appMeta}
			err = yaml.Unmarshal([]byte(tc.generatedApp), &generatedApp)
			require.NoError(t, err, tc.generatedApp)
			diffConfig, err := BuildIgnoreDiffConfig(tc.ignoreDifferences, normalizers.IgnoreNormalizerOpts{})
			require.NoError(t, err)
			err = applyIgnoreDifferences(diffConfig, &foundApp, &generatedApp)
			require.NoError(t, err)
			yamlFound, err := yaml.Marshal(tc.foundApp)
			require.NoError(t, err)
			yamlExpected, err := yaml.Marshal(tc.expectedApp)
			require.NoError(t, err)
			assert.YAMLEq(t, string(yamlExpected), string(yamlFound))
		})
	}
}

// https://github.com/argoproj/argo-cd/issues/29066
//
// A tool like argocd-image-updater patches spec.source.kustomize.images directly onto the live
// Application. An ignoreApplicationDifferences rule on that path is supposed to make the
// ApplicationSet controller leave it alone. Removing the ignored field leaves an empty-but-present
// Kustomize struct on the live side (the generated side, built from a template with no kustomize
// block, has a nil pointer instead) unless that leftover is renormalized away — otherwise
// CreateOrUpdate sees a spurious diff and patches "kustomize": null over the image updater's write.
func TestCreateOrUpdateDoesNotRevertIgnoredKustomizeImages(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	live := &v1alpha1.Application{
		APIVersion: "argoproj.io/v1alpha1", Kind: "Application",
		Name: "demo-dev", Namespace: "argocd",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
				Path:    "kustomize-guestbook",
				Kustomize: &v1alpha1.ApplicationSourceKustomize{
					Images: []v1alpha1.KustomizeImage{"gcr.io/heptio-images/ks-guestbook-demo:0.2"},
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "guestbook",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Source.Kustomize = nil // template has no kustomize block
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	ignore := v1alpha1.ApplicationSetIgnoreDifferences{
		{JSONPointers: []string{"/spec/source/kustomize/images"}},
	}
	diffConfig, err := BuildIgnoreDiffConfig(ignore, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live.DeepCopy()).Build()
	obj := live.DeepCopy()
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)

	require.Equal(t, controllerutil.OperationResultNone, op,
		"CreateOrUpdate must not patch when the only diff is on a field covered by ignoreApplicationDifferences")

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	require.NotNil(t, persisted.Spec.Source.Kustomize, "the ignored kustomize.images override must survive in the cluster")
	require.Equal(t, live.Spec.Source.Kustomize.Images, persisted.Spec.Source.Kustomize.Images)
}

// https://github.com/argoproj/argo-cd/issues/29066
//
// Same scenario as TestCreateOrUpdateDoesNotRevertIgnoredKustomizeImages, but for a multi-source
// Application: argocd-image-updater patches spec.sources[N].kustomize.images and the
// ignoreApplicationDifferences rule targets that path. The renormalization must collapse the
// empty-but-present Kustomize struct left behind on the live side for the sources[] path too,
// otherwise CreateOrUpdate patches "kustomize": null over the image updater's write.
func TestCreateOrUpdateDoesNotRevertIgnoredKustomizeImagesMultiSource(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	live := &v1alpha1.Application{
		APIVersion: "argoproj.io/v1alpha1", Kind: "Application",
		Name: "demo-dev", Namespace: "argocd",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Sources: v1alpha1.ApplicationSources{
				{
					RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
					Path:    "helm-guestbook",
				},
				{
					RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
					Path:    "kustomize-guestbook",
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: []v1alpha1.KustomizeImage{"gcr.io/heptio-images/ks-guestbook-demo:0.2"},
					},
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "guestbook",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Sources[1].Kustomize = nil // template has no kustomize block on this source
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	ignore := v1alpha1.ApplicationSetIgnoreDifferences{
		{JSONPointers: []string{"/spec/sources/1/kustomize/images"}},
	}
	diffConfig, err := BuildIgnoreDiffConfig(ignore, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live.DeepCopy()).Build()
	obj := live.DeepCopy()
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)

	require.Equal(t, controllerutil.OperationResultNone, op,
		"CreateOrUpdate must not patch when the only diff is on a field covered by ignoreApplicationDifferences")

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	require.NotNil(t, persisted.Spec.Sources[1].Kustomize, "the ignored kustomize.images override must survive in the cluster")
	require.Equal(t, live.Spec.Sources[1].Kustomize.Images, persisted.Spec.Sources[1].Kustomize.Images)
}

func newTestAppClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// https://github.com/argoproj/argo-cd/issues/22803
//
// When ignoreApplicationDifferences ignores spec.sources[].targetRevision via jqPathExpressions
// and another field inside spec.sources[] (e.g. helm.valuesObject) changes, CreateOrUpdate must
// apply the valuesObject change while preserving the live targetRevision instead of stripping it
// via RFC 7396 Merge Patch array replacement.
func TestCreateOrUpdatePreservesIgnoredTargetRevisionInMultiSource(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "trivy-dev",
		Namespace:       "argocd",
		ResourceVersion: "1",
		Spec: v1alpha1.ApplicationSpec{
			Project: "project-clusters",
			Destination: v1alpha1.ApplicationDestination{
				Name:      "dev-cluster",
				Namespace: "trivy",
			},
			Sources: v1alpha1.ApplicationSources{
				{
					Name:           "trivy-operator",
					RepoURL:        "https://aquasecurity.github.io/helm-charts/",
					TargetRevision: "0.27.0-live-override",
					Chart:          "trivy-operator",
					Ref:            "trivy-operator",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ValuesObject: &runtime.RawExtension{
							Raw: []byte(`{"targetWorkloads":"pod,replicaset"}`),
						},
					},
				},
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Sources[0].TargetRevision = "0.28.0"
	generated.Spec.Sources[0].Helm.ValuesObject = &runtime.RawExtension{
		Raw: []byte(`{"targetWorkloads":"pod,replicaset,job"}`),
	}
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JQPathExpressions: []string{".spec.sources[]?|.targetRevision", ".spec.source?|.targetRevision"}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, controllerutil.OperationResultUpdated, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))

	// Both the out-parameter obj and the persisted cluster object must reflect the complete merged state.
	for _, app := range []*v1alpha1.Application{obj, persisted} {
		require.Len(t, app.Spec.Sources, 1)
		assert.Equal(t, "0.27.0-live-override", app.Spec.Sources[0].TargetRevision)
		assert.JSONEq(t, `{"targetWorkloads":"pod,replicaset,job"}`, string(app.Spec.Sources[0].Helm.ValuesObject.Raw))
	}

	// A subsequent reconcile with the same desired state must converge without patching again.
	second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
		second.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, op2)
}

// https://github.com/argoproj/argo-cd/issues/22803 (v3.6.3 helm.parameters[] reproduction)
//
// Ignoring .value of a selected helm parameter while modifying sibling parameters or adding a
// new parameter (both appended and prepended) must preserve the ignored parameter's live value.
func TestCreateOrUpdatePreservesIgnoredHelmParameterValue(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "my-app-dev",
		Namespace:       "argocd",
		ResourceVersion: "1",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			SyncPolicy: &v1alpha1.SyncPolicy{
				Automated: &v1alpha1.SyncPolicyAutomated{Prune: ptr.To(true)},
			},
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
				Path:    "helm-guestbook",
				Helm: &v1alpha1.ApplicationSourceHelm{
					Parameters: []v1alpha1.HelmParameter{
						{Name: "appRevision", Value: "1.2.3-live"},
						{Name: "bar", Value: "old-bar"},
					},
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "guestbook",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.SyncPolicy = nil
	generated.Spec.Source.Helm.Parameters = []v1alpha1.HelmParameter{
		{Name: "prepended", Value: "first"},
		{Name: "appRevision", Value: "1.0.0-desired"},
		{Name: "bar", Value: "new-bar"},
		{Name: "baz", Value: "new-baz"},
	}
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JSONPointers: []string{"/spec/syncPolicy"}},
		{JQPathExpressions: []string{`.|select(.metadata.name|test("dev|sit|pte|ppe"))|.spec.source.helm.parameters[]|select(.name|test("Revision"))|.value`}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, controllerutil.OperationResultUpdated, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	require.NotNil(t, persisted.Spec.SyncPolicy)
	require.NotNil(t, persisted.Spec.SyncPolicy.Automated)
	assert.Equal(t, ptr.To(true), persisted.Spec.SyncPolicy.Automated.Prune)
	assert.Equal(t, []v1alpha1.HelmParameter{
		{Name: "prepended", Value: "first"},
		{Name: "appRevision", Value: "1.2.3-live"},
		{Name: "bar", Value: "new-bar"},
		{Name: "baz", Value: "new-baz"},
	}, persisted.Spec.Source.Helm.Parameters)

	// Reconciling again must be a no-op.
	second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
		second.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, op2)
}

// Adding a brand-new element to spec.sources[] while modifying an existing element must preserve
// live's ignored targetRevision on the existing element AND keep desired's targetRevision on the
// newly added element (never writing an empty targetRevision for a new source).
func TestCreateOrUpdateMultiSourceAddElementPreservesDesiredIgnoredFields(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "multi-add",
		Namespace:       "argocd",
		ResourceVersion: "1",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Sources: v1alpha1.ApplicationSources{
				{
					RepoURL:        "https://charts.example.com",
					Chart:          "chart-a",
					TargetRevision: "1.0",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ValuesObject: &runtime.RawExtension{Raw: []byte(`{"replicas":1}`)},
					},
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Sources = v1alpha1.ApplicationSources{
		{
			RepoURL:        "https://charts.example.com",
			Chart:          "chart-a",
			TargetRevision: "2.0",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValuesObject: &runtime.RawExtension{Raw: []byte(`{"replicas":3}`)},
			},
		},
		{
			RepoURL:        "https://charts.example.com",
			Chart:          "chart-b",
			TargetRevision: "3.0",
		},
	}
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JQPathExpressions: []string{".spec.sources[]?|.targetRevision"}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, controllerutil.OperationResultUpdated, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	require.Len(t, persisted.Spec.Sources, 2)
	assert.Equal(t, "chart-a", persisted.Spec.Sources[0].Chart)
	assert.Equal(t, "1.0", persisted.Spec.Sources[0].TargetRevision)
	assert.JSONEq(t, `{"replicas":3}`, string(persisted.Spec.Sources[0].Helm.ValuesObject.Raw))
	assert.Equal(t, "chart-b", persisted.Spec.Sources[1].Chart)
	assert.Equal(t, "3.0", persisted.Spec.Sources[1].TargetRevision)

	second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
		second.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, op2)
}

// Deleting either the first or last source from spec.sources[] must remove the deleted source
// and preserve the remaining source's own live ignored targetRevision without cross-contaminating
// revisions across array indices.
func TestCreateOrUpdateMultiSourceDeleteElement(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name               string
		keepChart          string
		expectedLiveRev    string
		desiredSources     v1alpha1.ApplicationSources
		expectedValuesJSON string
	}{
		{
			name:            "delete first source and modify remaining second source",
			keepChart:       "chart-b",
			expectedLiveRev: "2.0",
			desiredSources: v1alpha1.ApplicationSources{
				{
					RepoURL:        "https://charts.example.com",
					Chart:          "chart-b",
					TargetRevision: "9.9",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ValuesObject: &runtime.RawExtension{Raw: []byte(`{"env":"prod"}`)},
					},
				},
			},
			expectedValuesJSON: `{"env":"prod"}`,
		},
		{
			name:            "delete second source and modify remaining first source",
			keepChart:       "chart-a",
			expectedLiveRev: "1.0",
			desiredSources: v1alpha1.ApplicationSources{
				{
					RepoURL:        "https://charts.example.com",
					Chart:          "chart-a",
					TargetRevision: "9.9",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ValuesObject: &runtime.RawExtension{Raw: []byte(`{"env":"staging"}`)},
					},
				},
			},
			expectedValuesJSON: `{"env":"staging"}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			live := &v1alpha1.Application{
				APIVersion:      "argoproj.io/v1alpha1",
				Kind:            "Application",
				Name:            "multi-delete",
				Namespace:       "argocd",
				ResourceVersion: "1",
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
					Sources: v1alpha1.ApplicationSources{
						{
							RepoURL:        "https://charts.example.com",
							Chart:          "chart-a",
							TargetRevision: "1.0",
							Helm: &v1alpha1.ApplicationSourceHelm{
								ValuesObject: &runtime.RawExtension{Raw: []byte(`{"env":"dev"}`)},
							},
						},
						{
							RepoURL:        "https://charts.example.com",
							Chart:          "chart-b",
							TargetRevision: "2.0",
							Helm: &v1alpha1.ApplicationSourceHelm{
								ValuesObject: &runtime.RawExtension{Raw: []byte(`{"env":"dev"}`)},
							},
						},
					},
					Destination: v1alpha1.ApplicationDestination{
						Server: "https://kubernetes.default.svc", Namespace: "default",
					},
				},
			}

			generated := live.DeepCopy()
			generated.Spec.Sources = tc.desiredSources
			generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

			diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
				{JQPathExpressions: []string{".spec.sources[]?|.targetRevision"}},
			}, normalizers.IgnoreNormalizerOpts{})
			require.NoError(t, err)

			c := newTestAppClient(t, live.DeepCopy())
			obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
			op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
				obj.Spec = generated.Spec
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, controllerutil.OperationResultUpdated, op)

			persisted := &v1alpha1.Application{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
			require.Len(t, persisted.Spec.Sources, 1)
			assert.Equal(t, tc.keepChart, persisted.Spec.Sources[0].Chart)
			assert.Equal(t, tc.expectedLiveRev, persisted.Spec.Sources[0].TargetRevision)
			assert.JSONEq(t, tc.expectedValuesJSON, string(persisted.Spec.Sources[0].Helm.ValuesObject.Raw))

			second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
			op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
				second.Spec = generated.Spec
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, controllerutil.OperationResultNone, op2)
		})
	}
}

// When jqPathExpressions ignores an entire array element (rather than a single field within it),
// updating sibling elements must preserve live's ignored element and not re-introduce desired-only
// ignored elements absent from live.
func TestCreateOrUpdateWholeArrayElementIgnoreRule(t *testing.T) {
	t.Parallel()

	t.Run("preserves live ignored element while updating and adding siblings", func(t *testing.T) {
		t.Parallel()

		live := &v1alpha1.Application{
			APIVersion:      "argoproj.io/v1alpha1",
			Kind:            "Application",
			Name:            "whole-elem-live",
			Namespace:       "argocd",
			ResourceVersion: "1",
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
					Path:    "helm-guestbook",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{Name: "a", Value: "1"},
							{Name: "ignored", Value: "live-secret"},
							{Name: "b", Value: "2"},
						},
					},
				},
				Destination: v1alpha1.ApplicationDestination{
					Server: "https://kubernetes.default.svc", Namespace: "default",
				},
			},
		}

		generated := live.DeepCopy()
		generated.Spec.Source.Helm.Parameters = []v1alpha1.HelmParameter{
			{Name: "a", Value: "1-updated"},
			{Name: "b", Value: "2"},
			{Name: "c", Value: "3"},
		}
		generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

		diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
			{JQPathExpressions: []string{`.spec.source.helm.parameters[] | select(.name == "ignored")`}},
		}, normalizers.IgnoreNormalizerOpts{})
		require.NoError(t, err)

		c := newTestAppClient(t, live.DeepCopy())
		obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
		op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
			obj.Spec = generated.Spec
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, controllerutil.OperationResultUpdated, op)

		persisted := &v1alpha1.Application{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
		assert.Equal(t, []v1alpha1.HelmParameter{
			{Name: "a", Value: "1-updated"},
			{Name: "ignored", Value: "live-secret"},
			{Name: "b", Value: "2"},
			{Name: "c", Value: "3"},
		}, persisted.Spec.Source.Helm.Parameters)

		second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
		op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
			second.Spec = generated.Spec
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, controllerutil.OperationResultNone, op2)
	})

	t.Run("does not re-add desired-only ignored element absent in live", func(t *testing.T) {
		t.Parallel()

		live := &v1alpha1.Application{
			APIVersion:      "argoproj.io/v1alpha1",
			Kind:            "Application",
			Name:            "whole-elem-desired-only",
			Namespace:       "argocd",
			ResourceVersion: "1",
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
					Path:    "helm-guestbook",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{Name: "a", Value: "1"},
						},
					},
				},
				Destination: v1alpha1.ApplicationDestination{
					Server: "https://kubernetes.default.svc", Namespace: "default",
				},
			},
		}

		generated := live.DeepCopy()
		generated.Spec.Source.Helm.Parameters = []v1alpha1.HelmParameter{
			{Name: "a", Value: "2"},
			{Name: "ignored", Value: "desired-only"},
		}
		generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

		diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
			{JQPathExpressions: []string{`.spec.source.helm.parameters[] | select(.name == "ignored")`}},
		}, normalizers.IgnoreNormalizerOpts{})
		require.NoError(t, err)

		c := newTestAppClient(t, live.DeepCopy())
		obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
		op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
			obj.Spec = generated.Spec
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, controllerutil.OperationResultUpdated, op)

		persisted := &v1alpha1.Application{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
		assert.Equal(t, []v1alpha1.HelmParameter{
			{Name: "a", Value: "2"},
		}, persisted.Spec.Source.Helm.Parameters)
	})
}

// When only ignored fields differ, CreateOrUpdate must return OperationResultNone without issuing
// a Patch, leaving the live object and its ResourceVersion untouched.
func TestCreateOrUpdateOnlyIgnoredFieldsDifferSkipsPatch(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "no-patch",
		Namespace:       "argocd",
		ResourceVersion: "42",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Sources: v1alpha1.ApplicationSources{
				{
					RepoURL:        "https://charts.example.com",
					Chart:          "my-chart",
					TargetRevision: "1.2.3-live",
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Sources[0].TargetRevision = "2.0.0-desired"
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JQPathExpressions: []string{".spec.sources[]?|.targetRevision"}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	assert.Equal(t, "42", persisted.ResourceVersion)
	assert.Equal(t, "1.2.3-live", persisted.Spec.Sources[0].TargetRevision)
}

// Verify zero regression for jsonPointers (including object fields, omitted desired-only ignored
// fields, and array element subfields) and managedFieldsManagers.
func TestCreateOrUpdateJSONPointersAndManagedFieldsManagers(t *testing.T) {
	t.Parallel()

	t.Run("jsonPointers preserves live targetRevision and omits desired-only syncPolicy.automated", func(t *testing.T) {
		t.Parallel()

		live := &v1alpha1.Application{
			APIVersion:      "argoproj.io/v1alpha1",
			Kind:            "Application",
			Name:            "json-ptr-app",
			Namespace:       "argocd",
			ResourceVersion: "1",
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
					Path:           "old-path",
					TargetRevision: "live-rev",
				},
				Destination: v1alpha1.ApplicationDestination{
					Server: "https://kubernetes.default.svc", Namespace: "default",
				},
			},
		}

		generated := live.DeepCopy()
		generated.Spec.Source.Path = "new-path"
		generated.Spec.Source.TargetRevision = "desired-rev"
		generated.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
			Automated: &v1alpha1.SyncPolicyAutomated{SelfHeal: ptr.To(true)},
			Retry:     &v1alpha1.RetryStrategy{Limit: 5},
		}
		generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

		diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
			{JSONPointers: []string{"/spec/source/targetRevision", "/spec/syncPolicy/automated"}},
		}, normalizers.IgnoreNormalizerOpts{})
		require.NoError(t, err)

		c := newTestAppClient(t, live.DeepCopy())
		obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
		op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
			obj.Spec = generated.Spec
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, controllerutil.OperationResultUpdated, op)

		persisted := &v1alpha1.Application{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
		assert.Equal(t, "new-path", persisted.Spec.Source.Path)
		assert.Equal(t, "live-rev", persisted.Spec.Source.TargetRevision)
		require.NotNil(t, persisted.Spec.SyncPolicy)
		assert.Nil(t, persisted.Spec.SyncPolicy.Automated)
		require.NotNil(t, persisted.Spec.SyncPolicy.Retry)
		assert.Equal(t, int64(5), persisted.Spec.SyncPolicy.Retry.Limit)
	})

	t.Run("jsonPointers preserves live kustomize.images in multi-source when another source changes", func(t *testing.T) {
		t.Parallel()

		live := &v1alpha1.Application{
			APIVersion:      "argoproj.io/v1alpha1",
			Kind:            "Application",
			Name:            "json-ptr-multi-kustomize",
			Namespace:       "argocd",
			ResourceVersion: "1",
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
						Path:    "helm-guestbook-old",
					},
					{
						RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
						Path:    "kustomize-guestbook",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: []v1alpha1.KustomizeImage{"gcr.io/heptio-images/ks-guestbook-demo:0.2"},
						},
					},
				},
				Destination: v1alpha1.ApplicationDestination{
					Server: "https://kubernetes.default.svc", Namespace: "guestbook",
				},
			},
		}

		generated := live.DeepCopy()
		generated.Spec.Sources[0].Path = "helm-guestbook-new"
		generated.Spec.Sources[1].Kustomize = nil
		generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

		diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
			{JSONPointers: []string{"/spec/sources/1/kustomize/images"}},
		}, normalizers.IgnoreNormalizerOpts{})
		require.NoError(t, err)

		c := newTestAppClient(t, live.DeepCopy())
		obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
		op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
			obj.Spec = generated.Spec
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, controllerutil.OperationResultUpdated, op)

		persisted := &v1alpha1.Application{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
		assert.Equal(t, "helm-guestbook-new", persisted.Spec.Sources[0].Path)
		require.NotNil(t, persisted.Spec.Sources[1].Kustomize)
		assert.Equal(t, live.Spec.Sources[1].Kustomize.Images, persisted.Spec.Sources[1].Kustomize.Images)
	})

	t.Run("managedFieldsManagers preserves manager-owned field while patching sibling changes", func(t *testing.T) {
		t.Parallel()

		live := &v1alpha1.Application{
			APIVersion:      "argoproj.io/v1alpha1",
			Kind:            "Application",
			Name:            "managed-fields-app",
			Namespace:       "argocd",
			ResourceVersion: "1",
			ManagedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:    "external-updater",
					Operation:  metav1.ManagedFieldsOperationApply,
					APIVersion: "argoproj.io/v1alpha1",
					FieldsType: "FieldsV1",
					FieldsV1:   metav1.NewFieldsV1(`{"f:spec":{"f:source":{"f:targetRevision":{}}}}`),
				},
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://github.com/argoproj/argocd-example-apps.git",
					Path:           "old-path",
					TargetRevision: "v2.0.0-external",
				},
				Destination: v1alpha1.ApplicationDestination{
					Server: "https://kubernetes.default.svc", Namespace: "default",
				},
			},
		}

		generated := live.DeepCopy()
		generated.Spec.Source.Path = "new-path"
		generated.Spec.Source.TargetRevision = "v1.0.0-template"
		generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

		diffConfig, err := argodiff.NewDiffConfigBuilder().
			WithDiffSettings([]v1alpha1.ResourceIgnoreDifferences{
				{
					Group:                 v1alpha1.ApplicationSchemaGroupVersionKind.Group,
					Kind:                  v1alpha1.ApplicationSchemaGroupVersionKind.Kind,
					ManagedFieldsManagers: []string{"external-updater"},
				},
			}, nil, false, normalizers.IgnoreNormalizerOpts{}).
			WithNoCache().
			Build()
		require.NoError(t, err)

		scheme := runtime.NewScheme()
		require.NoError(t, v1alpha1.AddToScheme(scheme))
		c := fake.NewClientBuilder().WithScheme(scheme).WithReturnManagedFields().WithObjects(live.DeepCopy()).Build()
		obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
		op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
			obj.Spec = generated.Spec
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, controllerutil.OperationResultUpdated, op)

		persisted := &v1alpha1.Application{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
		assert.Equal(t, "new-path", persisted.Spec.Source.Path)
		assert.Equal(t, "v2.0.0-external", persisted.Spec.Source.TargetRevision)

		second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
		op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
			second.Spec = generated.Spec
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, controllerutil.OperationResultNone, op2)
	})
}

// Replacing a named array element with a differently named element (even when sharing boolean flags)
// must not carry over the removed element's ignored value onto the new element.
func TestCreateOrUpdateDistinctNamedArrayElementsDoNotCrossMatch(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "distinct-params",
		Namespace:       "argocd",
		ResourceVersion: "1",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
				Path:    "helm-guestbook",
				Helm: &v1alpha1.ApplicationSourceHelm{
					Parameters: []v1alpha1.HelmParameter{
						{Name: "foo", Value: "live-foo", ForceString: true},
						{Name: "bar", Value: "live-bar", ForceString: true},
					},
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Source.Helm.Parameters = []v1alpha1.HelmParameter{
		{Name: "foo", Value: "desired-foo", ForceString: true},
		{Name: "baz", Value: "desired-baz", ForceString: true},
	}
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JQPathExpressions: []string{`.spec.source.helm.parameters[] | .value`}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, controllerutil.OperationResultUpdated, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	assert.Equal(t, []v1alpha1.HelmParameter{
		{Name: "foo", Value: "live-foo", ForceString: true},
		{Name: "baz", Value: "desired-baz", ForceString: true},
	}, persisted.Spec.Source.Helm.Parameters)
}

// Nested arrays (spec.sources[].helm.parameters[]) must recursively preserve ignored fields inside
// inner array elements while applying updates and additions to sibling elements.
func TestCreateOrUpdateNestedArrayIgnoredField(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "nested-arrays",
		Namespace:       "argocd",
		ResourceVersion: "1",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Sources: v1alpha1.ApplicationSources{
				{
					RepoURL:        "https://charts.example.com",
					Chart:          "app",
					TargetRevision: "1.0.0",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{Name: "image.tag", Value: "live-tag"},
							{Name: "env", Value: "dev"},
						},
					},
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Sources[0].Helm.Parameters = []v1alpha1.HelmParameter{
		{Name: "image.tag", Value: "desired-tag"},
		{Name: "env", Value: "prod"},
		{Name: "extra", Value: "enabled"},
	}
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JQPathExpressions: []string{`.spec.sources[].helm.parameters[] | select(.name == "image.tag") | .value`}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, controllerutil.OperationResultUpdated, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	require.Len(t, persisted.Spec.Sources, 1)
	assert.Equal(t, []v1alpha1.HelmParameter{
		{Name: "image.tag", Value: "live-tag"},
		{Name: "env", Value: "prod"},
		{Name: "extra", Value: "enabled"},
	}, persisted.Spec.Sources[0].Helm.Parameters)
}

// Unnamed sources with conflicting identity fields (chart, path, repoURL) or that only share nested
// valuesObject fields must NOT inherit the replaced source's ignored targetRevision, whereas sources
// sharing an explicit non-empty name retain their ignored targetRevision when path changes.
func TestCreateOrUpdateMultiSourceIdentityConflictProtection(t *testing.T) {
	t.Parallel()

	ignoreRule := v1alpha1.ApplicationSetIgnoreDifferences{
		{JQPathExpressions: []string{".spec.sources[]?|.targetRevision"}},
	}

	testCases := []struct {
		name           string
		liveSource     v1alpha1.ApplicationSource
		desiredSource  v1alpha1.ApplicationSource
		expectedRev    string
		expectedChart  string
		expectedPath   string
		expectedRepo   string
		expectedValues string
	}{
		{
			name: "unnamed same repoURL replacing chart does not inherit old targetRevision",
			liveSource: v1alpha1.ApplicationSource{
				RepoURL:        "https://charts.example.com",
				Chart:          "legacy-chart",
				TargetRevision: "1.0.0-legacy-live",
			},
			desiredSource: v1alpha1.ApplicationSource{
				RepoURL:        "https://charts.example.com",
				Chart:          "new-chart",
				TargetRevision: "5.0.0-new-desired",
			},
			expectedRev:   "5.0.0-new-desired",
			expectedChart: "new-chart",
			expectedRepo:  "https://charts.example.com",
		},
		{
			name: "unnamed different repoURL and chart sharing nested valuesObject field does not inherit old targetRevision",
			liveSource: v1alpha1.ApplicationSource{
				RepoURL:        "https://repo-a.example.com",
				Chart:          "chart-a",
				TargetRevision: "1.0.0-live-a",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValuesObject: &runtime.RawExtension{Raw: []byte(`{"env":"prod"}`)},
				},
			},
			desiredSource: v1alpha1.ApplicationSource{
				RepoURL:        "https://repo-b.example.com",
				Chart:          "chart-b",
				TargetRevision: "9.0.0-desired-b",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValuesObject: &runtime.RawExtension{Raw: []byte(`{"env":"prod"}`)},
				},
			},
			expectedRev:    "9.0.0-desired-b",
			expectedChart:  "chart-b",
			expectedRepo:   "https://repo-b.example.com",
			expectedValues: `{"env":"prod"}`,
		},
		{
			name: "unnamed same monorepo repoURL replacing path does not inherit old targetRevision",
			liveSource: v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/org/monorepo.git",
				Path:           "apps/service-a",
				TargetRevision: "release-a-v1",
			},
			desiredSource: v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/org/monorepo.git",
				Path:           "apps/service-b",
				TargetRevision: "release-b-v2",
			},
			expectedRev:  "release-b-v2",
			expectedPath: "apps/service-b",
			expectedRepo: "https://github.com/org/monorepo.git",
		},
		{
			name: "explicit same name changing path preserves live targetRevision",
			liveSource: v1alpha1.ApplicationSource{
				Name:           "my-service",
				RepoURL:        "https://github.com/org/monorepo.git",
				Path:           "apps/service-v1",
				TargetRevision: "1.2.3-live",
			},
			desiredSource: v1alpha1.ApplicationSource{
				Name:           "my-service",
				RepoURL:        "https://github.com/org/monorepo.git",
				Path:           "apps/service-v2",
				TargetRevision: "2.0.0-desired",
			},
			expectedRev:  "1.2.3-live",
			expectedPath: "apps/service-v2",
			expectedRepo: "https://github.com/org/monorepo.git",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			live := &v1alpha1.Application{
				APIVersion:      "argoproj.io/v1alpha1",
				Kind:            "Application",
				Name:            "source-identity",
				Namespace:       "argocd",
				ResourceVersion: "1",
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
					Sources: v1alpha1.ApplicationSources{tc.liveSource},
					Destination: v1alpha1.ApplicationDestination{
						Server: "https://kubernetes.default.svc", Namespace: "default",
					},
				},
			}

			generated := live.DeepCopy()
			generated.Spec.Sources = v1alpha1.ApplicationSources{tc.desiredSource}
			generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

			diffConfig, err := BuildIgnoreDiffConfig(ignoreRule, normalizers.IgnoreNormalizerOpts{})
			require.NoError(t, err)

			c := newTestAppClient(t, live.DeepCopy())
			obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
			op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
				obj.Spec = generated.Spec
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, controllerutil.OperationResultUpdated, op)

			persisted := &v1alpha1.Application{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
			require.Len(t, persisted.Spec.Sources, 1)
			assert.Equal(t, tc.expectedRepo, persisted.Spec.Sources[0].RepoURL)
			assert.Equal(t, tc.expectedChart, persisted.Spec.Sources[0].Chart)
			assert.Equal(t, tc.expectedPath, persisted.Spec.Sources[0].Path)
			assert.Equal(t, tc.expectedRev, persisted.Spec.Sources[0].TargetRevision)
			if tc.expectedValues != "" {
				require.NotNil(t, persisted.Spec.Sources[0].Helm)
				require.NotNil(t, persisted.Spec.Sources[0].Helm.ValuesObject)
				assert.JSONEq(t, tc.expectedValues, string(persisted.Spec.Sources[0].Helm.ValuesObject.Raw))
			}

			second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
			op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
				second.Spec = generated.Spec
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, controllerutil.OperationResultNone, op2)
		})
	}
}

// Large 64-bit integers in helm.valuesObject are rounded to float64 by gojq during jqPathExpressions
// normalization. Combining field-level and whole-element ignores in the same array must still align
// elements cleanly, retain whole-element ignored live items, preserve live ignored fields, and keep
// the exact untruncated 64-bit integer in valuesObject.
func TestCreateOrUpdateLargeIntegerWithWholeElementIgnore(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "big-int-app",
		Namespace:       "argocd",
		ResourceVersion: "1",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Sources: v1alpha1.ApplicationSources{
				{
					Name:           "app-source",
					RepoURL:        "https://charts.example.com",
					Chart:          "app",
					TargetRevision: "1.0-live",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ValuesObject: &runtime.RawExtension{
							Raw: []byte(`{"bigId":9007199254740993,"tag":"v1"}`),
						},
					},
				},
				{
					Name:           "ignored-source",
					RepoURL:        "https://charts.example.com",
					Chart:          "sidecar",
					TargetRevision: "9.9-live-sidecar",
				},
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Sources = v1alpha1.ApplicationSources{
		{
			Name:           "app-source",
			RepoURL:        "https://charts.example.com",
			Chart:          "app",
			TargetRevision: "2.0-desired",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValuesObject: &runtime.RawExtension{
					Raw: []byte(`{"bigId":9007199254740993,"tag":"v2"}`),
				},
			},
		},
	}
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JQPathExpressions: []string{
			`.spec.sources[]?|.targetRevision`,
			`.spec.sources[] | select(.name == "ignored-source")`,
		}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, controllerutil.OperationResultUpdated, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	require.Len(t, persisted.Spec.Sources, 2)
	assert.Equal(t, "app-source", persisted.Spec.Sources[0].Name)
	assert.Equal(t, "1.0-live", persisted.Spec.Sources[0].TargetRevision)
	require.NotNil(t, persisted.Spec.Sources[0].Helm)
	require.NotNil(t, persisted.Spec.Sources[0].Helm.ValuesObject)
	assert.Contains(t, string(persisted.Spec.Sources[0].Helm.ValuesObject.Raw), `"bigId":9007199254740993`)
	assert.Contains(t, string(persisted.Spec.Sources[0].Helm.ValuesObject.Raw), `"tag":"v2"`)

	assert.Equal(t, "ignored-source", persisted.Spec.Sources[1].Name)
	assert.Equal(t, "9.9-live-sidecar", persisted.Spec.Sources[1].TargetRevision)

	second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
		second.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, op2)
}

// When desired introduces parent structs (spec.syncPolicy, spec.source.kustomize) whose only populated
// fields are ignored and absent from live, buildMergedApplication must normalize the merged spec so
// empty structs are collapsed to nil instead of persisted as {}.
func TestCreateOrUpdateCollapsesEmptyDesiredOnlyParentStructs(t *testing.T) {
	t.Parallel()

	live := &v1alpha1.Application{
		APIVersion:      "argoproj.io/v1alpha1",
		Kind:            "Application",
		Name:            "collapse-empty-parents",
		Namespace:       "argocd",
		ResourceVersion: "1",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argocd-example-apps.git",
				Path:    "old-path",
			},
			Destination: v1alpha1.ApplicationDestination{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			},
		},
	}

	generated := live.DeepCopy()
	generated.Spec.Source.Path = "new-path"
	generated.Spec.SyncPolicy = &v1alpha1.SyncPolicy{
		Automated: &v1alpha1.SyncPolicyAutomated{Prune: ptr.To(true)},
	}
	generated.Spec.Source.Kustomize = &v1alpha1.ApplicationSourceKustomize{
		Images: []v1alpha1.KustomizeImage{"app:v1"},
	}
	generated.Spec = *argo.NormalizeApplicationSpec(&generated.Spec)

	diffConfig, err := BuildIgnoreDiffConfig(v1alpha1.ApplicationSetIgnoreDifferences{
		{JSONPointers: []string{"/spec/syncPolicy/automated", "/spec/source/kustomize/images"}},
	}, normalizers.IgnoreNormalizerOpts{})
	require.NoError(t, err)

	c := newTestAppClient(t, live.DeepCopy())
	obj := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, obj, func() error {
		obj.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, controllerutil.OperationResultUpdated, op)

	persisted := &v1alpha1.Application{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), persisted))
	assert.Equal(t, "new-path", persisted.Spec.Source.Path)
	assert.Nil(t, persisted.Spec.SyncPolicy, "empty syncPolicy leftover must collapse to nil")
	assert.Nil(t, persisted.Spec.Source.Kustomize, "empty kustomize leftover must collapse to nil")

	second := &v1alpha1.Application{Name: live.Name, Namespace: live.Namespace}
	op2, err := CreateOrUpdate(t.Context(), log.NewEntry(log.New()), c, diffConfig, second, func() error {
		second.Spec = generated.Spec
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, controllerutil.OperationResultNone, op2)
}

func TestJSONNumberExactEqualityAndStrippedTolerance(t *testing.T) {
	t.Parallel()

	// Exact comparison must never conflate a 64-bit integer with a nearby float literal.
	assert.False(t, jsonValuesEqual(json.Number("9007199254740993"), json.Number("9007199254740992.0")))
	assert.False(t, jsonValuesEqual(json.Number("9007199254740993"), json.Number("9007199254740992")))
	assert.True(t, jsonValuesEqual(json.Number("9007199254740993"), json.Number("9007199254740993.0")))
	assert.True(t, jsonValuesEqual(json.Number("1e2"), json.Number("100")))

	// Stripped alignment tolerates gojq's float64 round-trip truncation while rejecting distinct values.
	assert.True(t, isStrippedVersionOf(json.Number("9007199254740993"), json.Number("9007199254740992")))
	assert.False(t, isStrippedVersionOf(json.Number("9007199254740993"), json.Number("9007199254740994")))
}
