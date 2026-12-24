package application

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	gohttp "net/http"
	"net/textproto"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/argoproj/argo-cd/v3/util/kube"

	"github.com/argoproj/pkg/v2/grpc/http"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"

	//nolint:staticcheck
	"github.com/golang/protobuf/proto"

	log "github.com/sirupsen/logrus"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// appField is one field that can be selected from an application in the list and watch APIs.
type appField struct {
	// get returns the value the HTTP list response writes for this field.
	get func(app *v1alpha1.Application) any
	// copy sets this field on dst from src, sharing src's values instead of copying them. It
	// copies the field's real value even where get writes a reduced one, because the watch
	// API filters the whole object generically and writes that real value.
	copy func(dst, src *v1alpha1.Application)
}

// appFields lists the fields that can be selected from an application. The HTTP gateway uses get
// to write the selected fields, and Server.List and Server.Watch use copy to build applications
// that hold only those fields, so the gateway never receives data it would drop.
// The manually maintained list is required because application list response might include thousands of applications
// and JSON based field handling is too slow.
var appFields = map[string]appField{
	"metadata.name": {
		get:  func(app *v1alpha1.Application) any { return app.Name },
		copy: func(dst, src *v1alpha1.Application) { dst.Name = src.Name },
	},
	"metadata.namespace": {
		get:  func(app *v1alpha1.Application) any { return app.Namespace },
		copy: func(dst, src *v1alpha1.Application) { dst.Namespace = src.Namespace },
	},
	"metadata.annotations": {
		get:  func(app *v1alpha1.Application) any { return app.Annotations },
		copy: func(dst, src *v1alpha1.Application) { dst.Annotations = src.Annotations },
	},
	"metadata.labels": {
		get:  func(app *v1alpha1.Application) any { return app.Labels },
		copy: func(dst, src *v1alpha1.Application) { dst.Labels = src.Labels },
	},
	"metadata.creationTimestamp": {
		get:  func(app *v1alpha1.Application) any { return app.CreationTimestamp },
		copy: func(dst, src *v1alpha1.Application) { dst.CreationTimestamp = src.CreationTimestamp },
	},
	"metadata.deletionTimestamp": {
		get:  func(app *v1alpha1.Application) any { return app.DeletionTimestamp },
		copy: func(dst, src *v1alpha1.Application) { dst.DeletionTimestamp = src.DeletionTimestamp },
	},
	"spec": {
		get:  func(app *v1alpha1.Application) any { return app.Spec },
		copy: func(dst, src *v1alpha1.Application) { dst.Spec = src.Spec },
	},
	"spec.destination": {
		get:  func(app *v1alpha1.Application) any { return app.Spec.Destination },
		copy: func(dst, src *v1alpha1.Application) { dst.Spec.Destination = src.Spec.Destination },
	},
	"spec.project": {
		get:  func(app *v1alpha1.Application) any { return app.Spec.Project },
		copy: func(dst, src *v1alpha1.Application) { dst.Spec.Project = src.Spec.Project },
	},
	"spec.source": {
		get:  func(app *v1alpha1.Application) any { return app.Spec.Source },
		copy: func(dst, src *v1alpha1.Application) { dst.Spec.Source = src.Spec.Source },
	},
	"spec.sources": {
		get:  func(app *v1alpha1.Application) any { return app.Spec.Sources },
		copy: func(dst, src *v1alpha1.Application) { dst.Spec.Sources = src.Spec.Sources },
	},
	"spec.sourceHydrator": {
		get:  func(app *v1alpha1.Application) any { return app.Spec.SourceHydrator },
		copy: func(dst, src *v1alpha1.Application) { dst.Spec.SourceHydrator = src.Spec.SourceHydrator },
	},
	"spec.syncPolicy": {
		get:  func(app *v1alpha1.Application) any { return app.Spec.SyncPolicy },
		copy: func(dst, src *v1alpha1.Application) { dst.Spec.SyncPolicy = src.Spec.SyncPolicy },
	},
	"status.sourceHydrator": {
		get:  func(app *v1alpha1.Application) any { return app.Status.SourceHydrator },
		copy: func(dst, src *v1alpha1.Application) { dst.Status.SourceHydrator = src.Status.SourceHydrator },
	},
	"status.summary": {
		get:  func(app *v1alpha1.Application) any { return app.Status.Summary },
		copy: func(dst, src *v1alpha1.Application) { dst.Status.Summary = src.Status.Summary },
	},
	"status.sync.status": {
		get:  func(app *v1alpha1.Application) any { return app.Status.Sync.Status },
		copy: func(dst, src *v1alpha1.Application) { dst.Status.Sync.Status = src.Status.Sync.Status },
	},
	"status.sync.revision": {
		get:  func(app *v1alpha1.Application) any { return app.Status.Sync.Revision },
		copy: func(dst, src *v1alpha1.Application) { dst.Status.Sync.Revision = src.Status.Sync.Revision },
	},
	"status.health": {
		get:  func(app *v1alpha1.Application) any { return app.Status.Health },
		copy: func(dst, src *v1alpha1.Application) { dst.Status.Health = src.Status.Health },
	},
	"status.conditions": {
		get: func(app *v1alpha1.Application) any {
			if len(app.Status.Conditions) > 0 {
				return app.Status.Conditions
			}
			return nil
		},
		copy: func(dst, src *v1alpha1.Application) { dst.Status.Conditions = src.Status.Conditions },
	},
	"status.operationState.startedAt": {
		get: func(app *v1alpha1.Application) any {
			if app.Status.OperationState != nil {
				return app.Status.OperationState.StartedAt
			}
			return nil
		},
		copy: func(dst, src *v1alpha1.Application) {
			if src.Status.OperationState != nil {
				operationStateOf(dst).StartedAt = src.Status.OperationState.StartedAt
			}
		},
	},
	"status.operationState.finishedAt": {
		get: func(app *v1alpha1.Application) any {
			if app.Status.OperationState != nil {
				return app.Status.OperationState.FinishedAt
			}
			return nil
		},
		copy: func(dst, src *v1alpha1.Application) {
			if src.Status.OperationState != nil {
				operationStateOf(dst).FinishedAt = src.Status.OperationState.FinishedAt
			}
		},
	},
	"status.resources": {
		get: func(app *v1alpha1.Application) any {
			if len(app.Status.Resources) > 0 {
				return app.Status.Resources
			}
			return nil
		},
		copy: func(dst, src *v1alpha1.Application) { dst.Status.Resources = src.Status.Resources },
	},
	"operation.sync": {
		get: func(app *v1alpha1.Application) any {
			if app.Operation != nil {
				return app.Operation.Sync
			}
			return nil
		},
		copy: func(dst, src *v1alpha1.Application) {
			if src.Operation != nil {
				dst.Operation = &v1alpha1.Operation{Sync: src.Operation.Sync}
			}
		},
	},
	"status.operationState.phase": {
		get: func(app *v1alpha1.Application) any {
			if app.Status.OperationState != nil {
				return app.Status.OperationState.Phase
			}
			return nil
		},
		copy: func(dst, src *v1alpha1.Application) {
			if src.Status.OperationState != nil {
				operationStateOf(dst).Phase = src.Status.OperationState.Phase
			}
		},
	},
	"status.operationState.operation.sync": {
		get: func(app *v1alpha1.Application) any {
			if app.Status.OperationState != nil && app.Status.OperationState.Operation.Sync != nil {
				// The UI only needs the field's presence to classify the operation type,
				// so project an empty object as a pure presence marker and drop the
				// potentially large fields such as resources, manifests and sources to
				// keep the list/watch payload small.
				return &v1alpha1.SyncOperation{}
			}
			return nil
		},
		copy: func(dst, src *v1alpha1.Application) {
			// The watch API writes an empty operation for an operation state without a sync
			// operation, so create the operation state even then.
			if src.Status.OperationState != nil {
				operationStateOf(dst).Operation.Sync = src.Status.OperationState.Operation.Sync
			}
		},
	},
}

