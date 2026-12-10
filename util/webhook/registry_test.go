package webhook

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"

	"k8s.io/apimachinery/pkg/runtime"
	kubetesting "k8s.io/client-go/testing"
)

func TestNormalizeOCI(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		url      string
		expected string
	}{
		{"strips oci:// prefix and lowercases", "oci://GHCR.IO/USER/REPO", "ghcr.io/user/repo"},
		{"strips oci:// prefix and trailing slash", "oci://ghcr.io/user/repo/", "ghcr.io/user/repo"},
		{"already normalized with prefix", "oci://ghcr.io/user/repo", "ghcr.io/user/repo"},
		{"without oci:// prefix", "ghcr.io/user/repo", "ghcr.io/user/repo"},
		{"uppercase without prefix", "GHCR.IO/USER/REPO", "ghcr.io/user/repo"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := NormalizeOCI(tt.url)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestGHCRHandlerCanHandle(t *testing.T) {
	t.Parallel()
	h := NewGHCRParser("")

	tests := []struct {
		name     string
		event    string
		expected bool
	}{
		{"package event", "package", true},
		{"registry package event", "registry_package", false},
		{"push event", "push", false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody)
			req.Header.Set("X-GitHub-Event", tt.event)
			assert.Equal(t, tt.expected, h.CanHandle(req))
		})
	}
}

func TestRegistryPackageEvent(t *testing.T) {
	hook := test.NewGlobal()
	h := NewMockHandler(nil, []string{})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", http.NoBody)
	req.Header.Set("X-GitHub-Event", "package")
	payload, err := os.ReadFile("testdata/ghcr-package-event.json")
	require.NoError(t, err)
	req.Body = io.NopCloser(bytes.NewReader(payload))

	w := httptest.NewRecorder()
	h.Handler(w, req)
	h.Shutdown()

	assert.Equal(t, http.StatusOK, w.Code)
	assertLogContains(t, hook, "Received registry webhook event")
}

func TestHandleRegistryEvent_RefreshMatchingApp(t *testing.T) {
	hook := test.NewGlobal()

	patchedApps := []string{}

	reaction := func(action kubetesting.Action) (bool, runtime.Object, error) {
		patch := action.(kubetesting.PatchAction)
		patchedApps = append(patchedApps, patch.GetName())
		return true, nil, nil
	}

	h := NewMockHandler(
		&reactorDef{"patch", "applications", reaction},
		[]string{},
		&v1alpha1.Application{
			Name:      "oci-app",
			Namespace: "argocd",
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL:        "oci://ghcr.io/user/repo",
						TargetRevision: "1.0.0",
					},
				},
			},
		},
	)

	event := &RegistryEvent{
		RegistryURL: "ghcr.io",
		Repository:  "user/repo",
		Tag:         "1.0.0",
	}

	h.HandleRegistryEvent(event)

	assert.Contains(t, patchedApps, "oci-app")
	assert.Contains(t, hook.LastEntry().Message, "Requested app 'oci-app' refresh")
}

func TestHandleRegistryEvent_RefreshMatchingHelmOCIChart(t *testing.T) {
	tests := []struct {
		name    string
		repoURL string
		chart   string
	}{
		{"unprefixed repoURL plus chart", "ghcr.io/user", "repo"},
		{"oci:// repoURL plus chart", "oci://ghcr.io/user", "repo"},
		{"trailing slash repoURL plus chart", "oci://ghcr.io/user/", "repo"},
		{"repoURL already ends in chart", "oci://ghcr.io/user/repo", "repo"},
		{"chart name differs in case", "ghcr.io/user", "Repo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patchedApps := []string{}
			reaction := func(action kubetesting.Action) (bool, runtime.Object, error) {
				patch := action.(kubetesting.PatchAction)
				patchedApps = append(patchedApps, patch.GetName())
				return true, nil, nil
			}

			h := NewMockHandler(
				&reactorDef{"patch", "applications", reaction},
				[]string{},
				&v1alpha1.Application{
					Name:      "oci-app",
					Namespace: "argocd",
					Spec: v1alpha1.ApplicationSpec{
						Sources: v1alpha1.ApplicationSources{
							{
								RepoURL:        tt.repoURL,
								Chart:          tt.chart,
								TargetRevision: "1.0.0",
							},
						},
					},
				},
			)

			event := &RegistryEvent{
				RegistryURL: "ghcr.io",
				Repository:  "user/repo",
				Tag:         "1.0.0",
			}

			h.HandleRegistryEvent(event)

			assert.Contains(t, patchedApps, "oci-app")
		})
	}
}

