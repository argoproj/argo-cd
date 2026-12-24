package application

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	//nolint:staticcheck
	"github.com/golang/protobuf/proto"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	argohttp "github.com/argoproj/pkg/v2/grpc/http"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestProcessApplicationListField_SyncOperation(t *testing.T) {
	t.Parallel()
	list := v1alpha1.ApplicationList{
		Items: []v1alpha1.Application{{Operation: &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{
			Revision: "abc",
		}}}},
	}

	res, err := processApplicationListField(&list, map[string]any{"items.operation.sync": true}, false)
	require.NoError(t, err)
	item := processedItem(t, res, 0)

	val, ok, err := unstructured.NestedString(item, "operation", "sync", "revision")
	require.NoError(t, err)
	require.True(t, ok)

	require.Equal(t, "abc", val)
}

func TestProcessApplicationListField_SyncOperationMissing(t *testing.T) {
	t.Parallel()
	list := v1alpha1.ApplicationList{
		Items: []v1alpha1.Application{{Operation: nil}},
	}

	res, err := processApplicationListField(&list, map[string]any{"items.operation.sync": true}, false)
	require.NoError(t, err)
	item := processedItem(t, res, 0)

	_, ok, err := unstructured.NestedString(item, "operation")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestProcessApplicationListField_OperationStateOperationSync(t *testing.T) {
	t.Parallel()
	list := v1alpha1.ApplicationList{
		Items: []v1alpha1.Application{{Status: v1alpha1.ApplicationStatus{
			OperationState: &v1alpha1.OperationState{
				Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{
					Revision:  "abc",
					Resources: []v1alpha1.SyncOperationResource{{Group: "apps", Kind: "Deployment", Name: "web"}},
					Manifests: []string{"apiVersion: v1\nkind: ConfigMap"},
				}},
				SyncResult: &v1alpha1.SyncOperationResult{Revision: "def"},
			},
		}}},
	}

	res, err := processApplicationListField(&list, map[string]any{"items.status.operationState.operation.sync": true}, false)
	require.NoError(t, err)
	item := processedItem(t, res, 0)

	syncMap, ok, err := unstructured.NestedMap(item, "status", "operationState", "operation", "sync")
	require.NoError(t, err)
	require.True(t, ok)
	// The field is a pure presence marker: it must be an empty object, with none
	// of the operation's payload (revision, resources, manifests, sources).
	require.Empty(t, syncMap)
}

func TestProcessApplicationListField_OperationStateOperationSyncMultiSource(t *testing.T) {
	t.Parallel()
	list := v1alpha1.ApplicationList{
		Items: []v1alpha1.Application{{Status: v1alpha1.ApplicationStatus{
			OperationState: &v1alpha1.OperationState{
				Operation: v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{
					Revisions: []string{"abc", "def"},
					Sources: v1alpha1.ApplicationSources{
						{RepoURL: "https://example.com/repo1.git"},
						{RepoURL: "https://example.com/repo2.git"},
					},
				}},
			},
		}}},
	}

	res, err := processApplicationListField(&list, map[string]any{"items.status.operationState.operation.sync": true}, false)
	require.NoError(t, err)
	item := processedItem(t, res, 0)

	syncMap, ok, err := unstructured.NestedMap(item, "status", "operationState", "operation", "sync")
	require.NoError(t, err)
	require.True(t, ok)
	// Multi-source operations get the same empty presence marker; their sources
	// and revisions must not leak into the list payload.
	require.Empty(t, syncMap)
}

