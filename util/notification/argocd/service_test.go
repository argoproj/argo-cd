package service

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	return newTestServiceWithRepoClient(t, &mocks.RepoServerServiceClient{}, objects...)
}

func newTestServiceWithRepoClient(t *testing.T, repoClient *mocks.RepoServerServiceClient, objects ...runtime.Object) (*argoCDService, *dynfake.FakeDynamicClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.SchemeBuilder.AddToScheme(scheme))

	dynamicClient := dynfake.NewSimpleDynamicClient(scheme, objects...)
	k8sClient := fake.NewSimpleClientset()
	mockRepoClientset := &mocks.Clientset{RepoServerServiceClient: repoClient}

	svc, err := NewArgoCDService(k8sClient, dynamicClient, "default", mockRepoClientset)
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

func TestGetOCIMetadata(t *testing.T) {
	t.Parallel()

	const (
		repoURL  = "oci://registry.example.com/org/app"
		revision = "sha256:abc"
	)
	wantMeta := &v1alpha1.OCIMetadata{
		Version:     "1.2.3",
		Description: "my OCI image",
	}
	expectedRequest := mock.MatchedBy(func(req *apiclient.RepoServerRevisionChartDetailsRequest) bool {
		return req.Revision == revision && req.Repo != nil && req.Repo.Repo == repoURL
	})

	t.Run("returns metadata for repository and revision", func(t *testing.T) {
		t.Parallel()
		repoClient := &mocks.RepoServerServiceClient{}
		repoClient.On("GetOCIMetadata", mock.Anything, expectedRequest).Return(wantMeta, nil)

		svc, _ := newTestServiceWithRepoClient(t, repoClient)
		got, err := svc.GetOCIMetadata(t.Context(), repoURL, revision, "my-project")
		require.NoError(t, err)
		assert.Equal(t, wantMeta, got)
		repoClient.AssertExpectations(t)
	})

	t.Run("passes project-scoped repository credentials to the repo-server", func(t *testing.T) {
		t.Parallel()
		repoClient := &mocks.RepoServerServiceClient{}
		repoClient.On("GetOCIMetadata", mock.Anything, mock.MatchedBy(func(req *apiclient.RepoServerRevisionChartDetailsRequest) bool {
			return req.Revision == revision && req.Repo != nil && req.Repo.Repo == repoURL &&
				req.Repo.Username == "project-user" && req.Repo.Password == "project-pass"
		})).Return(wantMeta, nil)

		svc, _ := newTestServiceWithRepoClient(t, repoClient)
		_, err := svc.clientset.CoreV1().Secrets("default").Create(t.Context(), &corev1.Secret{
			Name:   "oci-repo",
			Labels: map[string]string{"argocd.argoproj.io/secret-type": "repository"},
			Data: map[string][]byte{
				"type":     []byte("oci"),
				"url":      []byte(repoURL),
				"project":  []byte("my-project"),
				"username": []byte("project-user"),
				"password": []byte("project-pass"),
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		got, err := svc.GetOCIMetadata(t.Context(), repoURL, revision, "my-project")
		require.NoError(t, err)
		assert.Equal(t, wantMeta, got)
		repoClient.AssertExpectations(t)
	})

	t.Run("propagates repo-server error", func(t *testing.T) {
		t.Parallel()
		repoClient := &mocks.RepoServerServiceClient{}
		repoClient.On("GetOCIMetadata", mock.Anything, expectedRequest).Return(nil, errors.New("rpc error"))

		svc, _ := newTestServiceWithRepoClient(t, repoClient)
		got, err := svc.GetOCIMetadata(t.Context(), repoURL, revision, "my-project")
		require.ErrorContains(t, err, "rpc error")
		assert.Nil(t, got)
		repoClient.AssertExpectations(t)
	})
}