func TestHandleRegistryEvent_RepoMismatch(t *testing.T) {
	logrus.SetLevel(logrus.DebugLevel)
	hook := test.NewGlobal()

	h := NewMockHandler(nil, []string{},
		&v1alpha1.Application{
			Name:      "oci-app",
			Namespace: "argocd",
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL:        "oci://ghcr.io/other/repo",
						TargetRevision: "1.0.0",
					},
				},
			},
		},
	)

	event := &RegistryEvent{
		RegistryURL: "ghcr.io",
		Repository:  "user/repo",
		Tag:         "1.0.0",
	}

	h.HandleRegistryEvent(event)
	assert.Contains(t, hook.LastEntry().Message, "Skipping app: OCI repository URLs do not match")
}

func TestHandleRegistryEvent_RevisionMismatch(t *testing.T) {
	logrus.SetLevel(logrus.DebugLevel)
	hook := test.NewGlobal()

	h := NewMockHandler(
		nil,
		[]string{},
		&v1alpha1.Application{
			Name:      "oci-app",
			Namespace: "argocd",
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL:        "oci://ghcr.io/user/repo",
						TargetRevision: "2.0.0",
					},
				},
			},
		},
	)

	event := &RegistryEvent{
		RegistryURL: "ghcr.io",
		Repository:  "user/repo",
		Tag:         "1.0.0",
	}

	h.HandleRegistryEvent(event)
	assert.Contains(t, hook.LastEntry().Message, "Skipping app: revision does not match targetRevision")
}

func TestHandleRegistryEvent_NamespaceFiltering(t *testing.T) {
	t.Parallel()
	patched := []string{}

	reaction := func(action kubetesting.Action) (bool, runtime.Object, error) {
		patch := action.(kubetesting.PatchAction)
		patched = append(patched, patch.GetNamespace())
		return true, nil, nil
	}

	h := NewMockHandler(
		&reactorDef{"patch", "applications", reaction},
		[]string{"team-*"},
		&v1alpha1.Application{
			Name:      "app1",
			Namespace: "team-a",
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{RepoURL: "oci://ghcr.io/user/repo", TargetRevision: "1.0.0"},
				},
			},
		},
		&v1alpha1.Application{
			Name:      "app2",
			Namespace: "kube-system",
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{RepoURL: "oci://ghcr.io/user/repo", TargetRevision: "1.0.0"},
				},
			},
		},
	)

	event := &RegistryEvent{
		RegistryURL: "ghcr.io",
		Repository:  "user/repo",
		Tag:         "1.0.0",
	}

	h.HandleRegistryEvent(event)

	assert.Contains(t, patched, "team-a")
	assert.NotContains(t, patched, "kube-system")
}

