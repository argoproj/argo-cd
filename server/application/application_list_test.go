package application

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/server/broadcast"
	applog "github.com/argoproj/argo-cd/v3/util/app/log"
)

func namedApp(name string, opts ...func(app *v1alpha1.Application)) *v1alpha1.Application {
	return newTestApp(append([]func(app *v1alpha1.Application){func(app *v1alpha1.Application) { app.Name = name }}, opts...)...)
}

func withStatus(sync v1alpha1.SyncStatusCode, healthStatus health.HealthStatusCode) func(app *v1alpha1.Application) {
	return func(app *v1alpha1.Application) {
		app.Status.Sync.Status = sync
		app.Status.Health.Status = healthStatus
	}
}

func appNames(list *v1alpha1.ApplicationList) []string {
	result := []string{}
	for i := range list.Items {
		result = append(result, list.Items[i].Name)
	}
	return result
}

func listApps(t *testing.T, appServer *Server, q *application.ApplicationQuery) *v1alpha1.ApplicationList {
	t.Helper()
	res, err := appServer.List(t.Context(), q)
	require.NoError(t, err)
	return res
}

func TestListAppsPaging(t *testing.T) {
	appServer := newTestAppServer(t, namedApp("c"), namedApp("a"), namedApp("b"))
	page := func(t *testing.T, offset, limit int64) *v1alpha1.ApplicationList {
		t.Helper()
		return listApps(t, appServer, &application.ApplicationQuery{Offset: &offset, Limit: &limit})
	}

	t.Run("returns every application without a limit", func(t *testing.T) {
		assert.Equal(t, []string{"a", "b", "c"}, appNames(listApps(t, appServer, &application.ApplicationQuery{})))
	})

	t.Run("returns the requested window of the name-ordered list", func(t *testing.T) {
		res := page(t, 1, 1)
		assert.Equal(t, []string{"b"}, appNames(res))
		assert.Equal(t, int64(3), res.Stats.Total)
	})

	t.Run("returns the last partial page", func(t *testing.T) {
		assert.Equal(t, []string{"c"}, appNames(page(t, 2, 2)))
	})

	t.Run("returns only the stats with a zero limit", func(t *testing.T) {
		res := page(t, 0, 0)
		assert.Empty(t, res.Items)
		assert.Equal(t, int64(3), res.Stats.Total)
	})

	// A stale bookmark, a narrowed filter or a larger page size can ask for a page past the end. The UI's
	// paginator then shows the last page, so answer with that page's rows rather than none.
	t.Run("returns the last page past the end", func(t *testing.T) {
		for _, offset := range []int64{3, 10} {
			res := page(t, offset, 2)
			assert.Equal(t, []string{"c"}, appNames(res), "offset %d", offset)
			assert.Equal(t, int64(3), res.Stats.Total, "offset %d", offset)
		}
		assert.Equal(t, []string{"a", "b", "c"}, appNames(page(t, 5, 10)))
	})

	t.Run("returns no items past the end without a limit", func(t *testing.T) {
		offset := int64(10)
		assert.Empty(t, listApps(t, appServer, &application.ApplicationQuery{Offset: &offset}).Items)
	})

	t.Run("treats a negative offset as the start", func(t *testing.T) {
		assert.Equal(t, []string{"a", "b"}, appNames(page(t, -1, 2)))
	})
}

