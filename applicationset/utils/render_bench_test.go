package utils

import (
	"testing"

	"github.com/stretchr/testify/require"

	argoappsv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// BenchmarkRenderTemplateParams renders one Application from a typical Go-templated ApplicationSet
// template, in which most string fields are literals.
func BenchmarkRenderTemplateParams(b *testing.B) {
	application := &argoappsv1.Application{
		Name:      "{{.name}}-{{.svc}}",
		Namespace: "argocd",
		Labels:    map[string]string{"team": "team-07", "cluster": "{{.name}}"},
		Spec: argoappsv1.ApplicationSpec{
			Project: "team-07",
			Source: &argoappsv1.ApplicationSource{
				RepoURL:        "https://git.example.com/org/team-07.git",
				TargetRevision: "HEAD",
				Path:           `services/{{.svc}}{{if eq .kind "kustomize"}}/overlays/{{.name}}{{end}}`,
			},
			Destination: argoappsv1.ApplicationDestination{Name: "{{.name}}", Namespace: "team-07"},
			SyncPolicy: &argoappsv1.SyncPolicy{
				Automated:   &argoappsv1.SyncPolicyAutomated{},
				SyncOptions: argoappsv1.SyncOptions{"ServerSideApply=false", "CreateNamespace=false"},
			},
		},
	}
	params := map[string]any{"name": "cluster-3", "svc": "team-07-svc-2", "kind": "kustomize", "server": "https://10.0.0.3:6443"}
	render := Render{}
	b.ReportAllocs()
	for b.Loop() {
		app, err := render.RenderTemplateParams(application, nil, params, true, []string{"missingkey=error"})
		require.NoError(b, err)
		require.Equal(b, "services/team-07-svc-2/overlays/cluster-3", app.Spec.Source.Path)
	}
}