func TestProcessApplicationListField_OperationStateOperationSyncMissing(t *testing.T) {
	t.Parallel()
	list := v1alpha1.ApplicationList{
		Items: []v1alpha1.Application{{Status: v1alpha1.ApplicationStatus{
			OperationState: &v1alpha1.OperationState{Operation: v1alpha1.Operation{Sync: nil}},
		}}},
	}

	res, err := processApplicationListField(&list, map[string]any{"items.status.operationState.operation.sync": true}, false)
	require.NoError(t, err)
	item := processedItem(t, res, 0)

	_, ok, err := unstructured.NestedMap(item, "status")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestStreamApplicationListJSON_WithFieldFilter(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "100",
		Items: []v1alpha1.Application{
			{
				Name: "app1", Namespace: "default",
				Status: v1alpha1.ApplicationStatus{Health: v1alpha1.AppHealthStatus{Status: "Healthy"}},
			},
			{
				Name: "app2", Namespace: "default",
				Status: v1alpha1.ApplicationStatus{Health: v1alpha1.AppHealthStatus{Status: "Degraded"}},
			},
		},
	}

	fields := map[string]any{"items.metadata.name": true, "items.status.health": true}
	var buf bytes.Buffer
	err := streamApplicationListJSON(&buf, list, fields, false)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(buf.Bytes(), &result)
	require.NoError(t, err)

	items, ok := result["items"].([]any)
	require.True(t, ok)
	assert.Len(t, items, 2)

	item0 := items[0].(map[string]any)
	metadata0 := item0["metadata"].(map[string]any)
	assert.Equal(t, "app1", metadata0["name"])

	item1 := items[1].(map[string]any)
	metadata1 := item1["metadata"].(map[string]any)
	assert.Equal(t, "app2", metadata1["name"])

	meta := result["metadata"].(map[string]any)
	assert.Equal(t, "100", meta["resourceVersion"])
}

func TestStreamApplicationListJSON_NoFieldFilter(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "42",
		Items: []v1alpha1.Application{
			{Name: "myapp", Namespace: "ns"},
		},
	}

	var buf bytes.Buffer
	err := streamApplicationListJSON(&buf, list, nil, false)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(buf.Bytes(), &result)
	require.NoError(t, err)

	items, ok := result["items"].([]any)
	require.True(t, ok)
	assert.Len(t, items, 1)

	item0 := items[0].(map[string]any)
	metadata0 := item0["metadata"].(map[string]any)
	assert.Equal(t, "myapp", metadata0["name"])
	assert.Equal(t, "ns", metadata0["namespace"])
}

func TestStreamApplicationListJSON_EmptyList(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "1",
		Items:           []v1alpha1.Application{},
	}

	var buf bytes.Buffer
	err := streamApplicationListJSON(&buf, list, nil, false)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(buf.Bytes(), &result)
	require.NoError(t, err)

	items, ok := result["items"].([]any)
	require.True(t, ok)
	assert.Empty(t, items)
}

func TestStreamApplicationListJSON_NilItems(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "1",
		Items:           nil,
	}

	var buf bytes.Buffer
	err := streamApplicationListJSON(&buf, list, nil, false)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(buf.Bytes(), &result)
	require.NoError(t, err)

	// nil items should produce "items":null, not "items":[]
	assert.Nil(t, result["items"])
}

// TestStreamApplicationListJSON_NilVsEmptyMatchesJSONMarshal verifies that
// the streaming output for nil and empty items matches json.Marshal behavior.
func TestStreamApplicationListJSON_NilVsEmptyMatchesJSONMarshal(t *testing.T) {
	tests := []struct {
		name  string
		items []v1alpha1.Application
	}{
		{"nil items", nil},
		{"empty items", []v1alpha1.Application{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list := &v1alpha1.ApplicationList{
				ResourceVersion: "1",
				Items:           tt.items,
			}

			oldJSON, err := json.Marshal(list)
			require.NoError(t, err)

			var buf bytes.Buffer
			err = streamApplicationListJSON(&buf, list, nil, false)
			require.NoError(t, err)

			var oldParsed, newParsed map[string]any
			require.NoError(t, json.Unmarshal(oldJSON, &oldParsed))
			require.NoError(t, json.Unmarshal(buf.Bytes(), &newParsed))
			assert.Equal(t, oldParsed, newParsed)
		})
	}
}