// operationStateOf returns dst's operation state, creating an empty one if it has none.
func operationStateOf(dst *v1alpha1.Application) *v1alpha1.OperationState {
	if dst.Status.OperationState == nil {
		dst.Status.OperationState = &v1alpha1.OperationState{}
	}
	return dst.Status.OperationState
}

// appFieldSpec is a precomputed appFields entry: the dotted field name, its
// pre-split path, and the value extractor.
type appFieldSpec struct {
	field string
	parts []string
	fn    func(app *v1alpha1.Application) any
	copy  func(dst, src *v1alpha1.Application)
}

// selectAppFields resolves the fields/exclude selection against appFields once
// per request, so the per-application loop doesn't repeat the map lookups and
// path splitting for every item.
//
// appFields may contain both a field and its descendants (e.g. "spec" and
// "spec.destination"). When an ancestor is selected its value already covers
// every descendant, so descendant specs are dropped; otherwise the encoded item
// would repeat the shared "spec" key. Sorted by path segment, as
// encodeSelectedFields requires.
func selectAppFields(fields map[string]any, exclude bool) []appFieldSpec {
	selected := make(map[string]bool, len(appFields))
	for field := range appFields {
		if _, ok := fields["items."+field]; ok != exclude {
			selected[field] = true
		}
	}
	specs := make([]appFieldSpec, 0, len(selected))
	for field := range selected {
		parts := strings.Split(field, ".")
		coveredByAncestor := false
		for i := 1; i < len(parts); i++ {
			if selected[strings.Join(parts[:i], ".")] {
				coveredByAncestor = true
				break
			}
		}
		if coveredByAncestor {
			continue
		}
		specs = append(specs, appFieldSpec{field: field, parts: parts, fn: appFields[field].get, copy: appFields[field].copy})
	}
	slices.SortFunc(specs, func(a, b appFieldSpec) int { return slices.Compare(a.parts, b.parts) })
	return specs
}

