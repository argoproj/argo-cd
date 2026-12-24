package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient/mocks"
)

func newTestService(t *testing.T, objects ...runtime.Object) (*argoCDService, *dynfake.FakeDynamicClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.SchemeBuilder.AddToScheme(scheme))

	dynamicClient := dynfake.NewSimpleDynamicClient(scheme, objects...)
	k8sClient := fake.NewSimpleClientset()
	mockRepoClient := &mocks.Clientset{RepoServerServiceClient: &mocks.RepoServerServiceClient{}}

	svc, err := NewArgoCDService(k8sClient, dynamicClient, "default", mockRepoClient)
	require.NoError(t, err)
	t.Cleanup(svc.Close)
	return svc, dynamicClient
}

func TestGetAppProject(t *testing.T) {
	t.Parallel()
	appProject := &v1alpha1.AppProject{
		Name:      "my-project",
		Namespace: "default",
		Spec: v1alpha1.AppProjectSpec{
			Description: "test project",
		},
	}

	t.Run("returns AppProject when found", func(t *testing.T) {
		t.Parallel()
		svc, _ := newTestService(t, appProject)
		result, err := svc.GetAppProject(t.Context(), "my-project")
		require.NoError(t, err)
		assert.Equal(t, "my-project", result.GetName())
		assert.Equal(t, "default", result.GetNamespace())
	})

	t.Run("defaults to 'default' project when name is empty", func(t *testing.T) {
		t.Parallel()
		defaultProject := &v1alpha1.AppProject{
			Name:      "default",
			Namespace: "default",
		}
		svc, _ := newTestService(t, defaultProject)
		result, err := svc.GetAppProject(t.Context(), "")
		require.NoError(t, err)
		assert.Equal(t, "default", result.GetName())
	})

	t.Run("returns error when AppProject not found", func(t *testing.T) {
		t.Parallel()
		svc, _ := newTestService(t)
		result, err := svc.GetAppProject(t.Context(), "nonexistent")
		require.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("serves from informer cache without a live lookup", func(t *testing.T) {
		t.Parallel()
		// Empty dynamic client: a live lookup would fail and, more importantly,
		// be recorded as an action we can assert against.
		svc, dynamicClient := newTestService(t)

		cached := &unstructured.Unstructured{}
		cached.SetGroupVersionKind(v1alpha1.AppProjectSchemaGroupVersionKind)
		cached.SetName("my-project")
		cached.SetNamespace("default")

		informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		require.NoError(t, informer.GetIndexer().Add(cached))
		svc.SetAppProjectInformer(informer)

		result, err := svc.GetAppProject(t.Context(), "my-project")
		require.NoError(t, err)
		assert.Equal(t, "my-project", result.GetName())
		assert.Empty(t, dynamicClient.Actions(), "expected no API calls when serving from cache")
	})

	t.Run("falls back to a live lookup on cache miss", func(t *testing.T) {
		t.Parallel()
		svc, dynamicClient := newTestService(t, appProject)

		// Informer wired but empty, so the lookup misses the cache.
		informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		svc.SetAppProjectInformer(informer)

		result, err := svc.GetAppProject(t.Context(), "my-project")
		require.NoError(t, err)
		assert.Equal(t, "my-project", result.GetName())
		assert.NotEmpty(t, dynamicClient.Actions(), "expected a live lookup on cache miss")
	})
}

func TestGetAppDetails_EmptySourceTypeBlock(t *testing.T) {
	t.Parallel()
	const repoURL = "https://example.com/repo.git"

	var sentSource *v1alpha1.ApplicationSource
	repoClient := mocks.NewRepoServerServiceClient(t)
	repoClient.EXPECT().GetAppDetails(mock.Anything, mock.Anything).Run(func(_ context.Context, req *apiclient.RepoServerAppDetailsQuery, _ ...grpc.CallOption) {
		sentSource = req.Source
	}).Return(&apiclient.RepoAppDetailsResponse{Type: "Helm", Helm: &apiclient.HelmAppSpec{ValueFiles: []string{"values.yaml"}}}, nil)
	k8sClient := fake.NewSimpleClientset(&corev1.ConfigMap{
		Name:      "argocd-cm",
		Namespace: "default",
		Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
	})
	svc, err := NewArgoCDService(k8sClient, dynfake.NewSimpleDynamicClient(runtime.NewScheme()), "default", &mocks.Clientset{RepoServerServiceClient: repoClient})
	require.NoError(t, err)
	t.Cleanup(svc.Close)

	details, err := svc.GetAppDetails(t.Context(), &v1alpha1.Application{
		Name: "my-app",
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Source:  &v1alpha1.ApplicationSource{RepoURL: repoURL, Path: "chart", Directory: &v1alpha1.ApplicationSourceDirectory{}},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, sentSource)
	assert.Equal(t, v1alpha1.ApplicationSource{RepoURL: repoURL, Path: "chart"}, *sentSource)
	require.NotNil(t, details.Helm)
	assert.Equal(t, []string{"values.yaml"}, details.Helm.HelmAppSpec.ValueFiles)
	assert.Empty(t, details.Helm.HelmParameterOverrides)
}