func TestStreamApplicationListJSON_MatchesProcessApplicationListField(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "99",
		Items: []v1alpha1.Application{
			{
				Name:      "app1",
				Operation: &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{Revision: "abc"}},
				Status: v1alpha1.ApplicationStatus{
					Health: v1alpha1.AppHealthStatus{Status: "Healthy"},
					Sync:   v1alpha1.SyncStatus{Status: "Synced"},
				},
			},
		},
	}
	fields := map[string]any{
		"items.metadata.name":      true,
		"items.operation.sync":     true,
		"items.status.health":      true,
		"items.status.sync.status": true,
	}

	// Get result from the batch processApplicationListField
	batchResult, err := processApplicationListField(list, fields, false)
	require.NoError(t, err)
	batchJSON, err := json.Marshal(batchResult)
	require.NoError(t, err)

	// Get result from streaming
	var buf bytes.Buffer
	err = streamApplicationListJSON(&buf, list, fields, false)
	require.NoError(t, err)

	// Both should parse to equivalent structures
	var batchParsed, streamParsed map[string]any
	require.NoError(t, json.Unmarshal(batchJSON, &batchParsed))
	require.NoError(t, json.Unmarshal(buf.Bytes(), &streamParsed))
	assert.Equal(t, batchParsed, streamParsed)
}

// TestStreamApplicationListJSON_MatchesJSONMarshal verifies that the unfiltered streaming
// path produces the same parsed JSON as json.Marshal on the full ApplicationList struct.
func TestStreamApplicationListJSON_MatchesJSONMarshal(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "200",
		Items: []v1alpha1.Application{
			{
				Name:      "app1",
				Namespace: "ns1",
				Labels:    map[string]string{"env": "prod"},
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
					Sources: v1alpha1.ApplicationSources{{RepoURL: "https://github.com/example/repo"}},
				},
				Status: v1alpha1.ApplicationStatus{
					Health: v1alpha1.AppHealthStatus{Status: "Healthy"},
					Sync:   v1alpha1.SyncStatus{Status: "Synced"},
					Resources: []v1alpha1.ResourceStatus{
						{Group: "apps", Kind: "Deployment", Name: "nginx"},
					},
				},
			},
			{
				Name: "app2", Namespace: "ns2",
				Operation: &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{Revision: "def456"}},
			},
		},
	}

	// Old path: json.Marshal the full struct
	oldJSON, err := json.Marshal(list)
	require.NoError(t, err)

	// New path: streaming
	var buf bytes.Buffer
	err = streamApplicationListJSON(&buf, list, nil, false)
	require.NoError(t, err)

	var oldParsed, newParsed map[string]any
	require.NoError(t, json.Unmarshal(oldJSON, &oldParsed))
	require.NoError(t, json.Unmarshal(buf.Bytes(), &newParsed))
	assert.Equal(t, oldParsed, newParsed)
}

// TestStreamApplicationListJSON_MatchesJSONMarshal_WithTypeMeta verifies TypeMeta fields
// are preserved in the unfiltered streaming path.
func TestStreamApplicationListJSON_MatchesJSONMarshal_WithTypeMeta(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		Kind: "ApplicationList", APIVersion: "argoproj.io/v1alpha1",
		ResourceVersion: "300",
		Items: []v1alpha1.Application{
			{Name: "app1"},
		},
	}

	oldJSON, err := json.Marshal(list)
	require.NoError(t, err)

	var buf bytes.Buffer
	err = streamApplicationListJSON(&buf, list, nil, false)
	require.NoError(t, err)

	var oldParsed, newParsed map[string]any
	require.NoError(t, json.Unmarshal(oldJSON, &oldParsed))
	require.NoError(t, json.Unmarshal(buf.Bytes(), &newParsed))
	assert.Equal(t, oldParsed, newParsed)
}