func TestListAppsSort(t *testing.T) {
	created := func(hoursAgo int) func(app *v1alpha1.Application) {
		return func(app *v1alpha1.Application) {
			app.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Duration(hoursAgo) * time.Hour).Truncate(time.Second))
		}
	}
	synced := func(hoursAgo int) func(app *v1alpha1.Application) {
		return func(app *v1alpha1.Application) {
			finishedAt := metav1.NewTime(time.Now().Add(-time.Duration(hoursAgo) * time.Hour))
			app.Status.OperationState = &v1alpha1.OperationState{FinishedAt: &finishedAt}
		}
	}
	otherNs := func(app *v1alpha1.Application) { app.Namespace = "other" }
	appServer := newTestAppServer(t,
		namedApp("b", created(3), synced(1)),
		namedApp("a", created(1)),
		namedApp("c", created(2), synced(2)),
		namedApp("a", otherNs, created(1)),
	)
	appServer.enabledNamespaces = []string{"other"}
	sorted := func(t *testing.T, sortBy string) []string {
		t.Helper()
		res := listApps(t, appServer, &application.ApplicationQuery{SortBy: &sortBy})
		result := []string{}
		for i := range res.Items {
			result = append(result, res.Items[i].Namespace+"/"+res.Items[i].Name)
		}
		return result
	}

	assert.Equal(t, []string{"default/a", "other/a", "default/b", "default/c"}, sorted(t, "name"))
	assert.Equal(t, []string{"default/a", "other/a", "default/c", "default/b"}, sorted(t, "createdAt"))
	assert.Equal(t, []string{"default/b", "default/c", "default/a", "other/a"}, sorted(t, "synchronized"))

	_, err := appServer.List(t.Context(), &application.ApplicationQuery{SortBy: new("health")})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestListAppsFilters(t *testing.T) {
	deleting := metav1.Now()
	apps := []runtime.Object{
		namedApp("guestbook", withStatus(v1alpha1.SyncStatusCodeSynced, health.HealthStatusHealthy), func(app *v1alpha1.Application) {
			app.Labels = map[string]string{"team": "a"}
			app.Spec.SyncPolicy = &v1alpha1.SyncPolicy{Automated: &v1alpha1.SyncPolicyAutomated{}}
		}),
		namedApp("guestbook-prod", withStatus(v1alpha1.SyncStatusCodeOutOfSync, health.HealthStatusHealthy), func(app *v1alpha1.Application) {
			app.Annotations = map[string]string{"owner": "x"}
			app.Spec.Destination = v1alpha1.ApplicationDestination{Name: "prod-east", Namespace: "prod"}
			app.Spec.Source.TargetRevision = "release-1.0"
			// Turned off automated sync counts as disabled.
			app.Spec.SyncPolicy = &v1alpha1.SyncPolicy{Automated: &v1alpha1.SyncPolicyAutomated{Enabled: new(false)}}
		}),
		namedApp("helm-app", withStatus(v1alpha1.SyncStatusCodeSynced, health.HealthStatusDegraded), func(app *v1alpha1.Application) {
			app.Spec.Source.RepoURL = "https://charts.example.com"
			app.Spec.Source.Chart = "app"
			app.Status.OperationState = &v1alpha1.OperationState{Phase: synccommon.OperationTerminating, Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}}
		}),
		namedApp("deleted-app", withStatus(v1alpha1.SyncStatusCodeSynced, health.HealthStatusHealthy), func(app *v1alpha1.Application) {
			app.DeletionTimestamp = &deleting
			app.Finalizers = []string{"resources-finalizer.argocd.argoproj.io"}
		}),
		namedApp("hydrated-app", withStatus(v1alpha1.SyncStatusCodeSynced, health.HealthStatusHealthy), func(app *v1alpha1.Application) {
			app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{}
			app.Status.SourceHydrator.CurrentOperation = &v1alpha1.HydrateOperation{Phase: v1alpha1.HydrateOperationPhaseFailed}
		}),
	}
	appServer := newTestAppServer(t, apps...)

	tests := []struct {
		name     string
		query    *application.ApplicationQuery
		expected []string
	}{
		{"search matches the name", &application.ApplicationQuery{Search: new("prod")}, []string{"guestbook-prod"}},
		{"search matches the namespace", &application.ApplicationQuery{Search: new("default")}, []string{"deleted-app", "guestbook", "guestbook-prod", "helm-app", "hydrated-app"}},
		{"regex search", &application.ApplicationQuery{Search: new("^guest.*k$"), SearchRegex: new(true)}, []string{"guestbook"}},
		{"invalid regex matches nothing", &application.ApplicationQuery{Search: new("[guest"), SearchRegex: new(true)}, []string{}},
		{"sync statuses", &application.ApplicationQuery{SyncStatuses: []string{"OutOfSync"}}, []string{"guestbook-prod"}},
		{"health statuses", &application.ApplicationQuery{HealthStatuses: []string{"Degraded"}}, []string{"helm-app"}},
		{"auto sync enabled", &application.ApplicationQuery{AutoSyncEnabled: new(true)}, []string{"guestbook"}},
		{"auto sync disabled", &application.ApplicationQuery{AutoSyncEnabled: new(false)}, []string{"deleted-app", "guestbook-prod", "helm-app", "hydrated-app"}},
		{"label selector", &application.ApplicationQuery{Selector: new("team=a")}, []string{"guestbook"}},
		{"annotations selector", &application.ApplicationQuery{AnnotationsSelector: new("owner")}, []string{"guestbook-prod"}},
		{"namespace pattern", &application.ApplicationQuery{Namespaces: []string{"pro*"}}, []string{"guestbook-prod"}},
		{"cluster name pattern", &application.ApplicationQuery{Clusters: []string{"prod-*"}}, []string{"guestbook-prod"}},
		{"cluster server", &application.ApplicationQuery{Clusters: []string{"https://cluster-api.example.com"}}, []string{"deleted-app", "guestbook", "helm-app", "hydrated-app"}},
		{"cluster as offered by the UI", &application.ApplicationQuery{Clusters: []string{"prod-east (https://prod.example.com)"}}, []string{"guestbook-prod"}},
		{"repo pattern", &application.ApplicationQuery{Repos: []string{"https://charts.*"}}, []string{"helm-app"}},
		{"revision pattern", &application.ApplicationQuery{Revisions: []string{"release-*"}}, []string{"guestbook-prod"}},
		{"syncing covers deleting and terminating", &application.ApplicationQuery{OperationPhases: []string{"Syncing"}}, []string{"deleted-app", "helm-app"}},
		{"hydration statuses", &application.ApplicationQuery{HydrationStatuses: []string{"Failed"}}, []string{"hydrated-app"}},
		{"name bounds", &application.ApplicationQuery{MinName: new("guestbook"), MaxName: new("helm-app")}, []string{"guestbook", "guestbook-prod", "helm-app"}},
		{"filters combine", &application.ApplicationQuery{Search: new("guestbook"), HealthStatuses: []string{"Healthy"}, SyncStatuses: []string{"Synced"}}, []string{"guestbook"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, appNames(listApps(t, appServer, tt.query)))
		})
	}

	t.Run("invalid selector is an invalid argument", func(t *testing.T) {
		_, err := appServer.List(t.Context(), &application.ApplicationQuery{Selector: new("team in (a")})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

func TestListAppsStats(t *testing.T) {
	appServer := newTestAppServer(t,
		namedApp("a", withStatus(v1alpha1.SyncStatusCodeSynced, health.HealthStatusHealthy), func(app *v1alpha1.Application) {
			app.Labels = map[string]string{"team": "x"}
		}),
		namedApp("b", withStatus(v1alpha1.SyncStatusCodeOutOfSync, health.HealthStatusHealthy), func(app *v1alpha1.Application) {
			app.Labels = map[string]string{"team": "y"}
			app.Spec.Destination.Namespace = "other"
		}),
		namedApp("c", withStatus(v1alpha1.SyncStatusCodeOutOfSync, health.HealthStatusDegraded), func(app *v1alpha1.Application) {
			app.Spec.Source.TargetRevision = "main"
		}),
		namedApp("d", withStatus(v1alpha1.SyncStatusCodeSynced, health.HealthStatusDegraded)),
	)

	res := listApps(t, appServer, &application.ApplicationQuery{SyncStatuses: []string{"OutOfSync"}, Limit: new(int64(1))})
	stats := res.Stats
	assert.Len(t, res.Items, 1)

	// Counts over the matching applications, before the limit.
	assert.Equal(t, int64(2), stats.Total)
	assert.Equal(t, map[string]int64{"OutOfSync": 2}, stats.TotalBySyncStatus)
	assert.Equal(t, map[string]int64{"Healthy": 1, "Degraded": 1}, stats.TotalByHealthStatus)
	assert.Equal(t, map[string]int64{"None": 2}, stats.TotalByHydrationStatus)
	assert.ElementsMatch(t, []string{"other", "fake-dest-ns"}, stats.Namespaces)

	// The sync counts ignore the sync filter; the other counts honour it.
	assert.Equal(t, map[string]int64{"Synced": 2, "OutOfSync": 2}, stats.Facets.TotalBySyncStatus)
	assert.Equal(t, map[string]int64{"Healthy": 1, "Degraded": 1}, stats.Facets.TotalByHealthStatus)
	assert.Equal(t, map[string]int64{"Disabled": 2}, stats.Facets.TotalByAutoSyncStatus)
	// The options come from every application.
	assert.Equal(t, []v1alpha1.ApplicationLabelStats{{Key: "team", Values: []string{"x", "y"}}}, stats.Facets.Labels)
	assert.Equal(t, []string{"HEAD", "main"}, stats.Facets.Revisions)
	assert.Equal(t, []string{"fake-dest-ns", "other"}, stats.Facets.Namespaces)

	t.Run("an application failing two filters counts nowhere", func(t *testing.T) {
		stats := listApps(t, appServer, &application.ApplicationQuery{SyncStatuses: []string{"Synced"}, HealthStatuses: []string{"Healthy"}}).Stats
		// c fails both filters, b fails only sync and d only health.
		assert.Equal(t, map[string]int64{"Synced": 1, "OutOfSync": 1}, stats.Facets.TotalBySyncStatus)
		assert.Equal(t, map[string]int64{"Healthy": 1, "Degraded": 1}, stats.Facets.TotalByHealthStatus)
	})

	t.Run("search narrows the rows but not the facets", func(t *testing.T) {
		stats := listApps(t, appServer, &application.ApplicationQuery{Search: new("c")}).Stats
		assert.Equal(t, int64(1), stats.Total)
		assert.Equal(t, map[string]int64{"Synced": 2, "OutOfSync": 2}, stats.Facets.TotalBySyncStatus)
	})
}

func TestWatchSendsDeletedWhenAppStopsMatching(t *testing.T) {
	testApp := newTestApp(withStatus(v1alpha1.SyncStatusCodeSynced, health.HealthStatusHealthy))
	appServer := newTestAppServer(t, testApp)
	// The test server's broadcaster ignores updates.
	appServer.appBroadcaster = broadcast.NewHandler[v1alpha1.Application, v1alpha1.ApplicationWatchEvent](
		func(app *v1alpha1.Application, eventType watch.EventType) *v1alpha1.ApplicationWatchEvent {
			return &v1alpha1.ApplicationWatchEvent{Application: *app, Type: eventType}
		},
		applog.GetAppLogFields,
	)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ws := &syncedWatchServer{ctx: ctx, sent: make(chan *v1alpha1.ApplicationWatchEvent, 10)}
	done := make(chan error)
	go func() {
		done <- appServer.Watch(&application.ApplicationQuery{HealthStatuses: []string{"Healthy"}}, ws)
	}()

	added := <-ws.sent
	assert.Equal(t, watch.Added, added.Type)

	// The watch subscribes to the broadcaster after sending the initial events, so retry until it receives one.
	degraded := testApp.DeepCopy()
	degraded.Status.Health.Status = health.HealthStatusDegraded
	var event *v1alpha1.ApplicationWatchEvent
	require.Eventually(t, func() bool {
		appServer.appBroadcaster.OnUpdate(testApp, degraded)
		select {
		case event = <-ws.sent:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, watch.Deleted, event.Type)
	assert.Equal(t, testApp.Name, event.Application.Name)

	// No longer held by the caller, so further changes outside the filter are not sent.
	appServer.appBroadcaster.OnUpdate(degraded, degraded)
	select {
	case event := <-ws.sent:
		t.Fatalf("unexpected event %s", event.Type)
	case <-time.After(200 * time.Millisecond):
	}

	cancel()
	require.NoError(t, <-done)
}

type syncedWatchServer struct {
	mockApplicationWatchServer
	sent chan *v1alpha1.ApplicationWatchEvent
}

func (s *syncedWatchServer) Send(event *v1alpha1.ApplicationWatchEvent) error {
	s.sent <- event
	return nil
}
