package application

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	servercache "github.com/argoproj/argo-cd/v3/server/cache"
	"github.com/argoproj/argo-cd/v3/util/cache"
	"github.com/argoproj/argo-cd/v3/util/cache/appstate"
	grpcutil "github.com/argoproj/argo-cd/v3/util/grpc"
)

func TestGetApplicationDiff(t *testing.T) {
	app := newTestApp()
	s := newTestAppServer(t, app)
	states := appstate.NewCache(cache.NewCache(cache.NewInMemoryCache(time.Hour)), time.Hour)
	s.cache = servercache.NewCache(states, time.Hour, time.Hour)
	ctx := t.Context()
	_, err := s.GetApplicationDiff(ctx, &application.ApplicationDiffQuery{})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	deployment := &v1alpha1.ResourceDiff{
		Group: "apps", Kind: "Deployment", Name: "api", Namespace: "prod",
		NormalizedLiveState: `{"apiVersion":"apps/v1","kind":"Deployment","spec":{"replicas":2}}`,
		PredictedLiveState:  `{"apiVersion":"apps/v1","kind":"Deployment","spec":{"replicas":3}}`,
	}
	items := []*v1alpha1.ResourceDiff{
		deployment,
		{Kind: "Service", Name: "old", NormalizedLiveState: `{"kind":"Service"}`, PredictedLiveState: "null"},
		{Kind: "Job", Name: "hook", Hook: true, PredictedLiveState: `{"kind":"Job"}`},
		{Kind: "ConfigMap", Name: "same", NormalizedLiveState: `{"kind":"ConfigMap"}`, PredictedLiveState: `{"kind":"ConfigMap"}`},
	}
	require.NoError(t, states.SetAppManagedResources(app.Name, items))
	q := &application.ApplicationDiffQuery{ApplicationName: &app.Name}
	res, err := s.GetApplicationDiff(ctx, q)
	require.NoError(t, err)
	require.Len(t, res.Items, 2)
	changes := map[string]string{}
	for _, item := range res.Items {
		changes[item.GetName()] = item.GetChangeType()
	}
	assert.Equal(t, map[string]string{"api": "modified", "old": "live-only"}, changes)

	mux := runtime.NewServeMux(runtime.WithMarshalerOption(runtime.MIMEWildcard, new(grpcutil.JSONMarshaler)))
	require.NoError(t, application.RegisterApplicationServiceHandlerServer(ctx, mux, s))
	get := func(params string) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/applications/"+app.Name+"/diff?"+params, http.NoBody))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return w.Body.String()
	}
	assert.JSONEq(t, `{"items":[]}`, get("name=absent"))
	body := get("group=apps&kind=Deployment&namespace=prod&name=api&full=true")
	assert.Contains(t, body, "@@ -1,4 +1,4 @@")
	assert.Contains(t, body, `"changeType":"modified"`)
	assert.NotContains(t, body, "Service")

	require.NoError(t, states.SetAppManagedResources(app.Name, []*v1alpha1.ResourceDiff{
		deployment, {Kind: "Secret", Name: "broken", PredictedLiveState: `{"data":"private"`},
	}))
	res, err = s.GetApplicationDiff(ctx, q)
	require.Nil(t, res)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.NotContains(t, err.Error(), "private")
}

func TestGetApplicationDiffCacheMissWithComparisonError(t *testing.T) {
	app := newTestApp(func(app *v1alpha1.Application) {
		app.Status.Conditions = []v1alpha1.ApplicationCondition{{Type: v1alpha1.ApplicationConditionComparisonError, Message: "private comparison details"}}
	})
	s := newTestAppServer(t, app)
	s.cache = servercache.NewCache(appstate.NewCache(cache.NewCache(cache.NewInMemoryCache(time.Hour)), time.Hour), time.Hour, time.Hour)
	res, err := s.GetApplicationDiff(t.Context(), &application.ApplicationDiffQuery{ApplicationName: &app.Name})
	require.Nil(t, res)
	require.Equal(t, codes.Internal, status.Code(err))
	assert.NotContains(t, err.Error(), "private")
}
