package webhook

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/go-playground/webhooks/v6/gitea"

	"github.com/argoproj/argo-cd/v3/applicationset/generators"
	"github.com/argoproj/argo-cd/v3/applicationset/services/scm_provider"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	argosettings "github.com/argoproj/argo-cd/v3/util/settings"
	"github.com/argoproj/argo-cd/v3/util/webhook"
)

type generatorMock struct {
	mock.Mock
}

func (g *generatorMock) GetTemplate(_ *v1alpha1.ApplicationSetGenerator) *v1alpha1.ApplicationSetTemplate {
	return &v1alpha1.ApplicationSetTemplate{}
}

func (g *generatorMock) GenerateParams(_ *v1alpha1.ApplicationSetGenerator, _ *v1alpha1.ApplicationSet, _ client.Client) ([]map[string]any, error) {
	return []map[string]any{}, nil
}

func (g *generatorMock) GetRequeueAfter(_ *v1alpha1.ApplicationSetGenerator) time.Duration {
	d, _ := time.ParseDuration("10s")
	return d
}

// The tests in this package exercise payload handling with unsigned requests,
// so they run with unauthenticated events allowed.
func TestMain(m *testing.M) {
	os.Setenv(webhook.EnvWebhookAllowUnauthenticated, "true")
	os.Exit(m.Run())
}