// TestStreamApplicationListJSON_MatchesFieldFilter_AllFields exercises every entry
// in the appFields map to ensure streaming and batch produce the same result.
func TestStreamApplicationListJSON_MatchesFieldFilter_AllFields(t *testing.T) {
	startedAt := metav1.Now()
	finishedAt := metav1.Now()
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "500",
		Items: []v1alpha1.Application{
			{
				Name:              "full-app",
				Namespace:         "argocd",
				Annotations:       map[string]string{"note": "test"},
				Labels:            map[string]string{"team": "platform"},
				CreationTimestamp: metav1.Now(),
				Spec:              v1alpha1.ApplicationSpec{Project: "default"},
				Operation: &v1alpha1.Operation{
					Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
				},
				Status: v1alpha1.ApplicationStatus{
					Health:  v1alpha1.AppHealthStatus{Status: "Healthy"},
					Sync:    v1alpha1.SyncStatus{Status: "Synced"},
					Summary: v1alpha1.ApplicationSummary{Images: []string{"nginx:latest"}},
					Resources: []v1alpha1.ResourceStatus{
						{Group: "apps", Kind: "Deployment", Name: "web"},
					},
					OperationState: &v1alpha1.OperationState{
						Phase:      "Succeeded",
						StartedAt:  startedAt,
						FinishedAt: &finishedAt,
						SyncResult: &v1alpha1.SyncOperationResult{Revision: "abc123"},
					},
				},
			},
		},
	}

	// Build fields map with every known appField
	fields := make(map[string]any)
	for field := range appFields {
		fields["items."+field] = true
	}

	// Batch (old path)
	batchResult, err := processApplicationListField(list, fields, false)
	require.NoError(t, err)
	batchJSON, err := json.Marshal(batchResult)
	require.NoError(t, err)

	// Streaming (new path)
	var buf bytes.Buffer
	err = streamApplicationListJSON(&buf, list, fields, false)
	require.NoError(t, err)

	var batchParsed, streamParsed map[string]any
	require.NoError(t, json.Unmarshal(batchJSON, &batchParsed))
	require.NoError(t, json.Unmarshal(buf.Bytes(), &streamParsed))
	assert.Equal(t, batchParsed, streamParsed)
}

// TestSelectAppFields_OverlappingFields ensures that selecting both a field and
// its descendants (e.g. "spec" and "spec.destination", as appFields contains on
// master) keeps only the ancestor, so "spec" is written once, deterministically.
func TestSelectAppFields_OverlappingFields(t *testing.T) {
	// Inject descendant entries unless already present (master defines them).
	overlapping := map[string]appField{
		"spec.destination": {
			get:  func(app *v1alpha1.Application) any { return app.Spec.Destination },
			copy: func(dst, src *v1alpha1.Application) { dst.Spec.Destination = src.Spec.Destination },
		},
		"spec.project": {
			get:  func(app *v1alpha1.Application) any { return app.Spec.Project },
			copy: func(dst, src *v1alpha1.Application) { dst.Spec.Project = src.Spec.Project },
		},
	}
	var injected []string
	for field, f := range overlapping {
		if _, exists := appFields[field]; !exists {
			appFields[field] = f
			injected = append(injected, field)
		}
	}
	t.Cleanup(func() {
		for _, field := range injected {
			delete(appFields, field)
		}
	})

	fields := make(map[string]any)
	for field := range appFields {
		fields["items."+field] = true
	}

	app := &v1alpha1.Application{
		Spec: v1alpha1.ApplicationSpec{
			Project:     "default",
			Destination: v1alpha1.ApplicationDestination{Namespace: "prod"},
		},
	}

	// Map iteration order is randomized per range loop, so repeat to cover
	// both "spec"-first and descendant-first orderings.
	var firstJSON []byte
	for range 50 {
		specs := selectAppFields(fields, false)
		for _, spec := range specs {
			assert.NotEqual(t, "spec.destination", spec.field)
			assert.NotEqual(t, "spec.project", spec.field)
		}
		convertedJSON := encodeApp(t, app, specs)
		if firstJSON == nil {
			firstJSON = convertedJSON
		} else {
			assert.JSONEq(t, string(firstJSON), string(convertedJSON))
		}
	}

	// The full spec must be present, covering the dropped descendants.
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(firstJSON, &parsed))
	spec, ok := parsed["spec"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "default", spec["project"])
}

// TestStreamApplicationListJSON_MatchesFieldFilter_Exclude tests the exclude (negative) field selector.
func TestStreamApplicationListJSON_MatchesFieldFilter_Exclude(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "600",
		Items: []v1alpha1.Application{
			{
				Name: "app1", Namespace: "default",
				Spec: v1alpha1.ApplicationSpec{Project: "myproject"},
				Status: v1alpha1.ApplicationStatus{
					Health: v1alpha1.AppHealthStatus{Status: "Healthy"},
					Sync:   v1alpha1.SyncStatus{Status: "Synced"},
				},
			},
		},
	}

	// Exclude spec
	fields := map[string]any{"items.spec": true}

	batchResult, err := processApplicationListField(list, fields, true)
	require.NoError(t, err)
	batchJSON, err := json.Marshal(batchResult)
	require.NoError(t, err)

	var buf bytes.Buffer
	err = streamApplicationListJSON(&buf, list, fields, true)
	require.NoError(t, err)

	var batchParsed, streamParsed map[string]any
	require.NoError(t, json.Unmarshal(batchJSON, &batchParsed))
	require.NoError(t, json.Unmarshal(buf.Bytes(), &streamParsed))
	assert.Equal(t, batchParsed, streamParsed)
}