// streamApplicationListJSON streams appList to w. The encoder walks the struct,
// so list-level fields need no listing here; DefaultOptionsV1 keeps
// json.Marshal semantics.
func streamApplicationListJSON(w io.Writer, appList *v1alpha1.ApplicationList, fields map[string]any, exclude bool) error {
	if len(fields) == 0 {
		return jsonv2.MarshalWrite(w, appList, json.DefaultOptionsV1())
	}
	return writeFilteredList(w, appList, selectAppFields(fields, exclude))
}

// filteredApplicationList is the event-stream processor's result, encoded like
// the streaming branch.
type filteredApplicationList struct {
	list  *v1alpha1.ApplicationList
	specs []appFieldSpec
}

func (f filteredApplicationList) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	if err := writeFilteredList(&buf, f.list, f.specs); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeFilteredList encodes each application as its selected fields. Filtered
// responses never carried kind/apiVersion.
func writeFilteredList(w io.Writer, appList *v1alpha1.ApplicationList, specs []appFieldSpec) error {
	filtered := *appList
	filtered.TypeMeta = metav1.TypeMeta{}
	encodeApp := jsonv2.MarshalToFunc(func(enc *jsontext.Encoder, app *v1alpha1.Application) error {
		return encodeSelectedFields(enc, app, specs)
	})
	return jsonv2.MarshalWrite(w, &filtered, json.DefaultOptionsV1(), jsonv2.WithMarshalers(encodeApp))
}

