package application

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	//nolint:staticcheck
	"github.com/golang/protobuf/proto"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/randfill"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// The field selections the UI sends, from ui/src/app/applications/components/applications-list
// and ui/src/app/resources/components/resources-list.
var (
	uiAppFields = []string{
		"metadata.name", "metadata.namespace", "metadata.annotations", "metadata.labels",
		"metadata.creationTimestamp", "metadata.deletionTimestamp", "spec.destination", "spec.project",
		"spec.source", "spec.sources", "spec.sourceHydrator", "spec.syncPolicy", "operation.sync",
		"status.sourceHydrator", "status.summary", "status.sync.status", "status.sync.revision",
		"status.health", "status.operationState.phase", "status.operationState.operation.sync",
		"status.operationState.startedAt", "status.operationState.finishedAt",
	}
	uiResourcesFields = []string{"metadata.name", "metadata.namespace", "spec.destination", "spec.project", "status.resources"}
)

func listFields(paths []string) string {
	fields := []string{"metadata.resourceVersion"}
	for _, p := range paths {
		fields = append(fields, "items."+p)
	}
	return strings.Join(fields, ",")
}

func watchFields(paths []string) string {
	fields := []string{"result.type"}
	for _, p := range paths {
		fields = append(fields, watchApplicationPrefix+p)
	}
	return strings.Join(fields, ",")
}

