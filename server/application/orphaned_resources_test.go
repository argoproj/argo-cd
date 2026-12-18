package application

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gwruntime "github.com/grpc-ecosystem/grpc-gateway/runtime"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	servercache "github.com/argoproj/argo-cd/v3/server/cache"
	"github.com/argoproj/argo-cd/v3/util/cache"
	"github.com/argoproj/argo-cd/v3/util/cache/appstate"
	"github.com/argoproj/argo-cd/v3/util/grpc"
	"github.com/argoproj/argo-cd/v3/util/rbac"
)

func TestListOrphanedResources(t *testing.T) {
	project := &v1alpha1.AppProject{
		Name: "monitored", Namespace: testNamespace,
		Spec: v1alpha1.AppProjectSpec{
			SourceNamespaces:  []string{"team"},
			OrphanedResources: &v1alpha1.OrphanedResourcesMonitorSettings{Warn: new(false)},
		},
	}
	objects := []runtime.Object{project}
	state := appstate.NewCache(cache.NewCache(cache.NewInMemoryCache(time.Hour)), time.Hour)
	for _, tc := range []struct{ namespace, name, project string }{
		{testNamespace, "demo", "monitored"},
		{"team", "demo", "monitored"},
		{"other", "demo", "monitored"},
		{testNamespace, "disabled", "default"},
		{testNamespace, "miss", "monitored"},
		{testNamespace, "denied", "monitored"},
	} {
		app := newTestApp()
		app.Name, app.Namespace, app.Spec.Project = tc.name, tc.namespace, tc.project
		objects = append(objects, app)
		if app.Name == "miss" {
			continue
		}
		require.NoError(t, state.SetAppResourcesTree(app.InstanceName(testNamespace), &v1alpha1.ApplicationTree{
			Nodes: []v1alpha1.ResourceNode{{Kind: "Service", Name: "managed"}},
			OrphanedNodes: []v1alpha1.ResourceNode{{
				Kind: "ConfigMap", Name: "orphan-" + app.Namespace, Namespace: "target",
				UID: "uid-" + app.Namespace, Health: &v1alpha1.HealthStatus{Status: "Healthy"},
				Images: []string{"not-needed"},
			}},
		}))
	}
	server := newTestAppServerWithEnforcerConfigure(t, func(enf *rbac.Enforcer) {
		require.NoError(t, enf.SetUserPolicy(`p, role:reader, applications, get, */*, allow
p, role:reader, applications, get, monitored/denied, deny`))
		enf.SetDefaultRole("role:reader")
	}, nil, objects...)
	server.enabledNamespaces = []string{"team", "other"}
	server.cache = servercache.NewCache(state, time.Hour, time.Hour)

	q := &application.ApplicationQuery{Fields: new("items.status.health")}
	response, err := server.ListOrphanedResources(t.Context(), q)
	require.NoError(t, err)
	require.Equal(t, "items.status.health", q.GetFields())
	require.Len(t, response.Items, 2)
	for _, ns := range []string{testNamespace, "team"} {
		tree := response.Items[ns+"/demo"]
		require.NotNil(t, tree)
		require.Empty(t, tree.Nodes)
		require.Equal(t, []v1alpha1.ResourceNode{{
			Kind: "ConfigMap", Name: "orphan-" + ns, Namespace: "target",
			UID: "uid-" + ns, Health: &v1alpha1.HealthStatus{Status: "Healthy"},
		}}, tree.OrphanedNodes)
	}

	response, err = server.ListOrphanedResources(t.Context(), &application.ApplicationQuery{Projects: []string{"default"}})
	require.NoError(t, err)
	require.Empty(t, response.Items)

	mux := gwruntime.NewServeMux(gwruntime.WithMarshalerOption(gwruntime.MIMEWildcard, new(grpc.JSONMarshaler)))
	require.NoError(t, application.RegisterApplicationServiceHandlerServer(t.Context(), mux, server))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/orphaned-resources?appNamespace=team&projects=monitored", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `{"items":{"team/demo":{"orphanedNodes":[{"kind":"ConfigMap","name":"orphan-team","namespace":"target","uid":"uid-team","health":{"status":"Healthy"}}]}}}`, rec.Body.String())
}