// encodeSelectedFields writes the selected fields as one nested object, opening
// a parent only once a child has a value. specs must be sorted as
// selectAppFields sorts them.
func encodeSelectedFields(enc *jsontext.Encoder, app *v1alpha1.Application, specs []appFieldSpec) error {
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	var open []string
	for _, spec := range specs {
		value := spec.fn(app)
		if value == nil {
			continue
		}
		parents := spec.parts[:len(spec.parts)-1]
		shared := commonPrefixLen(open, parents)
		for range len(open) - shared {
			if err := enc.WriteToken(jsontext.EndObject); err != nil {
				return err
			}
		}
		open = open[:shared]
		for _, p := range parents[shared:] {
			if err := enc.WriteToken(jsontext.String(p)); err != nil {
				return err
			}
			if err := enc.WriteToken(jsontext.BeginObject); err != nil {
				return err
			}
			open = append(open, p)
		}
		if err := enc.WriteToken(jsontext.String(spec.parts[len(spec.parts)-1])); err != nil {
			return err
		}
		if err := jsonv2.MarshalEncode(enc, value); err != nil {
			return err
		}
	}
	for range len(open) + 1 {
		if err := enc.WriteToken(jsontext.EndObject); err != nil {
			return err
		}
	}
	return nil
}

func commonPrefixLen(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// parseFieldSelection parses the "fields" query parameter into a field map and exclude flag.
// Keep the semantics in sync with newMarshaler in github.com/argoproj/pkg/v2/grpc/http
// (used via UnaryForwarderWithFieldProcessor on the Accept: text/event-stream branch),
// so both branches of the List endpoint filter identically.
func parseFieldSelection(req *gohttp.Request) (fields map[string]any, exclude bool) {
	return parseFields(req.URL.Query().Get("fields"))
}

// parseFields parses a "fields" value: a comma-separated list of field paths, or, with a leading
// "-", the paths to leave out.
func parseFields(fieldsQuery string) (fields map[string]any, exclude bool) {
	if fieldsQuery == "" {
		return nil, false
	}
	if strings.HasPrefix(fieldsQuery, "-") {
		fieldsQuery = fieldsQuery[1:]
		exclude = true
	}
	fields = make(map[string]any)
	for field := range strings.SplitSeq(fieldsQuery, ",") {
		fields[field] = true
	}
	return fields, exclude
}

func processApplicationListField(v any, fields map[string]any, exclude bool) (any, error) {
	appList, ok := v.(*v1alpha1.ApplicationList)
	if !ok {
		return nil, errors.New("not an application list")
	}
	return filteredApplicationList{list: appList, specs: selectAppFields(fields, exclude)}, nil
}

// zeroTimeStampStr is the TimeStampStr the server sends for log entries that have no timestamp.
var zeroTimeStampStr = time.Time{}.Format(time.RFC3339Nano)

// downloadLogs streams log entries to the response as a plain-text file attachment.
// When the "timestamps" query parameter is "true", each line is prefixed with the
// entry's timestamp, matching what the UI displays when timestamps are enabled. Entries
// without a timestamp, such as the error sent when a pod's log stream fails to start, are
// written without a prefix.
func downloadLogs(w gohttp.ResponseWriter, req *gohttp.Request, recv func() (proto.Message, error)) {
	w.Header().Set("Content-Type", "application/octet-stream")
	fileName := "log"
	namespace := req.URL.Query().Get("namespace")
	podName := req.URL.Query().Get("podName")
	fromResourceName := podName == ""
	if fromResourceName {
		podName = req.URL.Query().Get("resourceName")
	}
	container := req.URL.Query().Get("container")
	// Pod names are DNS-1123 labels, but Deployment/ReplicaSet names (passed via
	// resourceName) are DNS-1123 subdomains, which additionally allow dots and are
	// longer, so they need the more permissive check.
	validName := kube.IsValidResourceName(podName)
	if fromResourceName {
		validName = len(validation.IsDNS1123Subdomain(podName)) == 0
	}
	if kube.IsValidResourceName(namespace) && validName && kube.IsValidResourceName(container) {
		fileName = fmt.Sprintf("%s-%s-%s", namespace, podName, container)
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment;filename="%s.log"`, fileName))
	withTimestamps := req.URL.Query().Get("timestamps") == "true"
	for {
		msg, err := recv()
		if err != nil {
			_, _ = w.Write([]byte(err.Error()))
			return
		}
		if logEntry, ok := msg.(*LogEntry); ok {
			if logEntry.GetLast() {
				return
			}
			content := logEntry.GetContent()
			if ts := logEntry.GetTimeStampStr(); withTimestamps && ts != "" && ts != zeroTimeStampStr {
				content = ts + " " + content
			}
			if _, err = w.Write([]byte(content + "\n")); err != nil {
				return
			}
		}
	}
}

func init() {
	logsForwarder := func(ctx context.Context, mux *runtime.ServeMux, marshaler runtime.Marshaler, w gohttp.ResponseWriter, req *gohttp.Request, recv func() (proto.Message, error), opts ...func(context.Context, gohttp.ResponseWriter, proto.Message) error) {
		if req.URL.Query().Get("download") == "true" {
			downloadLogs(w, req, recv)
		} else {
			http.StreamForwarder(ctx, mux, marshaler, w, req, recv, opts...)
		}
	}
	forward_ApplicationService_PodLogs_0 = logsForwarder
	forward_ApplicationService_PodLogs_1 = logsForwarder
	forward_ApplicationService_WatchResourceTree_0 = http.StreamForwarder
	forward_ApplicationService_Watch_0 = http.NewStreamForwarder(func(message proto.Message) (string, error) {
		event, ok := message.(*v1alpha1.ApplicationWatchEvent)
		if !ok {
			return "", errors.New("unexpected message type")
		}
		return event.Application.Name, nil
	})
	forward_ApplicationService_List_0 = func(ctx context.Context, mux *runtime.ServeMux, marshaler runtime.Marshaler, w gohttp.ResponseWriter, req *gohttp.Request, resp proto.Message, opts ...func(context.Context, gohttp.ResponseWriter, proto.Message) error) {
		appList, ok := resp.(*v1alpha1.ApplicationList)
		if !ok {
			runtime.ForwardResponseMessage(ctx, mux, marshaler, w, req, resp, opts...)
			return
		}

		if req.Header.Get("Accept") == "text/event-stream" {
			// Use old non-streaming processor
			http.UnaryForwarderWithFieldProcessor(processApplicationListField)(ctx, mux, marshaler, w, req, resp, opts...)
			return
		}

		// Replicate grpc-gateway ForwardResponseMessage header handling.
		md, hasMD := runtime.ServerMetadataFromContext(ctx)
		if hasMD {
			for k, vs := range md.HeaderMD {
				for _, v := range vs {
					w.Header().Add(fmt.Sprintf("%s%s", runtime.MetadataHeaderPrefix, k), v)
				}
			}
			for k := range md.TrailerMD {
				tKey := textproto.CanonicalMIMEHeaderKey(fmt.Sprintf("%s%s", runtime.MetadataTrailerPrefix, k))
				w.Header().Add("Trailer", tKey)
			}
		}

		w.Header().Set("Content-Type", "application/json")

		for _, opt := range opts {
			if err := opt(ctx, w, resp); err != nil {
				runtime.HTTPError(ctx, mux, marshaler, w, req, err)
				return
			}
		}

		fields, exclude := parseFieldSelection(req)

		if err := streamApplicationListJSON(w, appList, fields, exclude); err != nil {
			if req.Context().Err() != nil {
				// The client went away mid-stream (tab closed, CLI interrupted);
				// this is routine, not a server error.
				log.Debugf("Client disconnected while streaming application list response: %v", err)
			} else {
				log.Errorf("Failed to stream application list response: %v", err)
			}
			panic(gohttp.ErrAbortHandler)
		}

		if hasMD {
			for k, vs := range md.TrailerMD {
				tKey := fmt.Sprintf("%s%s", runtime.MetadataTrailerPrefix, k)
				for _, v := range vs {
					w.Header().Add(tKey, v)
				}
			}
		}
	}
	forward_ApplicationService_ManagedResources_0 = http.UnaryForwarder
}