func TestWebhookHandler(t *testing.T) {
	t.Parallel()
	tt := []struct {
		desc            string
		headerKey       string
		headerValue     string
		effectedAppSets []string
		payloadFile     string
		// payloadAction, if set, replaces the "opened" action of the payload file in memory,
		// so a real upstream fixture can be exercised with another action
		payloadAction      string
		expectedStatusCode int
		expectedRefresh    bool
	}{
		{
			desc:               "WebHook from a GitHub repository via Commit",
			headerKey:          "X-GitHub-Event",
			headerValue:        "push",
			payloadFile:        "github-commit-event.json",
			effectedAppSets:    []string{"git-github", "git-github-ssh", "git-github-alt-ssh", "matrix-git-github", "merge-git-github", "matrix-scm-git-github", "matrix-nested-git-github", "merge-nested-git-github", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitHub repository via Commit shorthand",
			headerKey:          "X-GitHub-Event",
			headerValue:        "push",
			payloadFile:        "github-commit-event-feature-branch.json",
			effectedAppSets:    []string{"github-shorthand", "matrix-pull-request-github-plugin", "plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitHub repository via Commit to branch",
			headerKey:          "X-GitHub-Event",
			headerValue:        "push",
			payloadFile:        "github-commit-branch-event.json",
			effectedAppSets:    []string{"git-github", "git-github-ssh", "git-github-alt-ssh", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitHub ping event",
			headerKey:          "X-GitHub-Event",
			headerValue:        "ping",
			payloadFile:        "github-ping-event.json",
			effectedAppSets:    []string{"git-github", "git-github-ssh", "git-github-alt-ssh", "plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from a GitLab repository via Commit",
			headerKey:          "X-Gitlab-Event",
			headerValue:        "Push Hook",
			payloadFile:        "gitlab-event.json",
			effectedAppSets:    []string{"git-gitlab", "git-gitlab-ssh", "git-gitlab-alt-ssh", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitHub repository via tag push matching a semver constraint",
			headerKey:          "X-GitHub-Event",
			headerValue:        "push",
			payloadFile:        "github-tag-event.json",
			effectedAppSets:    []string{"git-github-tag", "git-github-semver", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitLab repository via tag push matching a semver constraint",
			headerKey:          "X-Gitlab-Event",
			headerValue:        "Tag Push Hook",
			payloadFile:        "gitlab-tag-event.json",
			effectedAppSets:    []string{"git-gitlab-tag", "git-gitlab-semver", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a System Hook via Commit",
			headerKey:          "X-Gitlab-Event",
			headerValue:        "System Hook",
			payloadFile:        "gitlab-event.json",
			effectedAppSets:    []string{"git-gitlab", "git-gitlab-ssh", "git-gitlab-alt-ssh", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook with an unknown event",
			headerKey:          "X-Random-Event",
			headerValue:        "Push Hook",
			payloadFile:        "gitlab-event.json",
			effectedAppSets:    []string{"git-gitlab", "git-gitlab-ssh", "git-gitlab-alt-ssh", "plugin"},
			expectedStatusCode: http.StatusBadRequest,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook with an invalid event",
			headerKey:          "X-Random-Event",
			headerValue:        "Push Hook",
			payloadFile:        "invalid-event.json",
			effectedAppSets:    []string{"git-gitlab", "git-gitlab-ssh", "git-gitlab-alt-ssh", "plugin"},
			expectedStatusCode: http.StatusBadRequest,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from Bitbucket Server is not supported",
			headerKey:          "X-Event-Key",
			headerValue:        "repo:refs_changed",
			payloadFile:        "github-commit-event.json",
			expectedStatusCode: http.StatusBadRequest,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from Gogs is not supported",
			headerKey:          "X-Gogs-Event",
			headerValue:        "push",
			payloadFile:        "github-commit-event.json",
			expectedStatusCode: http.StatusBadRequest,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from a GitHub repository via pull_request opened event",
			headerKey:          "X-GitHub-Event",
			headerValue:        "pull_request",
			payloadFile:        "github-pull-request-opened-event.json",
			effectedAppSets:    []string{"pull-request-github", "matrix-pull-request-github", "matrix-scm-pull-request-github", "merge-pull-request-github", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitHub repository via pull_request assigned event",
			headerKey:          "X-GitHub-Event",
			headerValue:        "pull_request",
			payloadFile:        "github-pull-request-assigned-event.json",
			effectedAppSets:    []string{"pull-request-github", "matrix-pull-request-github", "matrix-scm-pull-request-github", "merge-pull-request-github", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from a GitHub repository via pull_request labeled event",
			headerKey:          "X-GitHub-Event",
			headerValue:        "pull_request",
			payloadFile:        "github-pull-request-labeled-event.json",
			effectedAppSets:    []string{"pull-request-github", "matrix-pull-request-github", "matrix-scm-pull-request-github", "merge-pull-request-github", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitLab repository via open merge request event",
			headerKey:          "X-Gitlab-Event",
			headerValue:        "Merge Request Hook",
			payloadFile:        "gitlab-merge-request-open-event.json",
			effectedAppSets:    []string{"pull-request-gitlab", "pull-request-gitlab-path", "pull-request-gitlab-path-case", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a GitLab repository via approval merge request event",
			headerKey:          "X-Gitlab-Event",
			headerValue:        "Merge Request Hook",
			payloadFile:        "gitlab-merge-request-approval-event.json",
			effectedAppSets:    []string{"pull-request-gitlab", "pull-request-gitlab-path", "pull-request-gitlab-path-case", "plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from a Azure DevOps repository via Commit",
			headerKey:          "X-Vss-Activityid",
			headerValue:        "Push Hook",
			payloadFile:        "azuredevops-push.json",
			effectedAppSets:    []string{"git-azure-devops", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Azure DevOps repository via pull request event",
			headerKey:          "X-Vss-Activityid",
			headerValue:        "Pull Request Hook",
			payloadFile:        "azuredevops-pull-request.json",
			effectedAppSets:    []string{"pull-request-azure-devops", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from GHCR via package published event",
			headerKey:          "X-GitHub-Event",
			headerValue:        "package",
			payloadFile:        "ghcr-package-event.json",
			effectedAppSets:    []string{"oci-ghcr", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Gitea repository via push event",
			headerKey:          "X-Gitea-Event",
			headerValue:        "push",
			payloadFile:        "gitea-push-event.json",
			effectedAppSets:    []string{"git-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Forgejo repository via push event (X-Forgejo-Event header)",
			headerKey:          "X-Forgejo-Event",
			headerValue:        "push",
			payloadFile:        "gitea-push-event.json",
			effectedAppSets:    []string{"git-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request opened event",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request",
			payloadFile:        "gitea-pull-request-opened-event.json",
			effectedAppSets:    []string{"pull-request-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Forgejo repository via pull_request opened event (X-Forgejo-Event header)",
			headerKey:          "X-Forgejo-Event",
			headerValue:        "pull_request",
			payloadFile:        "gitea-pull-request-opened-event.json",
			effectedAppSets:    []string{"pull-request-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request_sync event",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request_sync",
			payloadFile:        "gitea-pull-request-opened-event.json",
			payloadAction:      "synchronized",
			effectedAppSets:    []string{"pull-request-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request_sync event with an action that does not refresh",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request_sync",
			payloadFile:        "gitea-pull-request-opened-event.json",
			payloadAction:      "assigned",
			effectedAppSets:    []string{"pull-request-gitea"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request_label event",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request_label",
			payloadFile:        "gitea-pull-request-label-event.json",
			effectedAppSets:    []string{"pull-request-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request with unallowed action",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request",
			payloadFile:        "gitea-pull-request-assigned-event.json",
			effectedAppSets:    []string{"pull-request-gitea"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    false,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request closed action",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request",
			payloadFile:        "gitea-pull-request-opened-event.json",
			payloadAction:      "closed",
			effectedAppSets:    []string{"pull-request-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request reopened action",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request",
			payloadFile:        "gitea-pull-request-opened-event.json",
			payloadAction:      "reopened",
			effectedAppSets:    []string{"pull-request-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
		{
			desc:               "WebHook from a Gitea repository via pull_request_label label_cleared action",
			headerKey:          "X-Gitea-Event",
			headerValue:        "pull_request_label",
			payloadFile:        "gitea-pull-request-opened-event.json",
			payloadAction:      "label_cleared",
			effectedAppSets:    []string{"pull-request-gitea", "plugin", "matrix-pull-request-github-plugin"},
			expectedStatusCode: http.StatusOK,
			expectedRefresh:    true,
		},
	}

	namespace := "test"
	webhookParallelism := 10
	fakeClient := newFakeClient(namespace)
	scheme := runtime.NewScheme()
	err := v1alpha1.AddToScheme(scheme)
	require.NoError(t, err)
	err = v1alpha1.AddToScheme(scheme)
	require.NoError(t, err)

	for _, test := range tt {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				fakeAppWithGitGenerator("git-github", namespace, "https://github.com/org/repo"),
				fakeAppWithGitGenerator("git-github-copy", namespace, "https://github.com/org/repo-copy"),
				fakeAppWithGitGenerator("git-github-ssh", namespace, "ssh://git@github.com/org/repo"),
				fakeAppWithGitGenerator("git-github-alt-ssh", namespace, "ssh://git@ssh.github.com:443/org/repo"),
				fakeAppWithGitGenerator("git-gitlab", namespace, "https://gitlab.com/group/name"),
				fakeAppWithGitGenerator("git-gitlab-ssh", namespace, "ssh://git@gitlab.com/group/name"),
				fakeAppWithGitGenerator("git-gitlab-alt-ssh", namespace, "ssh://git@altssh.gitlab.com:443/group/name"),
				fakeAppWithGitGenerator("git-azure-devops", namespace, "https://dev.azure.com/fabrikam-fiber-inc/DefaultCollection/_git/Fabrikam-Fiber-Git"),
				fakeAppWithGitGenerator("git-gitea", namespace, "http://localhost:3000/example/example"),
				fakeAppWithGitGeneratorWithRevision("github-shorthand", namespace, "https://github.com/org/repo", "env/dev"),
				fakeAppWithGitGeneratorWithRevision("git-github-tag", namespace, "https://github.com/org/repo", "v1.2.0"),
				fakeAppWithGitGeneratorWithRevision("git-github-semver", namespace, "https://github.com/org/repo", ">=1.0.0 <2.0.0"),
				fakeAppWithGitGeneratorWithRevision("git-github-semver-nomatch", namespace, "https://github.com/org/repo", "2.*"),
				fakeAppWithGitGeneratorWithRevision("git-gitlab-tag", namespace, "https://gitlab.com/group/name", "refs/tags/v1.2.0"),
				fakeAppWithGitGeneratorWithRevision("git-gitlab-semver", namespace, "https://gitlab.com/group/name", "1.*"),
				fakeAppWithGitGeneratorWithRevision("git-gitlab-semver-nomatch", namespace, "https://gitlab.com/group/name", "2.*"),
				fakeAppWithGithubPullRequestGenerator("pull-request-github", namespace, "CodErTOcat", "Hello-World"),
				fakeAppWithGitlabPullRequestGenerator("pull-request-gitlab", namespace, "100500"),
				fakeAppWithGitlabPullRequestGenerator("pull-request-gitlab-path", namespace, "group/name"),
				fakeAppWithGitlabPullRequestGenerator("pull-request-gitlab-path-case", namespace, "Group/Name"),
				fakeAppWithGitlabPullRequestGenerator("pull-request-gitlab-path-nomatch", namespace, "group/other"),
				fakeAppWithAzureDevOpsPullRequestGenerator("pull-request-azure-devops", namespace, "DefaultCollection", "Fabrikam"),
				fakeAppWithGiteaPullRequestGenerator("pull-request-gitea", namespace, "example", "example", "http://localhost:3000/"),
				fakeAppWithPluginGenerator("plugin", namespace),
				fakeAppWithOciGenerator("oci-ghcr", namespace, "oci://ghcr.io/org/image", "1.0.0"),
				fakeAppWithMatrixAndGitGenerator("matrix-git-github", namespace, "https://github.com/org/repo"),
				fakeAppWithMatrixAndPullRequestGenerator("matrix-pull-request-github", namespace, "Codertocat", "Hello-World"),
				fakeAppWithMatrixAndScmWithGitGenerator("matrix-scm-git-github", namespace, "org"),
				fakeAppWithMatrixAndScmWithPullRequestGenerator("matrix-scm-pull-request-github", namespace, "Codertocat"),
				fakeAppWithMatrixAndNestedGitGenerator("matrix-nested-git-github", namespace, "https://github.com/org/repo"),
				fakeAppWithMatrixAndPullRequestGeneratorWithPluginGenerator("matrix-pull-request-github-plugin", namespace, "coDErtoCat", "HeLLO-WorLD", "plugin-cm"),
				fakeAppWithMergeAndGitGenerator("merge-git-github", namespace, "https://github.com/org/repo"),
				fakeAppWithMergeAndPullRequestGenerator("merge-pull-request-github", namespace, "Codertocat", "Hello-World"),
				fakeAppWithMergeAndNestedGitGenerator("merge-nested-git-github", namespace, "https://github.com/org/repo"),
			).Build()
			set := argosettings.NewSettingsManager(t.Context(), fakeClient, namespace)
			h, err := NewWebhookHandler(webhookParallelism, set, fc, mockGenerators())
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", http.NoBody)
			req.Header.Set(test.headerKey, test.headerValue)
			eventJSON, err := os.ReadFile(filepath.Join("testdata", test.payloadFile))
			require.NoError(t, err)
			if test.payloadAction != "" {
				require.Contains(t, string(eventJSON), `"action": "opened"`)
				eventJSON = bytes.Replace(eventJSON, []byte(`"action": "opened"`), []byte(`"action": "`+test.payloadAction+`"`), 1)
			}
			req.Body = io.NopCloser(bytes.NewReader(eventJSON))
			w := httptest.NewRecorder()

			h.Handler(w, req)
			close(h.queue)
			h.Wait()
			assert.Equal(t, test.expectedStatusCode, w.Code)

			list := &v1alpha1.ApplicationSetList{}
			err = fc.List(t.Context(), list)
			require.NoError(t, err)
			effectedAppSetsAsExpected := make(map[string]bool)
			for _, appSetName := range test.effectedAppSets {
				effectedAppSetsAsExpected[appSetName] = false
			}
			for i := range list.Items {
				gotAppSet := &list.Items[i]
				if _, isEffected := effectedAppSetsAsExpected[gotAppSet.Name]; isEffected {
					expected, got := test.expectedRefresh, gotAppSet.RefreshRequired()
					require.Equalf(t, expected, got, "unexpected RefreshRequired() for appset '%s' expect: %v got: %v", gotAppSet.Name, expected, got)
					effectedAppSetsAsExpected[gotAppSet.Name] = true
				} else {
					assert.False(t, gotAppSet.RefreshRequired())
				}
			}
			for appSetName, checked := range effectedAppSetsAsExpected {
				assert.True(t, checked, "appset %s not found", appSetName)
			}
		})
	}
}

func mockGenerators() map[string]generators.Generator {
	// generatorMockList := generatorMock{}
	generatorMockGit := &generatorMock{}
	generatorMockPR := &generatorMock{}
	generatorMockPlugin := &generatorMock{}
	generatorMockOCI := &generatorMock{}
	mockSCMProvider := &scm_provider.MockProvider{
		Repos: []*scm_provider.Repository{
			{
				Organization: "myorg",
				Repository:   "repo1",
				URL:          "git@github.com:org/repo.git",
				Branch:       "main",
				SHA:          "0bc57212c3cbbec69d20b34c507284bd300def5b",
			},
			{
				Organization: "Codertocat",
				Repository:   "Hello-World",
				URL:          "git@github.com:Codertocat/Hello-World.git",
				Branch:       "main",
				SHA:          "59d0",
			},
		},
	}
	generatorMockSCM := generators.NewTestSCMProviderGenerator(mockSCMProvider)

	terminalMockGenerators := map[string]generators.Generator{
		"List":        generators.NewListGenerator(),
		"Git":         generatorMockGit,
		"SCMProvider": generatorMockSCM,
		"PullRequest": generatorMockPR,
		"Plugin":      generatorMockPlugin,
		"Oci":         generatorMockOCI,
	}

	nestedGenerators := map[string]generators.Generator{
		"List":        terminalMockGenerators["List"],
		"Git":         terminalMockGenerators["Git"],
		"SCMProvider": terminalMockGenerators["SCMProvider"],
		"PullRequest": terminalMockGenerators["PullRequest"],
		"Plugin":      terminalMockGenerators["Plugin"],
		"Oci":         terminalMockGenerators["Oci"],
		"Matrix":      generators.NewMatrixGenerator(terminalMockGenerators),
		"Merge":       generators.NewMergeGenerator(terminalMockGenerators),
	}

	return map[string]generators.Generator{
		"List":        terminalMockGenerators["List"],
		"Git":         terminalMockGenerators["Git"],
		"SCMProvider": terminalMockGenerators["SCMProvider"],
		"PullRequest": terminalMockGenerators["PullRequest"],
		"Plugin":      terminalMockGenerators["Plugin"],
		"Oci":         terminalMockGenerators["Oci"],
		"Matrix":      generators.NewMatrixGenerator(nestedGenerators),
		"Merge":       generators.NewMergeGenerator(nestedGenerators),
	}
}

// TestWebhookHandlerRejectsRequests covers the responses the ApplicationSet webhook
// shares with the API server webhook for requests it cannot accept.
func TestWebhookHandlerRejectsRequests(t *testing.T) {
	t.Parallel()
	namespace := "test"
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	ghcrEvent, err := os.ReadFile(filepath.Join("testdata", "ghcr-package-event.json"))
	require.NoError(t, err)

	tests := []struct {
		desc               string
		headerValue        string
		body               []byte
		expectedStatusCode int
		expectedBody       string
	}{
		{
			desc:               "GHCR event without a valid signature is unauthorized",
			headerValue:        "package",
			body:               ghcrEvent,
			expectedStatusCode: http.StatusUnauthorized,
			expectedBody:       "Unauthorized",
		},
		{
			desc:               "payload over webhook.maxPayloadSizeMB is rejected",
			headerValue:        "push",
			body:               bytes.Repeat([]byte("a"), 1024*1024+1),
			expectedStatusCode: http.StatusBadRequest,
			expectedBody:       "Webhook processing failed: payload must be valid JSON under 1 MB",
		},
		{
			desc:               "parse error is not echoed to the caller",
			headerValue:        "issues",
			body:               []byte(`{}`),
			expectedStatusCode: http.StatusBadRequest,
			expectedBody:       "Webhook processing failed",
		},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()
			kubeClient := newFakeClientWithSettings(namespace,
				map[string]string{"webhook.maxPayloadSizeMB": "1"},
				map[string][]byte{"webhook.github.secret": []byte("secret")},
			)
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			set := argosettings.NewSettingsManager(t.Context(), kubeClient, namespace)
			h, err := NewWebhookHandler(1, set, fc, mockGenerators())
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", bytes.NewReader(test.body))
			req.Header.Set("X-GitHub-Event", test.headerValue)
			w := httptest.NewRecorder()

			h.Handler(w, req)
			close(h.queue)
			h.Wait()

			assert.Equal(t, test.expectedStatusCode, w.Code)
			assert.Equal(t, test.expectedBody, strings.TrimSpace(w.Body.String()))
		})
	}
}

func TestShouldRefreshPRGeneratorGitea(t *testing.T) {
	t.Parallel()
	info := &prGeneratorInfo{
		Gitea: &prGeneratorGiteaInfo{
			Owner:       "myorg",
			Repo:        "myrepo",
			APIHostname: "gitea.example.com",
		},
	}
	tests := []struct {
		name string
		gen  *v1alpha1.PullRequestGenerator
		want bool
	}{
		{
			name: "match",
			gen: &v1alpha1.PullRequestGenerator{
				Gitea: &v1alpha1.PullRequestGeneratorGitea{Owner: "myorg", Repo: "myrepo", API: "http://gitea.example.com/"},
			},
			want: true,
		},
		{
			name: "owner case-insensitive match",
			gen: &v1alpha1.PullRequestGenerator{
				Gitea: &v1alpha1.PullRequestGeneratorGitea{Owner: "MyOrg", Repo: "myrepo", API: "http://gitea.example.com/"},
			},
			want: true,
		},
		{
			name: "repo case-insensitive match",
			gen: &v1alpha1.PullRequestGenerator{
				Gitea: &v1alpha1.PullRequestGeneratorGitea{Owner: "myorg", Repo: "MyRepo", API: "http://gitea.example.com/"},
			},
			want: true,
		},
		{
			name: "owner mismatch",
			gen: &v1alpha1.PullRequestGenerator{
				Gitea: &v1alpha1.PullRequestGeneratorGitea{Owner: "other-org", Repo: "myrepo", API: "http://gitea.example.com/"},
			},
			want: false,
		},
		{
			name: "repo mismatch",
			gen: &v1alpha1.PullRequestGenerator{
				Gitea: &v1alpha1.PullRequestGeneratorGitea{Owner: "myorg", Repo: "other-repo", API: "http://gitea.example.com/"},
			},
			want: false,
		},
		{
			name: "hostname mismatch",
			gen: &v1alpha1.PullRequestGenerator{
				Gitea: &v1alpha1.PullRequestGeneratorGitea{Owner: "myorg", Repo: "myrepo", API: "http://other-gitea.example.com/"},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, shouldRefreshPRGenerator(tt.gen, info))
		})
	}
}

// TestParserOptionsParity makes sure every webhook event the Argo CD API server
// handles is also handled by the ApplicationSet webhook, so a provider added to one
// handler is not silently missing from the other.
func TestParserOptionsParity(t *testing.T) {
	// Providers the Argo CD webhook handles that the ApplicationSet webhook does not
	// yet. Delete an entry when adding that provider to appSetParserOptions.
	knownGaps := map[string]bool{
		"bitbucket":       true,
		"bitbucketserver": true,
		"gogs":            true,
		"harbor":          true,
		"dockerhub":       true,
	}

	argocdEvents := parserEvents(webhook.ArgoCDParserOptions())
	appSetEvents := parserEvents(appSetParserOptions())
	for event := range argocdEvents {
		provider, _, _ := strings.Cut(event, ":")
		if knownGaps[provider] {
			assert.NotContains(t, appSetEvents, event, "the ApplicationSet webhook handles %s now, remove %q from knownGaps", event, provider)
			continue
		}
		assert.Contains(t, appSetEvents, event, "the Argo CD webhook handles %s but the ApplicationSet webhook does not", event)
	}
}

// parserEvents flattens opts into "provider:event" keys, e.g. "github:push".
func parserEvents(opts webhook.ParserOptions) map[string]bool {
	events := map[string]bool{}
	add := func(provider string, event any) {
		events[fmt.Sprintf("%s:%v", provider, event)] = true
	}
	for _, e := range opts.AzureDevOpsEvents {
		add("azuredevops", e)
	}
	for _, e := range opts.GogsEvents {
		add("gogs", e)
	}
	for _, e := range opts.GitHubEvents {
		add("github", e)
	}
	for _, e := range opts.GitLabEvents {
		add("gitlab", e)
	}
	for _, e := range opts.BitbucketEvents {
		add("bitbucket", e)
	}
	for _, e := range opts.BitbucketServerEvents {
		add("bitbucketserver", e)
	}
	if opts.Harbor {
		add("harbor", "registry")
	}
	if opts.GHCR {
		add("ghcr", "registry")
	}
	if opts.DockerHub {
		add("dockerhub", "registry")
	}
	return events
}

func TestGenRevisionHasChanged(t *testing.T) {
	t.Parallel()
	type args struct {
		gen         *v1alpha1.GitGenerator
		revision    string
		touchedHead bool
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{name: "touchedHead", args: args{
			gen:         &v1alpha1.GitGenerator{},
			revision:    "main",
			touchedHead: true,
		}, want: true},
		{name: "didntTouchHead", args: args{
			gen:         &v1alpha1.GitGenerator{},
			revision:    "main",
			touchedHead: false,
		}, want: false},
		{name: "foundEqualShort", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "dev"},
			revision:    "dev",
			touchedHead: true,
		}, want: true},
		{name: "foundEqualLongGen", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "refs/heads/dev"},
			revision:    "dev",
			touchedHead: true,
		}, want: true},
		{name: "foundNotEqualLongGen", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "refs/heads/dev"},
			revision:    "main",
			touchedHead: true,
		}, want: false},
		{name: "foundNotEqualShort", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "dev"},
			revision:    "main",
			touchedHead: false,
		}, want: false},
		{name: "foundEqualTag", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "v3.14.1"},
			revision:    "v3.14.1",
			touchedHead: false,
		}, want: true},
		{name: "foundEqualTagLongGen", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "refs/tags/v3.14.1"},
			revision:    "v3.14.1",
			touchedHead: false,
		}, want: true},
		// A semver constraint is resolved by util/git when the generator runs, so a
		// push of a matching tag must refresh it, exactly as it does for an
		// Application with the same target revision.
		{name: "foundSemverConstraint", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: ">=1.0.0"},
			revision:    "v1.2.3",
			touchedHead: false,
		}, want: true},
		{name: "foundSemverConstraintWildcard", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "1.*"},
			revision:    "1.1.0",
			touchedHead: false,
		}, want: true},
		{name: "notFoundSemverConstraint", args: args{
			gen:         &v1alpha1.GitGenerator{Revision: "1.*"},
			revision:    "2.0.0",
			touchedHead: false,
		}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equalf(t, tt.want, webhook.RevisionHasChanged(tt.args.gen.Revision, tt.args.revision, tt.args.touchedHead), "RevisionHasChanged(%v, %v, %v)", tt.args.gen.Revision, tt.args.revision, tt.args.touchedHead)
		})
	}
}

// The refresh request must not write the spec back: a whole-object patch adds empty generator
// templates, which tools managing the ApplicationSet report as drift.
func TestRefreshApplicationSetPatchesOnlyTheAnnotation(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	appSet := fakeAppWithGitGenerator("git-github", "argocd", "https://github.com/org/repo")
	appSet.Annotations = map[string]string{"unrelated": "kept"}

	var patches []string
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(appSet).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				data, err := patch.Data(obj)
				require.NoError(t, err)
				assert.Equal(t, types.MergePatchType, patch.Type())
				patches = append(patches, string(data))
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()

	require.NoError(t, refreshApplicationSet(fc, appSet.DeepCopy()))

	require.Len(t, patches, 1)
	assert.JSONEq(t, `{"metadata":{"annotations":{"argocd.argoproj.io/application-set-refresh":"true"}}}`, patches[0])

	var got v1alpha1.ApplicationSet
	require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(appSet), &got))
	assert.Equal(t, map[string]string{"unrelated": "kept", common.AnnotationApplicationSetRefresh: "true"}, got.Annotations)
}

func fakeAppWithGitGenerator(name, namespace, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Git: &v1alpha1.GitGenerator{
						RepoURL:  repo,
						Revision: "master",
					},
				},
			},
		},
	}
}