// randomApps returns applications with every field filled with random values, so that a field a
// projection fails to copy shows up as a difference in the encoded output.
func randomApps(t *testing.T, n int) []v1alpha1.Application {
	t.Helper()
	f := randfill.NewWithSeed(31415).NilChance(0.1).NumElements(1, 2).MaxDepth(8).Funcs(
		// Times must encode as RFC 3339, which only covers years 0 through 9999.
		func(tm *metav1.Time, c randfill.Continue) {
			*tm = metav1.NewTime(time.Unix(c.Int63n(4102444800), 0).UTC())
		},
		// Managed fields must hold valid JSON.
		func(f *metav1.FieldsV1, c randfill.Continue) {
			f.SetRawBytes(fmt.Appendf(nil, `{"f:%x":{}}`, c.Uint32()))
		},
		// Raw extensions must hold valid JSON.
		func(e *k8sruntime.RawExtension, c randfill.Continue) {
			e.Raw = fmt.Appendf(nil, `{"key":"%x"}`, c.Uint32())
		},
	)
	apps := make([]v1alpha1.Application, n)
	for i := range apps {
		f.Fill(&apps[i])
		apps[i].Name = fmt.Sprintf("app-%03d", i)
	}
	// A hand-written application covers the operation fields' nil and non-nil cases.
	startedAt := metav1.NewTime(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	apps = append(apps,
		v1alpha1.Application{Name: "bare"},
		v1alpha1.Application{
			Name:      "operation-state-without-sync",
			Operation: &v1alpha1.Operation{},
			Status: v1alpha1.ApplicationStatus{OperationState: &v1alpha1.OperationState{
				Phase: "Running", StartedAt: startedAt,
			}},
		},
	)
	return apps
}

// selections returns the field selections to check, as lists of application field paths: the
// UI's, each appFields entry alone, and descendant paths of entries.
func selections() map[string][]string {
	sel := map[string][]string{
		"ui applications list": uiAppFields,
		"ui resources list":    uiResourcesFields,
		"descendants":          {"spec.source.repoURL", "status.health.status", "metadata.labels.team"},
		"spec and children":    {"spec", "spec.project", "spec.destination"},
		"prefix siblings":      {"metadata.namespace", "spec.sources", "status.sync.status"},
	}
	for name := range appFields {
		sel["only "+name] = []string{name}
	}
	r := rand.New(rand.NewSource(31415))
	names := make([]string, 0, len(appFields))
	for name := range appFields {
		names = append(names, name)
	}
	slices.Sort(names)
	for i := range 20 {
		r.Shuffle(len(names), func(a, b int) { names[a], names[b] = names[b], names[a] })
		sel[fmt.Sprintf("random subset %d", i)] = slices.Clone(names[:1+r.Intn(len(names))])
	}
	return sel
}

func encodeList(t *testing.T, apps []v1alpha1.Application, fieldsQuery string) string {
	t.Helper()
	fields, exclude := parseFields(fieldsQuery)
	var buf bytes.Buffer
	require.NoError(t, streamApplicationListJSON(&buf, &v1alpha1.ApplicationList{ResourceVersion: "7", Items: apps}, fields, exclude))
	return buf.String()
}

func projectAll(p *Projection, apps []v1alpha1.Application) []v1alpha1.Application {
	projected := make([]v1alpha1.Application, len(apps))
	for i := range apps {
		projected[i] = p.Apply(&apps[i])
	}
	return projected
}

// The HTTP list response for projected applications is identical to the one for whole applications.
func TestListProjectionMatchesGatewayOutput(t *testing.T) {
	apps := randomApps(t, 20)
	queries := map[string]string{
		"exclude resources": "-items.status.resources",
		"exclude ui fields": "-" + listFields(uiAppFields),
		"unknown field":     "items.metadata.name,items.status.history",
	}
	for name, paths := range selections() {
		queries[name] = listFields(paths)
	}
	for name, query := range queries {
		t.Run(name, func(t *testing.T) {
			p := NewListProjection(query)
			require.Equal(t, strings.HasPrefix(query, "-"), p.whole, "only exclude selections keep whole applications")
			assert.Equal(t, encodeList(t, apps, query), encodeList(t, projectAll(p, apps), query))
		})
	}
}

// encodeWatch runs apps through the HTTP gateway's watch forwarder and returns what it writes.
func encodeWatch(t *testing.T, apps []v1alpha1.Application, fieldsQuery string) string {
	t.Helper()
	i := 0
	recv := func() (proto.Message, error) {
		if i == len(apps) {
			return nil, io.EOF
		}
		i++
		return &v1alpha1.ApplicationWatchEvent{Type: "ADDED", Application: apps[i-1]}, nil
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stream/applications?fields="+url.QueryEscape(fieldsQuery), http.NoBody)
	w := httptest.NewRecorder()
	ctx := runtime.NewServerMetadataContext(context.Background(), runtime.ServerMetadata{})
	forward_ApplicationService_Watch_0(ctx, runtime.NewServeMux(), &runtime.JSONPb{}, w, req, recv)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Len(t, apps, i, "the forwarder stopped reading events early")
	return w.Body.String()
}

// The HTTP watch stream for projected applications is identical to the one for whole applications.
func TestWatchProjectionMatchesGatewayOutput(t *testing.T) {
	apps := randomApps(t, 20)
	for name, paths := range selections() {
		t.Run(name, func(t *testing.T) {
			query := watchFields(paths)
			p := NewWatchProjection(query)
			require.False(t, p.whole)
			want := encodeWatch(t, withoutUnselectedSource(apps, paths), query)
			require.Contains(t, want, `"result"`)
			assert.Equal(t, want, encodeWatch(t, projectAll(p, apps), query))
		})
	}
}

// withoutUnselectedSource returns apps without spec.source when the selection doesn't include it.
// The gateway's watch filter keeps spec.source of a whole application when spec.sources or
// spec.sourceHydrator is selected, because it matches paths as string prefixes. The projection
// doesn't copy it, so the reference output must not hold it either.
func withoutUnselectedSource(apps []v1alpha1.Application, paths []string) []v1alpha1.Application {
	if slices.Contains(paths, "spec") || slices.Contains(paths, "spec.source") || slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(p, "spec.source.") }) {
		return apps
	}
	out := slices.Clone(apps)
	for i := range out {
		out[i].Spec.Source = nil
	}
	return out
}

// Selecting spec.sources doesn't also send an empty spec.source, which the gateway's filter keeps
// for a whole application.
func TestWatchProjectionLeavesOutPrefixSiblings(t *testing.T) {
	apps := []v1alpha1.Application{{
		Spec: v1alpha1.ApplicationSpec{
			Source:  &v1alpha1.ApplicationSource{RepoURL: "https://example.com/single"},
			Sources: v1alpha1.ApplicationSources{{RepoURL: "https://example.com/multi"}},
		},
	}}
	apps[0].Name = "app"
	query := watchFields([]string{"spec.sources"})
	require.Contains(t, encodeWatch(t, apps, query), `"source":{}`, "the gateway's filter no longer keeps spec.source")
	got := encodeWatch(t, projectAll(NewWatchProjection(query), apps), query)
	assert.Contains(t, got, "https://example.com/multi")
	assert.NotContains(t, got, `"source"`)
}

