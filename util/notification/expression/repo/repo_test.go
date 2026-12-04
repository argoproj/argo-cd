package repo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"text/template"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	notifmocks "github.com/argoproj/argo-cd/v3/util/notification/argocd/mocks"
)

const (
	firstRepoURL  = "oci://registry.example.com/org/first"
	secondRepoURL = "oci://registry.example.com/org/second"
	testRevision  = "sha256:abc"
)

func newApp(repoURLs ...string) *v1alpha1.Application {
	sources := make(v1alpha1.ApplicationSources, len(repoURLs))
	for i, u := range repoURLs {
		sources[i] = v1alpha1.ApplicationSource{RepoURL: u}
	}
	return &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{Project: "my-project", Sources: sources},
	}
}

func renderTemplate(t *testing.T, tmpl string, svc *notifmocks.Service, app *v1alpha1.Application) (string, error) {
	t.Helper()
	data, err := json.Marshal(app)
	require.NoError(t, err)
	obj := &unstructured.Unstructured{}
	require.NoError(t, json.Unmarshal(data, &obj.Object))

	parsed, err := template.New("test").Parse(tmpl)
	require.NoError(t, err)
	var out strings.Builder
	err = parsed.Execute(&out, map[string]any{"repo": NewExprs(svc, obj)})
	return out.String(), err
}

func TestGetOCIMetadataTemplateHelper(t *testing.T) {
	t.Parallel()
	meta := &v1alpha1.OCIMetadata{Version: "2.0.0"}
	app := newApp(firstRepoURL, secondRepoURL)

	t.Run("omitted sourceIndex selects the first source", func(t *testing.T) {
		t.Parallel()
		svc := &notifmocks.Service{}
		svc.On("GetOCIMetadata", context.Background(), firstRepoURL, testRevision, "my-project").Return(meta, nil)

		out, err := renderTemplate(t, `{{ (call .repo.GetOCIMetadata "`+testRevision+`").Version }}`, svc, app)
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", out)
		svc.AssertExpectations(t)
	})

	t.Run("omitted sourceIndex selects singular spec.source", func(t *testing.T) {
		t.Parallel()
		singleSourceApp := &v1alpha1.Application{
			Spec: v1alpha1.ApplicationSpec{Project: "my-project", Source: &v1alpha1.ApplicationSource{RepoURL: firstRepoURL}},
		}
		svc := &notifmocks.Service{}
		svc.On("GetOCIMetadata", context.Background(), firstRepoURL, testRevision, "my-project").Return(meta, nil)

		out, err := renderTemplate(t, `{{ (call .repo.GetOCIMetadata "`+testRevision+`").Version }}`, svc, singleSourceApp)
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", out)
		svc.AssertExpectations(t)
	})

	t.Run("explicit sourceIndex selects matching source", func(t *testing.T) {
		t.Parallel()
		svc := &notifmocks.Service{}
		svc.On("GetOCIMetadata", context.Background(), secondRepoURL, testRevision, "my-project").Return(meta, nil)

		out, err := renderTemplate(t, `{{ (call .repo.GetOCIMetadata "`+testRevision+`" 1).Version }}`, svc, app)
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", out)
		svc.AssertExpectations(t)
	})

	t.Run("invalid arguments fail rendering without calling service", func(t *testing.T) {
		t.Parallel()
		tests := map[string]struct {
			tmpl    string
			app     *v1alpha1.Application
			wantErr string
		}{
			"empty revision": {
				`{{ call .repo.GetOCIMetadata "" }}`, app, "revision must not be empty",
			},
			"more than one sourceIndex": {
				`{{ call .repo.GetOCIMetadata "` + testRevision + `" 0 1 }}`, app, "accepts at most one optional sourceIndex argument, got 2",
			},
			"negative sourceIndex": {
				`{{ call .repo.GetOCIMetadata "` + testRevision + `" -1 }}`, app, "sourceIndex -1 is out of range (application has 2 source(s))",
			},
			"out-of-range sourceIndex": {
				`{{ call .repo.GetOCIMetadata "` + testRevision + `" 2 }}`, app, "sourceIndex 2 is out of range (application has 2 source(s))",
			},
			"application without sources": {
				`{{ call .repo.GetOCIMetadata "` + testRevision + `" }}`, newApp(), "application has no sources",
			},
		}
		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				svc := &notifmocks.Service{}
				_, err := renderTemplate(t, tc.tmpl, svc, tc.app)
				require.ErrorContains(t, err, tc.wantErr)
				svc.AssertNumberOfCalls(t, "GetOCIMetadata", 0)
			})
		}
	})

	t.Run("service error fails rendering", func(t *testing.T) {
		t.Parallel()
		svc := &notifmocks.Service{}
		svc.On("GetOCIMetadata", context.Background(), firstRepoURL, testRevision, "my-project").Return(nil, errors.New("rpc error"))

		_, err := renderTemplate(t, `{{ call .repo.GetOCIMetadata "`+testRevision+`" }}`, svc, app)
		require.ErrorContains(t, err, "rpc error")
		svc.AssertExpectations(t)
	})
}