func TestHandleRegistryEvent_HelmOCI(t *testing.T) {
	prev := logrus.GetLevel()
	logrus.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() { logrus.SetLevel(prev) })

	tests := []struct {
		name        string
		repoURL     string
		chart       string
		wantRefresh bool
		wantLog     string
	}{
		{
			name:        "chart name matches event repository",
			repoURL:     "ghcr.io/myorg/charts",
			chart:       "mychart",
			wantRefresh: true,
			wantLog:     "Requested app 'helm-oci-app' refresh",
		},
		{
			name:        "chart name does not match event repository",
			repoURL:     "ghcr.io/myorg/charts",
			chart:       "other-chart",
			wantRefresh: false,
			wantLog:     "Skipping app: OCI repository URLs do not match",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook := test.NewGlobal()
			patchedApps := []string{}
			reaction := func(action kubetesting.Action) (bool, runtime.Object, error) {
				patch := action.(kubetesting.PatchAction)
				patchedApps = append(patchedApps, patch.GetName())
				return true, nil, nil
			}

			h := NewMockHandler(
				&reactorDef{"patch", "applications", reaction},
				[]string{},
				&v1alpha1.Application{
					Name:      "helm-oci-app",
					Namespace: "argocd",
					Spec: v1alpha1.ApplicationSpec{
						Sources: v1alpha1.ApplicationSources{
							{
								RepoURL:        tt.repoURL,
								Chart:          tt.chart,
								TargetRevision: "1.2.3",
							},
						},
					},
				},
			)

			event := &RegistryEvent{
				RegistryURL: "ghcr.io",
				Repository:  "myorg/charts/mychart",
				Tag:         "1.2.3",
			}

			h.HandleRegistryEvent(event)

			if tt.wantRefresh {
				assert.Contains(t, patchedApps, "helm-oci-app")
			} else {
				assert.NotContains(t, patchedApps, "helm-oci-app")
			}
			assert.Contains(t, hook.LastEntry().Message, tt.wantLog)
		})
	}
}

func TestHandleRegistryEvent_PlainOCI(t *testing.T) {
	prev := logrus.GetLevel()
	logrus.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() { logrus.SetLevel(prev) })

	hook := test.NewGlobal()
	patchedApps := []string{}
	reaction := func(action kubetesting.Action) (bool, runtime.Object, error) {
		patch := action.(kubetesting.PatchAction)
		patchedApps = append(patchedApps, patch.GetName())
		return true, nil, nil
	}

	h := NewMockHandler(
		&reactorDef{"patch", "applications", reaction},
		[]string{},
		&v1alpha1.Application{
			Name:      "plain-oci-app",
			Namespace: "argocd",
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL:        "oci://ghcr.io/myorg/charts/mychart",
						TargetRevision: "1.2.3",
					},
				},
			},
		},
	)

	event := &RegistryEvent{
		RegistryURL: "ghcr.io",
		Repository:  "myorg/charts/mychart",
		Tag:         "1.2.3",
	}

	h.HandleRegistryEvent(event)

	assert.Contains(t, patchedApps, "plain-oci-app")
	assert.Contains(t, hook.LastEntry().Message, "Requested app 'plain-oci-app' refresh")
}

func TestCompareRevisions(t *testing.T) {
	tests := []struct {
		name     string
		revision string
		target   string
		expected bool
	}{
		{"exact tag", "1.2.3", "1.2.3", true},
		{"exact tag with underscore", "1.2.3_build.1", "1.2.3_build.1", true},
		{"semver constraint", "1.2.4", ">=1.2.3", true},
		{"semver constraint not satisfied", "1.2.2", ">=1.2.3", false},
		{"underscore tag against constraint", "1.2.3_build.1", ">=1.2.3", false},
		{"non-semver tag against constraint", "latest", ">=1.2.3", false},
		{"non-semver tag against other tag", "latest", "stable", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, CompareRevisions(tt.revision, tt.target))
		})
	}
}

func TestCompareOCITag(t *testing.T) {
	tests := []struct {
		name     string
		tag      string
		target   string
		expected bool
	}{
		{"exact tag with underscore", "1.2.3_build.1", "1.2.3_build.1", true},
		{"semver constraint", "1.2.4", ">=1.2.3", true},
		{"helm build metadata stored with underscore", "1.2.3_build.1", ">=1.2.3", true},
		{"helm build metadata with underscore, constraint not satisfied", "1.2.3_build.1", ">=1.2.4", false},
		{"non-semver tag against constraint", "latest_build", ">=1.2.3", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, compareOCITag(tt.tag, tt.target))
		})
	}
}