// The watch stream skips an event when the application's selected fields haven't changed since
// the last event for an application with the same name, so the projection keeps the name even
// when it isn't selected. Otherwise two applications would share the empty name and one's events
// would be dropped.
func TestWatchProjectionKeepsEventsOfApplicationsWithEqualFields(t *testing.T) {
	apps := []v1alpha1.Application{
		{Name: "a", Status: v1alpha1.ApplicationStatus{Health: v1alpha1.AppHealthStatus{Status: "Healthy"}}},
		{Name: "b", Status: v1alpha1.ApplicationStatus{Health: v1alpha1.AppHealthStatus{Status: "Healthy"}}},
	}
	query := watchFields([]string{"status.health"})
	want := encodeWatch(t, apps, query)
	require.Equal(t, 2, strings.Count(want, `"result"`))
	assert.Equal(t, want, encodeWatch(t, projectAll(NewWatchProjection(query), apps), query))
}

// A watch selection that reaches data no appFields entry covers gets whole applications.
func TestNewWatchProjectionNeedsWholeApplication(t *testing.T) {
	for _, query := range []string{
		"",
		"-result.application.status.resources",
		"result.type,result.application",
		"result.type,result.application.status",
		"result.type,result.application.metadata",
		"result.type,result.application.status.history",
		"result.type,result.application.status.sync",
		"result",
		"result.type,result.application.metadata.name,items.metadata.name",
	} {
		assert.True(t, NewWatchProjection(query).whole, query)
	}
	assert.False(t, NewWatchProjection("result.type").whole)
}

// The gateway's exclude filter for lists is tracked as a bug (#31204), so the server returns whole
// applications for exclude selections instead of matching it.
func TestNewListProjectionKeepsWholeApplicationsForExclude(t *testing.T) {
	assert.True(t, NewListProjection("-items.status.resources").whole)
	assert.True(t, NewListProjection("-items.metadata.name,items.spec").whole)
}

// The list gateway writes only a presence marker for the sync operation, so the projection
// doesn't copy the operation itself.
func TestListProjectionCopiesSyncOperationMarker(t *testing.T) {
	app := randomApps(t, 1)[0]
	app.Status.OperationState = &v1alpha1.OperationState{Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{Revision: "abc", Prune: true}}}
	projected := NewListProjection("items.status.operationState.operation.sync").Apply(&app)
	require.NotNil(t, projected.Status.OperationState)
	assert.Equal(t, &v1alpha1.SyncOperation{}, projected.Status.OperationState.Operation.Sync)

	app.Status.OperationState.Operation.Sync = nil
	projected = NewListProjection("items.status.operationState.operation.sync").Apply(&app)
	assert.Nil(t, projected.Status.OperationState)
}

func TestNewListProjectionEmptyQuery(t *testing.T) {
	app := randomApps(t, 1)[0]
	p := NewListProjection("")
	assert.True(t, p.whole)
	assert.Equal(t, app, p.Apply(&app))
}

// The projection leaves out the large fields the UI's list never asks for.
func TestProjectionDropsUnselectedFields(t *testing.T) {
	app := randomApps(t, 1)[0]
	require.NotEmpty(t, app.Status.History)
	require.NotEmpty(t, app.Status.Resources)
	for _, p := range []*Projection{NewListProjection(listFields(uiAppFields)), NewWatchProjection(watchFields(uiAppFields))} {
		got := p.Apply(&app)
		assert.Equal(t, app.Name, got.Name)
		assert.Equal(t, app.Status.Health, got.Status.Health)
		assert.Empty(t, got.Status.History)
		assert.Empty(t, got.Status.Resources)
		assert.Empty(t, got.Status.Conditions)
		assert.Empty(t, got.Spec.Info)
	}
}

func TestAppFieldsHaveGetAndCopy(t *testing.T) {
	for name, f := range appFields {
		assert.NotNil(t, f.get, name)
		assert.NotNil(t, f.copy, name)
	}
}

func TestProjectionKeeps(t *testing.T) {
	for _, p := range []*Projection{NewListProjection(""), NewWatchProjection(""), NewListProjection("-items.status.health")} {
		assert.True(t, p.Keeps("status.resources"), "a projection of whole applications keeps everything")
	}

	for _, p := range []*Projection{NewListProjection(listFields(uiAppFields)), NewWatchProjection(watchFields(uiAppFields))} {
		assert.True(t, p.Keeps("status.health"))
		assert.False(t, p.Keeps("status.resources"))
	}
	for _, p := range []*Projection{
		NewListProjection(listFields(uiResourcesFields)),
		NewWatchProjection(watchFields(uiResourcesFields)),
		NewWatchProjection(watchFields([]string{"status.resources.health"})),
	} {
		assert.True(t, p.Keeps("status.resources"))
	}
}
