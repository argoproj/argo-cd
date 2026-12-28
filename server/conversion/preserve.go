package conversion

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// sharedSpecFields are the spec fields that have the same shape in v1alpha1 and v1beta1.
var sharedSpecFields = []string{"destination", "project", "ignoreDifferences", "info", "revisionHistoryLimit", "sourceHydrator"}

// sharedSyncPolicyFields are the spec.syncPolicy fields that have the same shape in v1alpha1 and v1beta1.
var sharedSyncPolicyFields = []string{"automated", "retry", "managedNamespaceMetadata", "manualDefaults"}

// preserveEmptySpecFields returns converted with the spec fields of raw put back that were lost by going through
// the Go types: omitempty drops explicitly empty values such as `valueFiles: []` or `skipCrds: false`.
//
// Every status write through v1beta1 makes the API server convert the stored object to v1beta1 and back, so a value
// lost here is removed from the stored spec without any client asking for it, and shows up as drift from git.
//
// emptySyncOptions restores an explicit `syncOptions: []`, which has no v1beta1 equivalent to copy it from.
func preserveEmptySpecFields(raw, converted []byte, emptySyncOptions bool) ([]byte, error) {
	var rawObj struct {
		Spec map[string]any `json:"spec"`
	}
	if err := unmarshalUseNumber(raw, &rawObj); err != nil {
		return nil, fmt.Errorf("failed to unmarshal original spec: %w", err)
	}
	var convertedObj map[string]json.RawMessage
	if err := json.Unmarshal(converted, &convertedObj); err != nil {
		return nil, fmt.Errorf("failed to unmarshal converted object: %w", err)
	}
	var spec map[string]any
	if err := unmarshalUseNumber(convertedObj["spec"], &spec); err != nil {
		return nil, fmt.Errorf("failed to unmarshal converted spec: %w", err)
	}

	changed := addMissingFields(spec, rawObj.Spec, sharedSpecFields)

	rawSyncPolicy, _ := rawObj.Spec["syncPolicy"].(map[string]any)
	if syncPolicy, ok := spec["syncPolicy"].(map[string]any); ok {
		changed = addMissingFields(syncPolicy, rawSyncPolicy, sharedSyncPolicyFields) || changed
		if _, exists := syncPolicy["syncOptions"]; emptySyncOptions && !exists {
			syncPolicy["syncOptions"] = []any{}
			changed = true
		}
	}

	changed = addMissingSourceFields(spec, rawObj.Spec) || changed

	if !changed {
		return converted, nil
	}
	specBytes, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal spec: %w", err)
	}
	convertedObj["spec"] = specBytes
	return json.Marshal(convertedObj)
}

// addMissingSourceFields pairs up the sources of both specs, whichever of `source` and `sources` each one uses.
func addMissingSourceFields(spec, rawSpec map[string]any) bool {
	rawSources, _ := rawSpec["sources"].([]any)
	if len(rawSources) == 0 {
		rawSource, ok := rawSpec["source"]
		if !ok {
			return false
		}
		rawSources = []any{rawSource}
	}

	changed := false
	if sources, ok := spec["sources"].([]any); ok && len(sources) == len(rawSources) {
		for i := range sources {
			changed = addMissingToSource(sources[i], rawSources[i]) || changed
		}
	}
	if source, ok := spec["source"]; ok {
		changed = addMissingToSource(source, rawSources[0]) || changed
	}
	return changed
}

func addMissingToSource(source, rawSource any) bool {
	dst, dstOK := source.(map[string]any)
	src, srcOK := rawSource.(map[string]any)
	if !dstOK || !srcOK {
		return false
	}
	fields := make([]string, 0, len(src))
	for field := range src {
		// Conversion assigns and removes names on purpose, see v1beta1.SourceNamesAnnotation.
		if field != "name" {
			fields = append(fields, field)
		}
	}
	return addMissingFields(dst, src, fields)
}

// addMissingFields copies the given fields from src to dst where dst lacks them, at any depth. It never changes a
// value that dst already has. It reports whether it added anything.
func addMissingFields(dst, src map[string]any, fields []string) bool {
	changed := false
	for _, field := range fields {
		srcValue, ok := src[field]
		if !ok {
			continue
		}
		dstValue, ok := dst[field]
		if !ok {
			dst[field] = srcValue
			changed = true
			continue
		}
		changed = addMissing(dstValue, srcValue) || changed
	}
	return changed
}

func addMissing(dst, src any) bool {
	switch src := src.(type) {
	case map[string]any:
		dst, ok := dst.(map[string]any)
		if !ok {
			return false
		}
		fields := make([]string, 0, len(src))
		for field := range src {
			fields = append(fields, field)
		}
		return addMissingFields(dst, src, fields)
	case []any:
		dst, ok := dst.([]any)
		if !ok || len(dst) != len(src) {
			return false
		}
		changed := false
		for i := range src {
			changed = addMissing(dst[i], src[i]) || changed
		}
		return changed
	}
	return false
}

// unmarshalUseNumber keeps numbers as written, since float64 cannot hold every int64.
func unmarshalUseNumber(data []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(v)
}
