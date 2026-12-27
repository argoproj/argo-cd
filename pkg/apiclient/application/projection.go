package application

import (
	"slices"
	"strings"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// watchApplicationPrefix is the path of the application in a watch event's "fields" selection.
const watchApplicationPrefix = "result.application."

// Projection builds applications that hold only the fields an API request selected. The
// applications it builds share their values with the source application, so the source must
// not be modified afterwards, and neither may the result.
type Projection struct {
	// whole means the request needs every field, so Apply returns a shallow copy of the source.
	whole  bool
	copies []func(dst, src *v1alpha1.Application)
	// names holds the appFields entries the projection copies.
	names map[string]bool
}

// Keeps reports whether the projection copies the appFields entry name, so that callers can skip
// work for data the projection leaves out. A projection of whole applications keeps everything.
func (p *Projection) Keeps(name string) bool {
	return p.whole || p.names[name]
}

// wholeApplication is the projection for requests that need whole applications.
var wholeApplication = &Projection{whole: true}

// Apply returns an application holding only the projection's fields of src.
func (p *Projection) Apply(src *v1alpha1.Application) v1alpha1.Application {
	if p.whole {
		return *src
	}
	var dst v1alpha1.Application
	for _, copyField := range p.copies {
		copyField(&dst, src)
	}
	return dst
}

// NewListProjection returns the projection for the "fields" value of a list request. The HTTP
// gateway writes only the appFields entries a selection resolves to, so the projection copies
// exactly those. Without a selection, and for an exclude selection, it keeps whole applications:
// the gateway's exclude filter keeps only appFields entries (#31204), and the server shouldn't
// bake that into its responses.
func NewListProjection(fieldsQuery string) *Projection {
	fields, exclude := parseFields(fieldsQuery)
	if fields == nil || exclude {
		return wholeApplication
	}
	specs := selectAppFields(fields, false)
	p := &Projection{copies: make([]func(dst, src *v1alpha1.Application), 0, len(specs)), names: make(map[string]bool, len(specs))}
	for _, spec := range specs {
		p.names[spec.field] = true
		copyField := spec.copy
		if spec.field == "status.operationState.operation.sync" {
			// The list gateway writes only a presence marker for this field (see its get), so
			// don't send the whole sync operation. The watch gateway keeps the real value.
			copyField = copySyncOperationMarker
		}
		p.copies = append(p.copies, copyField)
	}
	return p
}

// copySyncOperationMarker copies the presence marker the list gateway writes for
// status.operationState.operation.sync in place of the sync operation.
func copySyncOperationMarker(dst, src *v1alpha1.Application) {
	if src.Status.OperationState != nil && src.Status.OperationState.Operation.Sync != nil {
		operationStateOf(dst).Operation.Sync = &v1alpha1.SyncOperation{}
	}
}

// NewWatchProjection returns the projection for the "fields" value of a watch request.
//
// The gateway filters watch events generically: it keeps a value when its path or an ancestor's
// path is selected. The projection copies the appFields entries that hold the selected paths. It
// keeps whole applications when there is no selection, for an exclude selection, and when a
// selected path reaches data that no appFields entry covers.
//
// The gateway's filter also keeps a key whose path is a string prefix of a selected path without
// being its ancestor: selecting spec.sources also sends an empty spec.source. That is a bug in
// the filter, and the projection does not copy those values, so they are no longer sent.
func NewWatchProjection(fieldsQuery string) *Projection {
	fields, exclude := parseFields(fieldsQuery)
	if fields == nil || exclude {
		return wholeApplication
	}
	selected := make(map[string]bool)
	for field := range fields {
		if field == "result.type" {
			continue
		}
		path, ok := strings.CutPrefix(field, watchApplicationPrefix)
		if !ok || path == "" {
			return wholeApplication
		}
		// The entry that holds the path: the path itself, or its nearest ancestor in appFields.
		holder := ""
		for name := range appFields {
			if (path == name || strings.HasPrefix(path, name+".")) && len(name) > len(holder) {
				holder = name
			}
		}
		if holder == "" {
			return wholeApplication
		}
		selected[holder] = true
	}
	// The gateway skips an event whose selected fields equal the previous event's for the same
	// application name, so keep the name even when it isn't selected: without it every
	// application would share the empty name. The gateway still leaves it out of the response.
	selected["metadata.name"] = true
	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	// Copy ancestors before descendants: an ancestor's copy overwrites its descendants with the
	// same values, so the order only has to be deterministic.
	slices.Sort(names)
	p := &Projection{copies: make([]func(dst, src *v1alpha1.Application), 0, len(names)), names: selected}
	for _, name := range names {
		p.copies = append(p.copies, appFields[name].copy)
	}
	return p
}
