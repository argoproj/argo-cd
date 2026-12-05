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
	copies []func(dst, src *v1alpha1.Application)
	// names holds the appFields entries the projection copies.
	names map[string]bool
}

// Keeps reports whether the projection copies the appFields entry name, so that callers can skip
// work for data the projection leaves out. A nil projection keeps everything.
func (p *Projection) Keeps(name string) bool {
	return p == nil || p.names[name]
}

// Apply returns an application holding only the projection's fields of src.
func (p *Projection) Apply(src *v1alpha1.Application) v1alpha1.Application {
	var dst v1alpha1.Application
	for _, copyField := range p.copies {
		copyField(&dst, src)
	}
	return dst
}

// NewListProjection returns the projection for the "fields" value of a list request, or nil when
// the request needs whole applications. The HTTP gateway writes only the appFields entries a
// selection resolves to, so the projection copies exactly those.
func NewListProjection(fieldsQuery string) *Projection {
	fields, exclude := parseFields(fieldsQuery)
	if fields == nil {
		return nil
	}
	specs := selectAppFields(fields, exclude)
	p := &Projection{copies: make([]func(dst, src *v1alpha1.Application), 0, len(specs)), names: make(map[string]bool, len(specs))}
	for _, spec := range specs {
		p.copies = append(p.copies, spec.copy)
		p.names[spec.field] = true
	}
	return p
}

// NewWatchProjection returns the projection for the "fields" value of a watch request, or nil when
// the request needs whole applications.
//
// The gateway filters watch events generically: it keeps a value when its path is selected, when
// an ancestor's path is selected, or when its path is a string prefix of a selected path (so
// selecting metadata.namespace also keeps metadata.name). The projection copies every appFields
// entry that filter could keep. It returns nil for an exclude selection, and when a selected path
// reaches data that no appFields entry covers.
func NewWatchProjection(fieldsQuery string) *Projection {
	fields, exclude := parseFields(fieldsQuery)
	if fields == nil || exclude {
		return nil
	}
	selected := make(map[string]bool)
	for field := range fields {
		if field == "result.type" {
			continue
		}
		path, ok := strings.CutPrefix(field, watchApplicationPrefix)
		if !ok || path == "" {
			return nil
		}
		// The entry that holds the path: the path itself, or its nearest ancestor in appFields.
		holder := ""
		for name := range appFields {
			if (path == name || strings.HasPrefix(path, name+".")) && len(name) > len(holder) {
				holder = name
			}
			// An entry whose name is a string prefix of the path without being its ancestor,
			// such as metadata.name for metadata.namespace, is also kept by the filter.
			if strings.HasPrefix(path, name) && path != name && !strings.HasPrefix(path, name+".") {
				selected[name] = true
			}
		}
		if holder == "" {
			return nil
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
