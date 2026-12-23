// Command ui-models prints an OpenAPI document with the API types that the UI uses, for openapi-typescript.
// Use `make uimodels` to run both.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	"k8s.io/kube-openapi/pkg/common"
	"k8s.io/kube-openapi/pkg/util"
	"k8s.io/kube-openapi/pkg/validation/spec"
	kubernetes "k8s.io/kubernetes/pkg/generated/openapi"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

const (
	apiPackage = "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1."
	refPrefix  = "#/components/schemas/"
)

// roots are the types that the UI gets from the API. The types that they refer to are included too.
var roots = []string{
	"Application", "ApplicationSet", "ApplicationTree", "ApplicationWatchEvent", "AppProject", "ChartDetails", "Cluster",
	"RepoCreds", "Repository", "RepositoryCertificate", "ResourceAction", "ResourceDiff", "RevisionMetadata",
}

var (
	healthStatuses = values(health.HealthStatusUnknown, health.HealthStatusProgressing, health.HealthStatusHealthy,
		health.HealthStatusSuspended, health.HealthStatusDegraded, health.HealthStatusMissing)
	operationPhases = values(synccommon.OperationRunning, synccommon.OperationTerminating, synccommon.OperationFailed,
		synccommon.OperationError, synccommon.OperationSucceeded)
	sourceTypes = values(v1alpha1.ApplicationSourceTypeHelm, v1alpha1.ApplicationSourceTypeKustomize,
		v1alpha1.ApplicationSourceTypeDirectory, v1alpha1.ApplicationSourceTypePlugin)
	syncStatuses = values(v1alpha1.SyncStatusCodeUnknown, v1alpha1.SyncStatusCodeSynced, v1alpha1.SyncStatusCodeOutOfSync)
)

// enums lists the values of fields whose Go type has no +enum marker, which openapi-gen needs to find them.
// Remove an entry when its type gets the marker.
var enums = map[string][]any{
	"AppHealthStatus.status":        healthStatuses,
	"ApplicationStatus.sourceType":  sourceTypes,
	"ApplicationStatus.sourceTypes": sourceTypes,
	"HealthStatus.status":           healthStatuses,
	// HydrateOperationPhaseUnknown is only used in metrics.
	"HydrateOperation.phase": values(v1alpha1.HydrateOperationPhaseHydrating, v1alpha1.HydrateOperationPhaseFailed,
		v1alpha1.HydrateOperationPhaseHydrated),
	"OperationState.phase":     operationPhases,
	"ResourceResult.hookPhase": operationPhases,
	"ResourceResult.hookType": values(synccommon.HookTypePreSync, synccommon.HookTypeSync, synccommon.HookTypePostSync,
		synccommon.HookTypeSyncFail, synccommon.HookTypeSkip),
	"ResourceResult.status": values(synccommon.ResultCodeSynced, synccommon.ResultCodeSyncFailed, synccommon.ResultCodePruned,
		synccommon.ResultCodePruneSkipped),
	"ResourceStatus.status": syncStatuses,
	"SyncStatus.status":     syncStatuses,
}

func main() {
	schemas, err := collect(definitions(), roots)
	if err == nil {
		err = addEnums(schemas, enums)
	}
	if err != nil {
		log.Fatal(err)
	}
	document := map[string]any{
		"openapi":    "3.0.0",
		"info":       map[string]any{"title": "Argo CD UI models", "version": "v1alpha1"},
		"paths":      map[string]any{},
		"components": map[string]any{"schemas": schemas},
	}
	if err := json.NewEncoder(os.Stdout).Encode(document); err != nil {
		log.Fatal(err)
	}
}

func values[T ~string](constants ...T) []any {
	out := make([]any, len(constants))
	for i, c := range constants {
		out[i] = string(c)
	}
	return out
}

// definitions returns the definitions of the Argo CD and Kubernetes types by their model names.
func definitions() map[string]common.OpenAPIDefinition {
	ref := func(name string) spec.Ref { return spec.MustCreateRef(refPrefix + shortName(name)) }
	all := map[string]common.OpenAPIDefinition{}
	for _, source := range []map[string]common.OpenAPIDefinition{kubernetes.GetOpenAPIDefinitions(ref), v1alpha1.GetOpenAPIDefinitions(ref)} {
		for name, definition := range source {
			all[modelName(name)] = definition
		}
	}
	return all
}

// modelName returns the name that Kubernetes uses for a type, such as io.k8s.api.core.v1.Pod. The definitions of
// Argo CD's types have Go import paths, such as k8s.io/api/core/v1.Pod.
func modelName(name string) string {
	if strings.Contains(name, "/") {
		return util.ToRESTFriendlyName(name)
	}
	return name
}

func shortName(name string) string {
	return name[strings.LastIndex(name, ".")+1:]
}

// collect returns the schemas of the root types and of all types that they refer to, by their short names.
func collect(all map[string]common.OpenAPIDefinition, roots []string) (map[string]spec.Schema, error) {
	schemas := map[string]spec.Schema{}
	fullNames := map[string]string{}
	var add func(name string) error
	add = func(name string) error {
		short := shortName(name)
		if other, ok := fullNames[short]; ok {
			if other != name {
				return fmt.Errorf("%s and %s have the same short name", other, name)
			}
			return nil
		}
		definition, ok := all[name]
		if !ok {
			return fmt.Errorf("no OpenAPI definition for %s", name)
		}
		fullNames[short] = name
		schemas[short] = definition.Schema
		for _, dependency := range definition.Dependencies {
			if err := add(modelName(dependency)); err != nil {
				return err
			}
		}
		return nil
	}
	for _, root := range roots {
		if err := add(modelName(apiPackage + root)); err != nil {
			return nil, err
		}
	}
	return schemas, nil
}

// addEnums sets the values of fields, or of the items of array fields. It fails for entries that are not needed, so
// that they don't outlive the field or a +enum marker.
func addEnums(schemas map[string]spec.Schema, enums map[string][]any) error {
	for field, values := range enums {
		typeName, name, _ := strings.Cut(field, ".")
		property, ok := schemas[typeName].Properties[name]
		if !ok {
			return fmt.Errorf("enums has an entry for %s, which does not exist", field)
		}
		target := &property
		if property.Items != nil {
			target = property.Items.Schema
		}
		if len(target.Enum) > 0 {
			return fmt.Errorf("%s already has enum values: remove its entry from enums", field)
		}
		target.Enum = values
		schemas[typeName].Properties[name] = property
	}
	return nil
}