// TestForwarder_HeadersMatchForwardResponseMessage compares the HTTP headers produced by
// our streaming forwarder against runtime.ForwardResponseMessage (via UnaryForwarderWithFieldProcessor)
// to verify that gRPC metadata, trailers, Content-Type, and forward-response options are handled identically.
func TestForwarder_HeadersMatchForwardResponseMessage(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "700",
		Items: []v1alpha1.Application{
			{Name: "app1"},
		},
	}

	// Build context with gRPC server metadata
	grpcMD := runtime.ServerMetadata{
		HeaderMD: metadata.MD{
			"x-request-id": []string{"req-123"},
			"x-ratelimit":  []string{"100", "200"},
		},
		TrailerMD: metadata.MD{
			"x-stream-id": []string{"stream-abc"},
		},
	}
	ctx := runtime.NewServerMetadataContext(context.Background(), grpcMD)
	mux := runtime.NewServeMux()

	// Track whether forward-response opts are called
	optCalled := false
	testOpt := func(_ context.Context, w http.ResponseWriter, _ proto.Message) error {
		w.Header().Set("X-Test-Opt", "applied")
		optCalled = true
		return nil
	}

	// --- Old path: UnaryForwarderWithFieldProcessor via ForwardResponseMessage ---
	oldForwarder := argohttp.UnaryForwarderWithFieldProcessor(processApplicationListField)
	oldRec := httptest.NewRecorder()
	oldReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/applications?fields=items.metadata.name", http.NoBody)
	oldForwarder(ctx, mux, nil, oldRec, oldReq, list, testOpt)
	require.True(t, optCalled, "old path should call forward-response option")

	// --- New path: streaming forwarder ---
	optCalled = false
	newRec := httptest.NewRecorder()
	newReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/applications?fields=items.metadata.name", http.NoBody)
	forward_ApplicationService_List_0(ctx, mux, nil, newRec, newReq, list, testOpt)
	require.True(t, optCalled, "new path should call forward-response option")

	// Compare headers
	assert.Equal(t, oldRec.Header().Get("Content-Type"), newRec.Header().Get("Content-Type"),
		"Content-Type should match")
	assert.Equal(t, "application/json", newRec.Header().Get("Content-Type"))

	// gRPC metadata headers (Grpc-Metadata-* prefix)
	assert.Equal(t, oldRec.Header().Values("Grpc-Metadata-X-Request-Id"), newRec.Header().Values("Grpc-Metadata-X-Request-Id"),
		"gRPC metadata header x-request-id should match")
	assert.Equal(t, oldRec.Header().Values("Grpc-Metadata-X-Ratelimit"), newRec.Header().Values("Grpc-Metadata-X-Ratelimit"),
		"gRPC metadata header x-ratelimit should match")

	// Trailer announcement headers
	assert.Equal(t, oldRec.Header().Values("Trailer"), newRec.Header().Values("Trailer"),
		"Trailer announcement headers should match")

	// Trailer values
	assert.Equal(t, oldRec.Header().Values("Grpc-Trailer-X-Stream-Id"), newRec.Header().Values("Grpc-Trailer-X-Stream-Id"),
		"trailer values should match")

	// Forward-response option header
	assert.Equal(t, "applied", oldRec.Header().Get("X-Test-Opt"))
	assert.Equal(t, "applied", newRec.Header().Get("X-Test-Opt"))

	// Body should be equivalent JSON
	var oldParsed, newParsed map[string]any
	require.NoError(t, json.Unmarshal(oldRec.Body.Bytes(), &oldParsed))
	require.NoError(t, json.Unmarshal(newRec.Body.Bytes(), &newParsed))
	assert.Equal(t, oldParsed, newParsed)
}

