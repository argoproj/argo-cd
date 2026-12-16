package commit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/commitserver/apiclient"
	"github.com/argoproj/argo-cd/v3/commitserver/commit/mocks"
	"github.com/argoproj/argo-cd/v3/commitserver/metrics"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/git"
	gitmocks "github.com/argoproj/argo-cd/v3/util/git/mocks"
	"github.com/argoproj/argo-cd/v3/util/gpgsign"
	"github.com/argoproj/argo-cd/v3/util/gpgsign/gpgsigntest"
	"github.com/argoproj/argo-cd/v3/util/hydrator"
)

func Test_AdvanceHydratorNote(t *testing.T) {
	t.Parallel()

	request := func(expectedHydratedSha string) *apiclient.AdvanceHydratorNoteRequest {
		return &apiclient.AdvanceHydratorNoteRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch:        "main",
			SyncBranch:          "env/test",
			DrySha:              "dry-sha-123",
			ExpectedHydratedSha: expectedHydratedSha,
			HydrationFormat:     common.HydrationFormatSimple,
		}
	}

	t.Run("already hydrated returns current head and skips note write", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("existing-head-sha", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, "existing-head-sha", NoteNamespace).Return(`{"drySha":"dry-sha-123", "hydrationFormat":"simple"}`, nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		resp, err := service.AdvanceHydratorNote(t.Context(), request("existing-head-sha"))
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "existing-head-sha", resp.HydratedSha)
		assert.False(t, resp.NoteAdvanced)
	})

	t.Run("writes a note when not hydrated", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("new-head-sha", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, "new-head-sha", NoteNamespace).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, "new-head-sha", NoteNamespace, `{"drySha":"dry-sha-123","hydrationFormat":"simple"}`).Return(nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		resp, err := service.AdvanceHydratorNote(t.Context(), request("new-head-sha"))
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "new-head-sha", resp.HydratedSha)
		assert.True(t, resp.NoteAdvanced)
	})

	t.Run("branch moved since the caller verified it: refuses without writing a note", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("moved-head-sha", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		_, err := service.AdvanceHydratorNote(t.Context(), request("verified-head-sha"))
		require.ErrorContains(t, err, "moved from verified-head-sha to moved-head-sha")
		mockGitClient.AssertNotCalled(t, "AddAndPushNote", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("missing expected hydrated sha is rejected", func(t *testing.T) {
		t.Parallel()

		service, _ := newServiceWithMocks(t)
		_, err := service.AdvanceHydratorNote(t.Context(), request(""))
		require.ErrorContains(t, err, "expected hydrated sha is required")
	})
}

func Test_CommitHydratedManifests(t *testing.T) {
	t.Parallel()

	validRequest := &apiclient.CommitHydratedManifestsRequest{
		Repo: &v1alpha1.Repository{
			Repo: "https://github.com/argoproj/argocd-example-apps.git",
		},
		TargetBranch:    "main",
		SyncBranch:      "env/test",
		CommitMessage:   "test commit message",
		HydrationFormat: common.HydrationFormatSimple,
	}

	t.Run("missing repo", func(t *testing.T) {
		t.Parallel()

		service, _ := newServiceWithMocks(t)
		request := &apiclient.CommitHydratedManifestsRequest{}
		_, err := service.CommitHydratedManifests(t.Context(), request)
		require.Error(t, err)
		assert.ErrorContains(t, err, "repo is required")
	})

	t.Run("missing repo URL", func(t *testing.T) {
		t.Parallel()

		service, _ := newServiceWithMocks(t)
		request := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{},
		}
		_, err := service.CommitHydratedManifests(t.Context(), request)
		require.Error(t, err)
		assert.ErrorContains(t, err, "repo URL is required")
	})

	t.Run("missing target branch", func(t *testing.T) {
		t.Parallel()

		service, _ := newServiceWithMocks(t)
		request := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
		}
		_, err := service.CommitHydratedManifests(t.Context(), request)
		require.Error(t, err)
		assert.ErrorContains(t, err, "target branch is required")
	})

	t.Run("missing sync branch", func(t *testing.T) {
		t.Parallel()

		service, _ := newServiceWithMocks(t)
		request := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch: "main",
		}
		_, err := service.CommitHydratedManifests(t.Context(), request)
		require.Error(t, err)
		assert.ErrorContains(t, err, "sync branch is required")
	})

	t.Run("failed to create git client", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(nil, assert.AnError).Once()

		_, err := service.CommitHydratedManifests(t.Context(), validRequest)
		require.Error(t, err)
		assert.ErrorIs(t, err, assert.AnError)
	})

	t.Run("custom author name and email configured", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)

		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Custom Author", "custom@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("custom-author-sha", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		requestWithCustomAuthor := &apiclient.CommitHydratedManifestsRequest{
			Repo:            validRequest.Repo,
			SyncBranch:      validRequest.SyncBranch,
			TargetBranch:    validRequest.TargetBranch,
			DrySha:          validRequest.DrySha,
			CommitMessage:   validRequest.CommitMessage,
			Paths:           validRequest.Paths,
			AuthorName:      "Custom Author",
			AuthorEmail:     "custom@example.com",
			HydrationFormat: common.HydrationFormatSimple,
		}

		resp, err := service.CommitHydratedManifests(t.Context(), requestWithCustomAuthor)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "custom-author-sha", resp.HydratedSha)
	})

	t.Run("custom author email only configured", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)

		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		// When only email is provided, name defaults to "Argo CD"
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "custom@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("custom-email-only-sha", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		requestWithEmailOnly := &apiclient.CommitHydratedManifestsRequest{
			Repo:            validRequest.Repo,
			SyncBranch:      validRequest.SyncBranch,
			TargetBranch:    validRequest.TargetBranch,
			DrySha:          validRequest.DrySha,
			CommitMessage:   validRequest.CommitMessage,
			Paths:           validRequest.Paths,
			AuthorName:      "",
			AuthorEmail:     "custom@example.com",
			HydrationFormat: common.HydrationFormatSimple,
		}

		resp, err := service.CommitHydratedManifests(t.Context(), requestWithEmailOnly)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "custom-email-only-sha", resp.HydratedSha)
	})

	t.Run("happy path", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("it-worked!", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		resp, err := service.CommitHydratedManifests(t.Context(), validRequest)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "it-worked!", resp.HydratedSha, "Should return existing hydrated SHA for no-op")
	})

	t.Run("root path with dot and blank - no directory removal", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil).Twice()
		mockGitClient.EXPECT().Commit("test commit message", "").Return("", nil).Once()
		mockGitClient.EXPECT().Push("main").Return("", nil).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("root-and-blank-sha", nil).Twice()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		requestWithRootAndBlank := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch:    "main",
			SyncBranch:      "env/test",
			CommitMessage:   "test commit message",
			HydrationFormat: common.HydrationFormatSimple,
			Paths: []*apiclient.PathDetails{
				{
					Path: ".",
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test-dot"}}`,
						},
					},
				},
				{
					Path: "",
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test-blank"}}`,
						},
					},
				},
			},
		}

		resp, err := service.CommitHydratedManifests(t.Context(), requestWithRootAndBlank)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "root-and-blank-sha", resp.HydratedSha)
	})

	t.Run("subdirectory path - triggers directory removal", func(t *testing.T) {
		t.Parallel()
		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil).Once()
		mockGitClient.EXPECT().Commit("test commit message", "").Return("", nil).Once()
		mockGitClient.EXPECT().Push("main").Return("", nil).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("subdir-path-sha", nil).Twice()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		requestWithSubdirPath := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch: "main",
			SyncBranch:   "env/test",

			CommitMessage:   "test commit message",
			HydrationFormat: common.HydrationFormatSimple,
			Paths: []*apiclient.PathDetails{
				{
					Path: "apps/staging", // subdirectory path
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"Deployment","metadata":{"name":"test-app"}}`,
						},
					},
				},
			},
		}

		resp, err := service.CommitHydratedManifests(t.Context(), requestWithSubdirPath)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "subdir-path-sha", resp.HydratedSha)
	})

	t.Run("mixed paths - root and subdirectory", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil).Times(3)
		mockGitClient.EXPECT().Commit("test commit message", "").Return("", nil).Once()
		mockGitClient.EXPECT().Push("main").Return("", nil).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("mixed-paths-sha", nil).Twice()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		requestWithMixedPaths := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch:    "main",
			SyncBranch:      "env/test",
			HydrationFormat: common.HydrationFormatSimple,
			CommitMessage:   "test commit message",
			Paths: []*apiclient.PathDetails{
				{
					Path: ".", // root path - should NOT trigger removal
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"global-config"}}`,
						},
					},
				},
				{
					Path: "apps/production", // subdirectory path - SHOULD trigger removal
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"Deployment","metadata":{"name":"prod-app"}}`,
						},
					},
				},
				{
					Path: "apps/staging", // another subdirectory path - SHOULD trigger removal
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"Deployment","metadata":{"name":"staging-app"}}`,
						},
					},
				},
			},
		}

		resp, err := service.CommitHydratedManifests(t.Context(), requestWithMixedPaths)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "mixed-paths-sha", resp.HydratedSha)
	})

	t.Run("empty paths array", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("empty-paths-sha", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		requestWithEmptyPaths := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch:    "main",
			SyncBranch:      "env/test",
			CommitMessage:   "test commit message",
			DrySha:          "dry-sha-456",
			HydrationFormat: common.HydrationFormatSimple,
		}

		resp, err := service.CommitHydratedManifests(t.Context(), requestWithEmptyPaths)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "empty-paths-sha", resp.HydratedSha, "Should return existing hydrated SHA for no-op")
	})

	t.Run("duplicate request already hydrated", func(t *testing.T) {
		t.Parallel()

		strnote := "{\"drySha\":\"abc123\",\"hydrationFormat\":\"simple\"}"
		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return(strnote, nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("dupe-test-sha", nil).Once()
		mockGitClient.EXPECT().HasFileChanged(mock.Anything, "").Return(false, nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		request := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch:    "main",
			SyncBranch:      "env/test",
			DrySha:          "abc123",
			CommitMessage:   "test commit message",
			HydrationFormat: common.HydrationFormatSimple,
			Paths: []*apiclient.PathDetails{
				{
					Path: ".",
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"Deployment","metadata":{"name":"test-app"}}`,
						},
					},
				},
			},
		}

		resp, err := service.CommitHydratedManifests(t.Context(), request)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "dupe-test-sha", resp.HydratedSha, "Should return existing hydrated SHA when already hydrated")
	})

	t.Run("already hydrated but new path added - should proceed with full hydration", func(t *testing.T) {
		t.Parallel()

		strnote := "{\"drySha\":\"abc123\",\"hydrationFormat\":\"simple\"}"
		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return(strnote, nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("hydrated-sha-before-new-path", nil).Once()
		// app1 is an existing, unchanged path; app2 is the new path added to this batch.
		mockGitClient.EXPECT().HasFileChanged(mock.Anything, "app1").Return(false, nil).Once()
		mockGitClient.EXPECT().HasFileChanged(mock.Anything, "app2").Return(true, nil).Once()
		mockGitClient.EXPECT().Commit("test commit message", "").Return("", nil).Once()
		mockGitClient.EXPECT().Push("main").Return("", nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("new-hydrated-sha", nil).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		request := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch:    "main",
			SyncBranch:      "env/test",
			DrySha:          "abc123",
			CommitMessage:   "test commit message",
			HydrationFormat: common.HydrationFormatSimple,
			Paths: []*apiclient.PathDetails{
				{
					Path: "app1",
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"app1"}}`,
						},
					},
				},
				{
					Path: "app2",
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"app2"}}`,
						},
					},
				},
			},
		}

		resp, err := service.CommitHydratedManifests(t.Context(), request)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "new-hydrated-sha", resp.HydratedSha, "Should create new commit when new path is added")
	})

	t.Run("root path with dot - no changes to manifest - should commit note only", func(t *testing.T) {
		t.Parallel()

		service, mockRepoClientFactory := newServiceWithMocks(t)
		mockGitClient := gitmocks.NewClient(t)
		mockGitClient.EXPECT().Init().Return(nil).Once()
		mockGitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		mockGitClient.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("test %w", git.ErrNoNoteFound)).Once()
		mockGitClient.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(false, nil).Once()
		mockGitClient.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockGitClient.EXPECT().CommitSHA(mock.Anything).Return("root-and-blank-sha", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(mockGitClient, nil).Once()

		requestWithRootAndBlank := &apiclient.CommitHydratedManifestsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argocd-example-apps.git",
			},
			TargetBranch:    "main",
			SyncBranch:      "env/test",
			CommitMessage:   "test commit message",
			DrySha:          "dry-sha-123",
			HydrationFormat: common.HydrationFormatSimple,
			Paths: []*apiclient.PathDetails{
				{
					Path: ".",
					Manifests: []*apiclient.HydratedManifestDetails{
						{
							ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test-dot"}}`,
						},
					},
				},
			},
		}

		resp, err := service.CommitHydratedManifests(t.Context(), requestWithRootAndBlank)
		require.NoError(t, err)
		require.NotNil(t, resp)
		// BUG FIX: When manifests don't change (no-op), the existing hydrated SHA should be returned.
		assert.Equal(t, "root-and-blank-sha", resp.HydratedSha, "Should return existing hydrated SHA for no-op")
	})
}