func fakeAppWithGitGeneratorWithRevision(name, namespace, repo, revision string) *v1alpha1.ApplicationSet {
	appSet := fakeAppWithGitGenerator(name, namespace, repo)
	appSet.Spec.Generators[0].Git.Revision = revision
	return appSet
}

func fakeAppWithGitlabPullRequestGenerator(name, namespace, projectId string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					PullRequest: &v1alpha1.PullRequestGenerator{
						GitLab: &v1alpha1.PullRequestGeneratorGitLab{
							Project: projectId,
						},
					},
				},
			},
		},
	}
}

func fakeAppWithGithubPullRequestGenerator(name, namespace, owner, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					PullRequest: &v1alpha1.PullRequestGenerator{
						Github: &v1alpha1.PullRequestGeneratorGithub{
							Owner: owner,
							Repo:  repo,
						},
					},
				},
			},
		},
	}
}

func fakeAppWithGiteaPullRequestGenerator(name, namespace, owner, repo, api string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					PullRequest: &v1alpha1.PullRequestGenerator{
						Gitea: &v1alpha1.PullRequestGeneratorGitea{
							Owner: owner,
							Repo:  repo,
							API:   api,
						},
					},
				},
			},
		},
	}
}

func fakeAppWithAzureDevOpsPullRequestGenerator(name, namespace, project, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					PullRequest: &v1alpha1.PullRequestGenerator{
						AzureDevOps: &v1alpha1.PullRequestGeneratorAzureDevOps{
							Project: project,
							Repo:    repo,
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMatrixAndGitGenerator(name, namespace, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Matrix: &v1alpha1.MatrixGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								List: &v1alpha1.ListGenerator{},
							},
							{
								Git: &v1alpha1.GitGenerator{
									RepoURL: repo,
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMatrixAndPullRequestGenerator(name, namespace, owner, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Matrix: &v1alpha1.MatrixGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								List: &v1alpha1.ListGenerator{},
							},
							{
								PullRequest: &v1alpha1.PullRequestGenerator{
									Github: &v1alpha1.PullRequestGeneratorGithub{
										Owner: owner,
										Repo:  repo,
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMatrixAndScmWithGitGenerator(name, namespace, owner string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Matrix: &v1alpha1.MatrixGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								SCMProvider: &v1alpha1.SCMProviderGenerator{
									CloneProtocol: "ssh",
									Github: &v1alpha1.SCMProviderGeneratorGithub{
										Organization: owner,
									},
								},
							},
							{
								Git: &v1alpha1.GitGenerator{
									RepoURL: "{{ url }}",
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMatrixAndScmWithPullRequestGenerator(name, namespace, owner string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Matrix: &v1alpha1.MatrixGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								SCMProvider: &v1alpha1.SCMProviderGenerator{
									CloneProtocol: "https",
									Github: &v1alpha1.SCMProviderGeneratorGithub{
										Organization: owner,
									},
								},
							},
							{
								PullRequest: &v1alpha1.PullRequestGenerator{
									Github: &v1alpha1.PullRequestGeneratorGithub{
										Owner: "{{ organization }}",
										Repo:  "{{ repository }}",
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMatrixAndNestedGitGenerator(name, namespace, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Matrix: &v1alpha1.MatrixGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								List: &v1alpha1.ListGenerator{},
							},
							{
								Matrix: &apiextensionsv1.JSON{
									Raw: fmt.Appendf(nil, `{
										"Generators": [
											{
												"List": {
													"Elements": [
														{
															"repository": "%s"
														}
													]
												}
											},
											{
												"Git": {
													"RepoURL": "{{ repository }}"
												}
											}
										]
									}`, repo),
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMergeAndGitGenerator(name, namespace, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Merge: &v1alpha1.MergeGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								Git: &v1alpha1.GitGenerator{
									RepoURL: repo,
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMergeAndPullRequestGenerator(name, namespace, owner, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Merge: &v1alpha1.MergeGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								PullRequest: &v1alpha1.PullRequestGenerator{
									Github: &v1alpha1.PullRequestGeneratorGithub{
										Owner: owner,
										Repo:  repo,
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithMergeAndNestedGitGenerator(name, namespace, repo string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Merge: &v1alpha1.MergeGenerator{
						MergeKeys: []string{
							"server",
						},
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								List: &v1alpha1.ListGenerator{},
							},
							{
								Merge: &apiextensionsv1.JSON{
									Raw: fmt.Appendf(nil, `{
										"MergeKeys": ["server"],
										"Generators": [
											{
												"List": {}
											},
											{
												"Git": {
													"RepoURL": "%s"
												}
											}
										]
									}`, repo),
								},
							},
						},
					},
				},
			},
		},
	}
}

func fakeAppWithPluginGenerator(name, namespace string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Plugin: &v1alpha1.PluginGenerator{
						ConfigMapRef: v1alpha1.PluginConfigMapRef{
							Name: "test",
						},
					},
				},
			},
		},
	}
}

func fakeAppWithOciGenerator(name, namespace, repoURL, revision string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Oci: &v1alpha1.OciGenerator{
						RepoURL:  repoURL,
						Revision: revision,
					},
				},
			},
		},
	}
}

func fakeAppWithMatrixAndPullRequestGeneratorWithPluginGenerator(name, namespace, owner, repo, configmapName string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		Name:      name,
		Namespace: namespace,
		Spec: v1alpha1.ApplicationSetSpec{
			Generators: []v1alpha1.ApplicationSetGenerator{
				{
					Matrix: &v1alpha1.MatrixGenerator{
						Generators: []v1alpha1.ApplicationSetNestedGenerator{
							{
								PullRequest: &v1alpha1.PullRequestGenerator{
									Github: &v1alpha1.PullRequestGeneratorGithub{
										Owner: owner,
										Repo:  repo,
									},
								},
							},
							{
								Plugin: &v1alpha1.PluginGenerator{
									ConfigMapRef: v1alpha1.PluginConfigMapRef{
										Name: configmapName,
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func newFakeClient(ns string) *kubefake.Clientset {
	return newFakeClientWithSettings(ns, nil, nil)
}

// newFakeClientWithSettings returns a clientset holding argocd-cm and argocd-secret
// with the given extra data.
func newFakeClientWithSettings(ns string, cmData map[string]string, secretData map[string][]byte) *kubefake.Clientset {
	data := map[string][]byte{
		"server.secretkey": nil,
	}
	maps.Copy(data, secretData)
	return kubefake.NewClientset(&corev1.ConfigMap{Name: "argocd-cm", Namespace: ns, Labels: map[string]string{
		"app.kubernetes.io/part-of": "argocd",
	}, Data: cmData}, &corev1.Secret{
		Name:      common.ArgoCDSecretName,
		Namespace: ns,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: data,
	})
}

func TestGetPRGeneratorInfoGiteaWithoutRepository(t *testing.T) {
	t.Parallel()
	assert.Nil(t, getPRGeneratorInfo(gitea.PullRequestPayload{Action: "opened"}))
}