// failAfterNWriter wraps a writer and returns an error after n bytes have been written.
type failAfterNWriter struct {
	w       io.Writer
	limit   int
	written int
}

func (f *failAfterNWriter) Write(p []byte) (int, error) {
	if f.written+len(p) > f.limit {
		return 0, errors.New("simulated write failure")
	}
	n, err := f.w.Write(p)
	f.written += n
	return n, err
}

func TestForwarder_StreamErrorPanicsWithErrAbortHandler(t *testing.T) {
	list := &v1alpha1.ApplicationList{
		ResourceVersion: "1",
		Items: []v1alpha1.Application{
			{Name: "app1"},
		},
	}

	ctx := runtime.NewServerMetadataContext(context.Background(), runtime.ServerMetadata{})
	mux := runtime.NewServeMux()

	// Use an httptest.Server so the panic(http.ErrAbortHandler) is handled
	// the same way a real net/http server handles it: the connection is aborted.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wrap the ResponseWriter so writes fail mid-stream after headers are sent.
		failing := &failAfterNWriter{w: w, limit: 1}
		fw := &failingResponseWriter{ResponseWriter: w, Writer: failing}
		forward_ApplicationService_List_0(ctx, mux, nil, fw, r, list)
	}))
	defer ts.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/applications", http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
	}
	// The aborted connection surfaces as io.EOF or a connection reset
	// depending on the platform and timing; either way the request must
	// not complete cleanly.
	require.Error(t, err, "aborted response must not complete cleanly")
}

// failingResponseWriter delegates Header/WriteHeader to the real ResponseWriter
// but routes Write through a separate writer that can simulate failures.
type failingResponseWriter struct {
	http.ResponseWriter
	Writer io.Writer
}

func (f *failingResponseWriter) Write(p []byte) (int, error) {
	return f.Writer.Write(p)
}

func TestLogsForwarder_DownloadFileName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		query    string
		expected string
	}{
		{"pod", "namespace=default&podName=guestbook-ui-5d7f9c8b4-x2k9p&container=guestbook-ui", "default-guestbook-ui-5d7f9c8b4-x2k9p-guestbook-ui.log"},
		{"deployment", "namespace=default&group=apps&kind=Deployment&resourceName=guestbook-ui&container=guestbook-ui", "default-guestbook-ui-guestbook-ui.log"},
		{"replicaset", "namespace=default&group=apps&kind=ReplicaSet&resourceName=guestbook-ui-5d7f9c8b4&container=guestbook-ui", "default-guestbook-ui-5d7f9c8b4-guestbook-ui.log"},
		{"invalid part", "namespace=default&podName=..%2Fetc&container=guestbook-ui", "log.log"},
		{"empty", "", "log.log"},
		{"dotted deployment", "namespace=default&group=apps&kind=Deployment&resourceName=guestbook.ui.v2&container=guestbook-ui", "default-guestbook.ui.v2-guestbook-ui.log"},
		{"long deployment", "namespace=default&group=apps&kind=Deployment&resourceName=" + strings.Repeat("a", 100) + "&container=guestbook-ui", "default-" + strings.Repeat("a", 100) + "-guestbook-ui.log"},
		{"253 char deployment", "namespace=default&group=apps&kind=Deployment&resourceName=" + strings.Repeat("a", 253) + "&container=guestbook-ui", "default-" + strings.Repeat("a", 253) + "-guestbook-ui.log"},
		{"254 char deployment", "namespace=default&group=apps&kind=Deployment&resourceName=" + strings.Repeat("a", 254) + "&container=guestbook-ui", "log.log"},
		{"deployment traversal", "namespace=default&group=apps&kind=Deployment&resourceName=..%2Fetc&container=guestbook-ui", "log.log"},
		{"deployment slash", "namespace=default&group=apps&kind=Deployment&resourceName=guestbook%2Fui&container=guestbook-ui", "log.log"},
		{"dotted pod", "namespace=default&podName=guestbook.ui&container=guestbook-ui", "log.log"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/applications/guestbook/logs?download=true&"+tt.query, http.NoBody)
			recv := func() (proto.Message, error) {
				return &LogEntry{Content: proto.String(""), Last: proto.Bool(true)}, nil
			}
			forward_ApplicationService_PodLogs_1(t.Context(), runtime.NewServeMux(), nil, rec, req, recv)
			assert.Equal(t, `attachment;filename="`+tt.expected+`"`, rec.Header().Get("Content-Disposition"))
		})
	}
}