func Test_CommitHydratedManifests_Signing(t *testing.T) {
	t.Parallel()

	// Long key ID is the trailing 16 chars of the fingerprint.
	const fp = "001122334455667788990011ABCDEF1234567890"
	signingCfg := &gpgsign.Config{
		KeyID:         fp[len(fp)-16:],
		Fingerprint:   fp,
		SigningKeyIDs: []string{fp[len(fp)-16:]},
	}

	baseRequest := &apiclient.CommitHydratedManifestsRequest{
		Repo:          &v1alpha1.Repository{Repo: "https://github.com/argoproj/argocd-example-apps.git"},
		TargetBranch:  "main",
		SyncBranch:    "env/test",
		CommitMessage: "test commit message",
		Paths: []*apiclient.PathDetails{{
			Path: ".",
			Manifests: []*apiclient.HydratedManifestDetails{{
				ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x"}}`,
			}},
		}},
		HydrationFormat: common.HydrationFormatSimple,
	}

	commonMockExpectations := func(c *gitmocks.Client) {
		c.EXPECT().Init().Return(nil).Once()
		c.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		c.EXPECT().SetAuthor(mock.Anything, "Argo CD", "argo-cd@example.com").Return("", nil).Once()
		c.EXPECT().CheckoutOrOrphan(mock.Anything, "env/test", false).Return("", nil).Once()
		c.EXPECT().CheckoutOrNew(mock.Anything, "main", "env/test", false).Return("", nil).Once()
		c.EXPECT().GetCommitNote(mock.Anything, mock.Anything, mock.Anything).Return("", fmt.Errorf("no note %w", git.ErrNoNoteFound)).Once()
		c.EXPECT().HasFileChanged(mock.Anything, mock.Anything).Return(true, nil)
	}

	t.Run("signs commit and pushes on good signature", func(t *testing.T) {
		t.Parallel()
		service, mockRepoClientFactory := newServiceWithMocksAndSigning(t, signingCfg)
		c := gitmocks.NewClient(t)
		commonMockExpectations(c)
		c.EXPECT().Commit("test commit message", signingCfg.KeyID).Return("", nil).Once()
		c.EXPECT().CommitSHA(mock.Anything).Return("signed-sha", nil).Twice()
		// The signature check must be pinned to the exact SHA just created, not HEAD.
		c.EXPECT().CommitSignatureStatus(mock.Anything, "signed-sha").Return("G", signingCfg.Fingerprint, nil).Once()
		c.EXPECT().Push("main").Return("", nil).Once()
		c.EXPECT().AddAndPushNote(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(c, nil).Once()

		resp, err := service.CommitHydratedManifests(t.Context(), baseRequest)
		require.NoError(t, err)
		assert.Equal(t, "signed-sha", resp.HydratedSha)
	})

	t.Run("does not push when signature status is bad", func(t *testing.T) {
		t.Parallel()
		service, mockRepoClientFactory := newServiceWithMocksAndSigning(t, signingCfg)
		c := gitmocks.NewClient(t)
		commonMockExpectations(c)
		c.EXPECT().Commit("test commit message", signingCfg.KeyID).Return("", nil).Once()
		c.EXPECT().CommitSHA(mock.Anything).Return("never-pushed-sha", nil).Twice()
		c.EXPECT().CommitSignatureStatus(mock.Anything, "never-pushed-sha").Return("B", signingCfg.Fingerprint, nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(c, nil).Once()

		_, err := service.CommitHydratedManifests(t.Context(), baseRequest)
		require.Error(t, err)
		assert.ErrorContains(t, err, "signature status")
		// Push is intentionally NOT in the mock expectations — if the impl
		// reaches push, the mocks.Client strict mode in NewClient will fail.
	})

	t.Run("does not push when signature lookup itself fails", func(t *testing.T) {
		t.Parallel()
		service, mockRepoClientFactory := newServiceWithMocksAndSigning(t, signingCfg)
		c := gitmocks.NewClient(t)
		commonMockExpectations(c)
		c.EXPECT().Commit("test commit message", signingCfg.KeyID).Return("", nil).Once()
		c.EXPECT().CommitSHA(mock.Anything).Return("never-pushed-sha", nil).Twice()
		c.EXPECT().CommitSignatureStatus(mock.Anything, "never-pushed-sha").Return("", "", errors.New("git boom")).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(c, nil).Once()

		_, err := service.CommitHydratedManifests(t.Context(), baseRequest)
		require.Error(t, err)
		assert.ErrorContains(t, err, "verify signature")
	})

	t.Run("does not push when commit has no signature", func(t *testing.T) {
		t.Parallel()
		service, mockRepoClientFactory := newServiceWithMocksAndSigning(t, signingCfg)
		c := gitmocks.NewClient(t)
		commonMockExpectations(c)
		c.EXPECT().Commit("test commit message", signingCfg.KeyID).Return("", nil).Once()
		// "N" is git's %G? code for "no signature"; it must be rejected like any
		// other non-good status so an unsigned commit is never pushed.
		c.EXPECT().CommitSHA(mock.Anything).Return("never-pushed-sha", nil).Twice()
		c.EXPECT().CommitSignatureStatus(mock.Anything, "never-pushed-sha").Return("N", "", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(c, nil).Once()

		_, err := service.CommitHydratedManifests(t.Context(), baseRequest)
		require.Error(t, err)
		assert.ErrorContains(t, err, "signature status")
		// Push is intentionally NOT in the mock expectations — if the impl
		// reaches push, the mocks.Client strict mode in NewClient will fail.
	})

	t.Run("does not push when signed by a different key", func(t *testing.T) {
		t.Parallel()
		service, mockRepoClientFactory := newServiceWithMocksAndSigning(t, signingCfg)
		c := gitmocks.NewClient(t)
		commonMockExpectations(c)
		c.EXPECT().Commit("test commit message", signingCfg.KeyID).Return("", nil).Once()
		c.EXPECT().CommitSHA(mock.Anything).Return("never-pushed-sha", nil).Twice()
		c.EXPECT().CommitSignatureStatus(mock.Anything, "never-pushed-sha").Return("G", "DEADBEEFDEADBEEF", nil).Once()
		mockRepoClientFactory.EXPECT().NewClient(mock.Anything, mock.Anything).Return(c, nil).Once()

		_, err := service.CommitHydratedManifests(t.Context(), baseRequest)
		require.Error(t, err)
		assert.ErrorContains(t, err, "signed by key")
	})
}

func newServiceWithMocks(t *testing.T) (*Service, *mocks.RepoClientFactory) {
	t.Helper()
	return newServiceWithMocksAndSigning(t, nil)
}

func newServiceWithMocksAndSigning(t *testing.T, signingConfig *gpgsign.Config) (*Service, *mocks.RepoClientFactory) {
	t.Helper()

	metricsServer := metrics.NewMetricsServer()
	mockCredsStore := git.NoopCredsStore{}
	service := NewService(mockCredsStore, metricsServer, signingConfig)
	mockRepoClientFactory := mocks.NewRepoClientFactory(t)
	service.repoClientFactory = mockRepoClientFactory

	return service, mockRepoClientFactory
}

// Test_CommitHydratedManifests_Signing_FullFlow drives the whole signed
// hydration flow against a real git client and a local origin repo — clone,
// checkout sync/target branches, write manifests, GPG-sign the commit, locally
// verify the signature, and push — then asserts the commit that lands in origin
// is signed by the configured key. This is the closest we can get to an e2e of
// the feature without standing up a full commit-server deployment. Requires gpg.
func Test_CommitHydratedManifests_Signing_FullFlow(t *testing.T) {
	keyData, fingerprint := gpgsigntest.GenerateSigningKey(t, "")

	// One GNUPGHOME, shared by the commit server (sign + verify) and the
	// post-push verification below.
	home := gpgsigntest.ShortTempDir(t)
	t.Setenv(common.EnvGnuPGHome, home)
	require.NoError(t, gpgsign.WriteAgentConfig(home))
	signingCfg, err := gpgsign.ImportSigningKey(t.Context(), keyData, "")
	require.NoError(t, err)
	require.Equal(t, fingerprint, signingCfg.Fingerprint)

	origin := newOriginRepo(t)

	service := NewService(git.NoopCredsStore{}, metrics.NewMetricsServer(), signingCfg)

	req := &apiclient.CommitHydratedManifestsRequest{
		Repo:          &v1alpha1.Repository{Repo: "file://" + origin},
		TargetBranch:  "hydrated",
		SyncBranch:    "env/test",
		CommitMessage: "hydrate manifests",
		DrySha:        "0123456789abcdef0123456789abcdef01234567",
		Paths: []*apiclient.PathDetails{{
			Path: ".",
			Manifests: []*apiclient.HydratedManifestDetails{{
				ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x"}}`,
			}},
		}},
		HydrationFormat: common.HydrationFormatSimple,
	}

	resp, err := service.CommitHydratedManifests(t.Context(), req)
	require.NoError(t, err)
	require.NotEmpty(t, resp.HydratedSha)

	// The commit that landed on the target branch in origin must carry a good
	// signature from the configured key.
	cmd := exec.CommandContext(t.Context(), "git", "-C", origin, "log", "-1", "--pretty=format:%G?:%GK", "hydrated")
	cmd.Env = append(os.Environ(), "GNUPGHOME="+home, "LANG=C")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git log: %s", out)

	status, key, found := strings.Cut(strings.TrimSpace(string(out)), ":")
	require.True(t, found, "unexpected signature output: %q", out)
	assert.Contains(t, []string{git.SignatureStatusGood, git.SignatureStatusGoodUnknownTrust}, status)
	assert.True(t, signingCfg.MatchesSigningKey(key), "commit signed by unexpected key %q", key)
}

// The README and hydrator.metadata files name the repository the manifests were hydrated from, which is not the
// repository they are written to when the two differ.
func Test_CommitHydratedManifests_DrySourceRepoURL(t *testing.T) {
	const dryRepoURL = "https://git.example.com/org/dry-repo"

	tests := []struct {
		name             string
		drySourceRepoURL string
		wantRepoURL      func(origin string) string
	}{
		{
			name:             "hydrating to a different repository",
			drySourceRepoURL: dryRepoURL,
			wantRepoURL:      func(string) string { return dryRepoURL },
		},
		{
			// A controller from before the field existed doesn't send it.
			name:             "no dry source repository in the request",
			drySourceRepoURL: "",
			wantRepoURL:      func(origin string) string { return "file://" + origin },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin := newOriginRepo(t)
			service := NewService(git.NoopCredsStore{}, metrics.NewMetricsServer(), nil)

			resp, err := service.CommitHydratedManifests(t.Context(), &apiclient.CommitHydratedManifestsRequest{
				Repo:             &v1alpha1.Repository{Repo: "file://" + origin},
				DrySourceRepoURL: tt.drySourceRepoURL,
				TargetBranch:     "hydrated",
				SyncBranch:       "env/test",
				CommitMessage:    "hydrate manifests",
				DrySha:           "0123456789abcdef0123456789abcdef01234567",
				ReadmeMessage:    "git clone {{ .RepoURL }}",
				HydrationFormat:  common.HydrationFormatSimple,
				Paths: []*apiclient.PathDetails{{
					Path: "app",
					Manifests: []*apiclient.HydratedManifestDetails{{
						ManifestJSON: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x"}}`,
					}},
				}},
			})
			require.NoError(t, err)
			require.NotEmpty(t, resp.HydratedSha)

			show := func(path string) string {
				out, err := exec.CommandContext(t.Context(), "git", "-C", origin, "show", "hydrated:"+path).CombinedOutput()
				require.NoError(t, err, "git show %s: %s", path, out)
				return string(out)
			}
			want := tt.wantRepoURL(origin)
			assert.Equal(t, "git clone "+want, show("app/README.md"))
			for _, path := range []string{"hydrator.metadata", "app/hydrator.metadata"} {
				var metadata hydrator.HydratorCommitMetadata
				require.NoError(t, json.Unmarshal([]byte(show(path)), &metadata), path)
				assert.Equal(t, want, metadata.RepoURL, path)
			}
		})
	}
}

// newOriginRepo creates a non-bare git repo seeded with an empty initial commit
// to act as the push target. denyCurrentBranch=updateInstead lets the commit
// server push branches and notes into it.
func newOriginRepo(t *testing.T) string {
	t.Helper()
	dir := gpgsigntest.ShortTempDir(t)
	run := func(args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	}
	run("init", ".")
	run("config", "user.email", "origin@argo-cd.invalid")
	run("config", "user.name", "Origin")
	run("config", "receive.denyCurrentBranch", "updateInstead")
	run("commit", "--allow-empty", "-m", "init")
	return dir
}

type localRepoClientFactory struct{ remotePath string }

func (f localRepoClientFactory) NewClient(_ *v1alpha1.Repository, rootPath string) (git.Client, error) {
	return git.NewClientExt(f.remotePath, rootPath, &git.NopCreds{}, false, false, "", "")
}

func noteDrySHA(t *testing.T, remotePath, sha string) string {
	t.Helper()
	raw, err := getClientForClone(t, remotePath).GetCommitNote(t.Context(), sha, NoteNamespace)
	require.NoError(t, err)
	var note CommitNote
	require.NoError(t, json.Unmarshal([]byte(raw), &note))
	return note.DrySHA
}

func remoteHead(t *testing.T, remotePath, branch string) string {
	t.Helper()
	sha, err := runGitCmd(t.Context(), remotePath, "rev-parse", branch)
	require.NoError(t, err)
	return sha
}

// Real git remote: int skipped dry commit db205bd because of
// manifest-generate-paths and kept its note at 1265141, while stage's retry advanced to db205bd.
func TestAdvanceHydratorNote_RealignsEnvSkippedByPathFilter(t *testing.T) {
	remotePath, localPath := setupRepoWithRemote(t)
	commitAndPushBranch(t, localPath, "int")
	intNext := commitAndPushBranch(t, localPath, "int-next")
	commitAndPushBranch(t, localPath, "stage")
	stageNext := commitAndPushBranch(t, localPath, "stage-next")

	require.NoError(t, AddNote(t.Context(), getClientForClone(t, remotePath), "1265141", intNext, common.HydrationFormatSimple))
	require.NoError(t, AddNote(t.Context(), getClientForClone(t, remotePath), "db205bd", stageNext, common.HydrationFormatSimple))
	require.NotEqual(t, noteDrySHA(t, remotePath, intNext), noteDrySHA(t, remotePath, stageNext), "precondition: stalled state")

	svc := NewService(nil, nil, nil)
	svc.repoClientFactory = localRepoClientFactory{remotePath: remotePath}
	req := &apiclient.AdvanceHydratorNoteRequest{
		Repo:                &v1alpha1.Repository{Repo: remotePath},
		SyncBranch:          "int",
		TargetBranch:        "int-next",
		DrySha:              "db205bd",
		ExpectedHydratedSha: intNext,
	}
	resp, err := svc.AdvanceHydratorNote(t.Context(), req)
	require.NoError(t, err)
	assert.True(t, resp.NoteAdvanced)
	assert.Equal(t, intNext, resp.HydratedSha)

	assert.Equal(t, intNext, remoteHead(t, remotePath, "int-next"), "no new hydrated commit")
	assert.Equal(t, "db205bd", noteDrySHA(t, remotePath, intNext), "int realigned")
	assert.Equal(t, "db205bd", noteDrySHA(t, remotePath, stageNext), "stage note preserved")

	again, err := svc.AdvanceHydratorNote(t.Context(), req)
	require.NoError(t, err)
	assert.False(t, again.NoteAdvanced, "idempotent")
}

func TestAdvanceHydratorNote_RejectsEmptyDrySha(t *testing.T) {
	svc := NewService(nil, nil, nil)
	_, err := svc.AdvanceHydratorNote(t.Context(), &apiclient.AdvanceHydratorNoteRequest{
		Repo:         &v1alpha1.Repository{Repo: "https://example.com/repo.git"},
		SyncBranch:   "env",
		TargetBranch: "env-next",
	})
	require.ErrorContains(t, err, "dry sha is required")
}

// Another writer moves the hydrated branch after the controller verified it: no note is written.
func TestAdvanceHydratorNote_RefusesWhenBranchMoved(t *testing.T) {
	remotePath, localPath := setupRepoWithRemote(t)
	commitAndPushBranch(t, localPath, "int")
	verified := commitAndPushBranch(t, localPath, "int-next")
	require.NoError(t, AddNote(t.Context(), getClientForClone(t, remotePath), "1265141", verified, common.HydrationFormatSimple))

	_, err := runGitCmd(t.Context(), localPath, "checkout", "-q", "int-next")
	require.NoError(t, err)
	moved := commitAndPushBranch(t, localPath, "int-next-moved")
	_, err = runGitCmd(t.Context(), localPath, "push", "-q", "-f", "origin", moved+":refs/heads/int-next")
	require.NoError(t, err)

	svc := NewService(nil, nil, nil)
	svc.repoClientFactory = localRepoClientFactory{remotePath: remotePath}
	_, err = svc.AdvanceHydratorNote(t.Context(), &apiclient.AdvanceHydratorNoteRequest{
		Repo:                &v1alpha1.Repository{Repo: remotePath},
		SyncBranch:          "int",
		TargetBranch:        "int-next",
		DrySha:              "db205bd",
		ExpectedHydratedSha: verified,
	})
	require.ErrorContains(t, err, "moved from "+verified+" to "+moved)

	assert.Equal(t, "1265141", noteDrySHA(t, remotePath, verified), "verified commit's note unchanged")
	_, err = getClientForClone(t, remotePath).GetCommitNote(t.Context(), moved, NoteNamespace)
	require.Error(t, err, "no note written on the moved head")
}

// Test_CommitHydratedManifests_RefusesImplicitBareRepository reproduces the
// commit-server (source hydrator) variant of GHSA-32j2-vqvw-hj3m end to end.
//
// The attacker controls the hydrated target branch. It commits a layout that
// looks like a bare git repository (top-level HEAD, objects/, refs/ and a
// malicious config) plus a symlink hydrator.metadata -> .git/HEAD. When the
// commit server writes the top-level hydrator.metadata via os.Root (which
// follows symlinks that stay inside the clone), it overwrites the clone's real
// .git/HEAD. git then rejects the broken .git and, unless told otherwise,
// discovers the work tree itself as a bare repository, reads the committed
// config and runs the attacker's command on the next git invocation (here the
// git-notes fetch), inside the commit server, which holds push credentials.
//
// With the builtin git config (safe.bareRepository=explicit) git refuses to
// use the implicit bare repository, so the attacker's command never runs.
func Test_CommitHydratedManifests_RefusesImplicitBareRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on POSIX shell semantics in git config and on symlinks")
	}

	// Isolate from the host's system/global git config so the result depends
	// only on the client's builtin config. The git clients build their env from
	// os.Environ(), so these propagate into the git commands they run.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	// run performs the whole exploit against a service whose git clients are
	// built with or without the builtin git config, and reports which attacker
	// sentinel commands (if any) ran.
	run := func(t *testing.T, builtinConfig bool) (fired []string) {
		t.Helper()

		// sentinelDir receives one file per attacker config key that fires.
		sentinelDir := t.TempDir()

		origin := newBareRepoAttackOrigin(t, sentinelDir)

		service := NewService(git.NoopCredsStore{}, metrics.NewMetricsServer(), nil)
		// Test-only factory: build the real git client, toggling the builtin git
		// config so we can prove the fix is what blocks the exploit. No production
		// code is changed.
		service.repoClientFactory = &builtinConfigRepoClientFactory{builtinConfig: builtinConfig}

		req := &apiclient.CommitHydratedManifestsRequest{
			Repo:          &v1alpha1.Repository{Repo: "file://" + origin},
			TargetBranch:  "hydrated",
			SyncBranch:    "env/test",
			CommitMessage: "hydrate manifests",
			DrySha:        "0123456789abcdef0123456789abcdef01234567",
			// No paths: WriteForPaths still writes the top-level hydrator.metadata
			// (through the symlink, clobbering .git/HEAD), then the request reaches
			// the git-notes step, whose fetch is the first git command to run in
			// the hijacked bare repository.
		}

		// We don't assert on the error: whether or not the fix is present the
		// request fails (the hijacked work tree can't be committed to). The only
		// thing that distinguishes vulnerable from fixed is whether the attacker's
		// command ran.
		_, _ = service.CommitHydratedManifests(t.Context(), req)

		entries, err := os.ReadDir(sentinelDir)
		require.NoError(t, err)
		for _, e := range entries {
			fired = append(fired, e.Name())
		}
		return fired
	}

	t.Run("builtin config refuses the implicit bare repository", func(t *testing.T) {
		fired := run(t, true)
		assert.Empty(t, fired, "attacker command(s) ran: safe.bareRepository=explicit did not prevent the exploit")
	})

	// Control: without the builtin config, safe.bareRepository=all (git's
	// default) lets the implicit bare repository be used, so the exploit
	// succeeds. This proves the test reproduces the vulnerability.
	t.Run("without builtin config the exploit succeeds", func(t *testing.T) {
		// Pin git's default explicitly so the control does not depend on the git
		// version (a future git may default to safe.bareRepository=explicit).
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
		t.Setenv("GIT_CONFIG_VALUE_0", "all")
		fired := run(t, false)
		assert.Contains(t, fired, "uploadpack", "control did not reproduce the exploit: attacker command never ran")
		t.Logf("attacker config keys that fired without the fix: %v", fired)
	})
}

// builtinConfigRepoClientFactory builds a real git client for the commit
// server, letting a test toggle whether the builtin git config (which carries
// the GHSA-32j2-vqvw-hj3m fix) is applied. It mirrors the production
// repoClientFactory except for that toggle.
type builtinConfigRepoClientFactory struct {
	builtinConfig bool
}

func (f *builtinConfigRepoClientFactory) NewClient(repo *v1alpha1.Repository, rootPath string) (git.Client, error) {
	return git.NewClientExt(repo.Repo, rootPath, repo.GetGitCreds(git.NoopCredsStore{}), repo.IsInsecure(), repo.IsLFSEnabled(), repo.Proxy, repo.NoProxy, git.WithBuiltinGitConfig(f.builtinConfig))
}

// newBareRepoAttackOrigin creates a non-bare origin repo with a benign sync
// branch (env/test) and a malicious hydrated target branch. The target branch
// commits a bare-repository layout (HEAD, objects/, refs/, config) plus a
// symlink hydrator.metadata -> .git/HEAD. The committed config runs sentinel
// commands (touching files in sentinelDir) for several git config keys, so the
// test can report which key fires. It returns the origin path.
func newBareRepoAttackOrigin(t *testing.T, sentinelDir string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	}
	run("init", "--initial-branch=main", ".")
	run("config", "user.email", "attacker@example.com")
	run("config", "user.name", "attacker")
	// Lets the commit server push branches/notes into this checked-out repo.
	run("config", "receive.denyCurrentBranch", "updateInstead")

	// Benign sync branch.
	run("checkout", "-b", "env/test")
	run("commit", "--allow-empty", "-m", "sync")

	// Malicious hydrated target branch.
	run("checkout", "-b", "hydrated")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "objects"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "objects", "keep"), nil, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "refs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "refs", "keep"), nil, 0o644))
	// The config the implicit bare repository would use. remote.origin points at
	// the repository itself; its uploadpack/receivepack run an arbitrary command
	// before the real git transport. core.fsmonitor would run on index-reading
	// commands. Each sentinel touches a distinctly-named file so the test can
	// report which key actually fires.
	gitConfig := fmt.Sprintf(`[core]
	fsmonitor = "touch %[1]s/fsmonitor; false"
[remote "origin"]
	url = .
	uploadpack = "touch %[1]s/uploadpack; git-upload-pack"
	receivepack = "touch %[1]s/receivepack; git-receive-pack"
`, sentinelDir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte(gitConfig), 0o644))
	// The symlink the commit server writes through when it writes the top-level
	// hydrator.metadata, pointing into .git.
	require.NoError(t, os.Symlink(filepath.Join(".git", "HEAD"), filepath.Join(dir, "hydrator.metadata")))
	run("add", "HEAD", "objects/keep", "refs/keep", "config", "hydrator.metadata")
	run("commit", "-m", "payload")

	// Leave origin checked out on the benign branch, not the payload.
	run("checkout", "env/test")
	return dir
}