// processedItem decodes item i of a processor result as argoproj/pkg serves it.
func processedItem(t *testing.T, res any, i int) map[string]any {
	t.Helper()
	b, err := json.Marshal(res)
	require.NoError(t, err)
	var decoded struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(b, &decoded))
	require.Greater(t, len(decoded.Items), i)
	return decoded.Items[i]
}

func encodeApp(t *testing.T, app *v1alpha1.Application, specs []appFieldSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf, json.DefaultOptionsV1())
	require.NoError(t, encodeSelectedFields(enc, app, specs))
	return buf.Bytes()
}

func TestDownloadLogs(t *testing.T) {
	t.Parallel()
	entries := []*LogEntry{
		{Content: proto.String("line one"), TimeStampStr: proto.String("2026-08-31T10:00:00.000000001Z")},
		{Content: proto.String("line two"), TimeStampStr: proto.String("2026-08-31T10:00:01.000000001Z")},
		{Last: proto.Bool(true)},
	}

	tests := []struct {
		name     string
		url      string
		expected string
	}{
		{
			name:     "without timestamps",
			url:      "/api/v1/applications/my-app/logs?download=true&namespace=my-ns&podName=my-pod&container=main",
			expected: "line one\nline two\n",
		},
		{
			name:     "with timestamps",
			url:      "/api/v1/applications/my-app/logs?download=true&timestamps=true&namespace=my-ns&podName=my-pod&container=main",
			expected: "2026-08-31T10:00:00.000000001Z line one\n2026-08-31T10:00:01.000000001Z line two\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, http.NoBody)
			w := httptest.NewRecorder()
			i := 0
			recv := func() (proto.Message, error) {
				if i >= len(entries) {
					return nil, io.EOF
				}
				entry := entries[i]
				i++
				return entry, nil
			}
			downloadLogs(w, req, recv)
			assert.Equal(t, tt.expected, w.Body.String())
			assert.Equal(t, `attachment;filename="my-ns-my-pod-main.log"`, w.Header().Get("Content-Disposition"))
		})
	}

	t.Run("omits missing timestamp of stream startup error", func(t *testing.T) {
		t.Parallel()
		// PodLogs reports a log stream that failed to start as an entry with a zero timestamp.
		startupEntries := []*LogEntry{
			{Content: proto.String("container is waiting to start"), TimeStampStr: proto.String("0001-01-01T00:00:00Z")},
			{Content: proto.String("line one"), TimeStampStr: proto.String("2026-08-31T10:00:00.000000001Z")},
			{Last: proto.Bool(true)},
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/applications/my-app/logs?download=true&timestamps=true", http.NoBody)
		w := httptest.NewRecorder()
		i := 0
		downloadLogs(w, req, func() (proto.Message, error) {
			entry := startupEntries[i]
			i++
			return entry, nil
		})
		assert.Equal(t, "container is waiting to start\n2026-08-31T10:00:00.000000001Z line one\n", w.Body.String())
	})

	t.Run("writes recv error to response", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/applications/my-app/logs?download=true", http.NoBody)
		w := httptest.NewRecorder()
		downloadLogs(w, req, func() (proto.Message, error) {
			return nil, errors.New("stream failed")
		})
		assert.Equal(t, "stream failed", w.Body.String())
		assert.Equal(t, `attachment;filename="log.log"`, w.Header().Get("Content-Disposition"))
	})

	t.Run("stops on write error", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/applications/my-app/logs?download=true", http.NoBody)
		w := httptest.NewRecorder()
		fw := &failingResponseWriter{ResponseWriter: w, Writer: &failAfterNWriter{w: w, limit: 0}}
		i := 0
		recv := func() (proto.Message, error) {
			i++
			require.LessOrEqual(t, i, 1, "must stop receiving after a write failure")
			return entries[0], nil
		}
		downloadLogs(fw, req, recv)
		assert.Empty(t, w.Body.String())
	})
}
