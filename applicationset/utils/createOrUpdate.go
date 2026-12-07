package utils

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"

	log "github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/conversion"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	argov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	argodiff "github.com/argoproj/argo-cd/v3/util/argo/diff"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"
)

var appEquality = conversion.EqualitiesOrDie(
	func(a, b resource.Quantity) bool {
		// Ignore formatting, only care that numeric value stayed the same.
		// TODO: if we decide it's important, it should be safe to start comparing the format.
		//
		// Uninitialized quantities are equivalent to 0 quantities.
		return a.Cmp(b) == 0
	},
	func(a, b metav1.MicroTime) bool {
		return a.UTC().Equal(b.UTC())
	},
	func(a, b metav1.Time) bool {
		return a.UTC().Equal(b.UTC())
	},
	func(a, b labels.Selector) bool {
		return a.String() == b.String()
	},
	func(a, b fields.Selector) bool {
		return a.String() == b.String()
	},
	func(a, b argov1alpha1.ApplicationDestination) bool {
		return a.Namespace == b.Namespace && a.Name == b.Name && a.Server == b.Server
	},
)

// BuildIgnoreDiffConfig constructs a DiffConfig from the ApplicationSet's ignoreDifferences rules.
// Returns nil when ignoreDifferences is empty.
func BuildIgnoreDiffConfig(ignoreDifferences argov1alpha1.ApplicationSetIgnoreDifferences, ignoreNormalizerOpts normalizers.IgnoreNormalizerOpts) (argodiff.DiffConfig, error) {
	if len(ignoreDifferences) == 0 {
		return nil, nil
	}
	return argodiff.NewDiffConfigBuilder().
		WithDiffSettings(ignoreDifferences.ToApplicationIgnoreDifferences(), nil, false, ignoreNormalizerOpts).
		WithNoCache().
		Build()
}

// SpecsEquivalent reports whether the desired Application spec matches the live one, applying the
// same normalization and ignoreApplicationDifferences rules CreateOrUpdate applies before deciding
// whether to Patch. Callers asking "has the spec changed?" must use this rather than comparing specs
// directly: a difference the write path would not act on leaves the Application uncorrected and still
// reported as pending on every reconcile.
//
// Scoped to the spec. CreateOrUpdate compares whole objects, so a metadata-only change is patched
// without being reported here; that direction cannot loop.
//
// Both specs are normalized here, unlike in CreateOrUpdate whose caller normalizes the generated spec
// first. Order matters: an ignore rule selecting on a normalized value only matches once the defaults
// are in place.
func SpecsEquivalent(diffConfig argodiff.DiffConfig, live, desired *argov1alpha1.Application) (bool, error) {
	normalizedLive := live.DeepCopy()
	normalizedDesired := desired.DeepCopy()

	normalizedLive.Spec = *argo.NormalizeApplicationSpec(&normalizedLive.Spec)
	normalizedDesired.Spec = *argo.NormalizeApplicationSpec(&normalizedDesired.Spec)

	if err := applyIgnoreDifferences(diffConfig, normalizedLive, normalizedDesired); err != nil {
		return false, fmt.Errorf("failed to apply ignore differences: %w", err)
	}

	return appEquality.DeepEqual(normalizedLive.Spec, normalizedDesired.Spec), nil
}

// CreateOrUpdate overrides "sigs.k8s.io/controller-runtime" function
// in sigs.k8s.io/controller-runtime/pkg/controller/controllerutil/controllerutil.go
// to add equality for argov1alpha1.ApplicationDestination
// argov1alpha1.ApplicationDestination has a private variable, so the default
// implementation fails to compare it.
//
// CreateOrUpdate creates or updates the given object in the Kubernetes
// cluster. The object's desired state must be reconciled with the existing
// state inside the passed in callback MutateFn.
//
// diffConfig must be built once per reconcile cycle via BuildIgnoreDiffConfig and may be nil
// when there are no ignoreDifferences rules. obj.Spec must already be normalized by the caller
// via NormalizeApplicationSpec before this function is called; the live object fetched from the
// cluster is normalized internally.
//
// The MutateFn is called regardless of creating or updating an object.
//
// It returns the executed operation and an error.
func CreateOrUpdate(ctx context.Context, logCtx *log.Entry, c client.Client, diffConfig argodiff.DiffConfig, obj *argov1alpha1.Application, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	key := client.ObjectKeyFromObject(obj)
	if err := c.Get(ctx, key, obj); err != nil {
		if !errors.IsNotFound(err) {
			return controllerutil.OperationResultNone, err
		}
		if err := mutate(f, key, obj); err != nil {
			return controllerutil.OperationResultNone, err
		}
		if err := c.Create(ctx, obj); err != nil {
			return controllerutil.OperationResultNone, err
		}
		return controllerutil.OperationResultCreated, nil
	}

	originalLive := obj.DeepCopy()
	normalizedLive := obj.DeepCopy()

	// Mutate the live object to match the desired state.
	if err := mutate(f, key, obj); err != nil {
		return controllerutil.OperationResultNone, err
	}

	// Normalize the live spec to avoid spurious diffs from unimportant differences (e.g. nil vs
	// empty SyncPolicy). obj.Spec is already normalized by the caller; only the live side needs it.
	normalizedLive.Spec = *argo.NormalizeApplicationSpec(&normalizedLive.Spec)

	if diffConfig == nil {
		// Note: if the informer cache holds a stale entry for an application that no longer exists on
		// the API server, DeepEqual may match against that stale entry and we skip Patch here. The
		// eviction in cacheSyncingClient only runs on NotFound from a write operation, so this edge
		// case is not covered and relies on Kubernetes propagating the delete event to the informer.
		if appEquality.DeepEqual(normalizedLive, obj) {
			return controllerutil.OperationResultNone, nil
		}

		patch := client.MergeFrom(normalizedLive)
		if log.IsLevelEnabled(log.DebugLevel) {
			LogPatch(logCtx, patch, obj)
		}
		if err := c.Patch(ctx, obj, patch); err != nil {
			return controllerutil.OperationResultNone, err
		}
		return controllerutil.OperationResultUpdated, nil
	}

	desired := obj.DeepCopy()

	// Apply ignoreApplicationDifferences rules to remove ignored fields from copies of both live and
	// desired state so ignored-only differences do not trigger a Patch.
	strippedLive := normalizedLive.DeepCopy()
	strippedDesired := desired.DeepCopy()
	normCtx, err := applyIgnoreDifferencesWithContext(diffConfig, strippedLive, strippedDesired)
	if err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("failed to apply ignore differences: %w", err)
	}

	// Note: if the informer cache holds a stale entry for an application that no longer exists on
	// the API server, DeepEqual may match against that stale entry and we skip Patch here. The
	// eviction in cacheSyncingClient only runs on NotFound from a write operation, so this edge
	// case is not covered and relies on Kubernetes propagating the delete event to the informer.
	if appEquality.DeepEqual(strippedLive, strippedDesired) {
		// Preserve historical out-parameter semantics on no-op reconciles.
		strippedDesired.DeepCopyInto(obj)
		return controllerutil.OperationResultNone, nil
	}

	// Reconstruct the full target Application by combining desired's non-ignored changes with live's
	// ignored values (and keeping desired's fields on newly added array elements). Generating an RFC 7396
	// Merge Patch directly from stripped objects would replace whole JSON arrays (such as spec.sources[]
	// or spec.source.helm.parameters[]) with stripped elements, erasing ignored fields inside those arrays.
	mergedApp, err := buildMergedApplication(originalLive, desired, diffConfig, normCtx)
	if err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("failed to merge ignored differences: %w", err)
	}
	mergedApp.DeepCopyInto(obj)

	patch := client.MergeFrom(originalLive)
	if log.IsLevelEnabled(log.DebugLevel) {
		LogPatch(logCtx, patch, obj)
	}
	if err := c.Patch(ctx, obj, patch); err != nil {
		return controllerutil.OperationResultNone, err
	}
	return controllerutil.OperationResultUpdated, nil
}

func LogPatch(logCtx *log.Entry, patch client.Patch, obj *argov1alpha1.Application) {
	patchBytes, err := patch.Data(obj)
	if err != nil {
		logCtx.Errorf("failed to generate patch: %v", err)
	}
	// Get the patch as a plain object so it is easier to work with in json logs.
	var patchObj map[string]any
	err = json.Unmarshal(patchBytes, &patchObj)
	if err != nil {
		logCtx.Errorf("failed to unmarshal patch: %v", err)
	}
	logCtx.WithField("patch", patchObj).Debug("patching application")
}

// mutate wraps a MutateFn and applies validation to its result
func mutate(f controllerutil.MutateFn, key client.ObjectKey, obj client.Object) error {
	if err := f(); err != nil {
		return fmt.Errorf("error while wrapping using MutateFn: %w", err)
	}
	if newKey := client.ObjectKeyFromObject(obj); key != newKey {
		return stderrors.New("MutateFn cannot mutate object name and/or object namespace")
	}
	return nil
}

// applyIgnoreDifferences applies the ignore differences rules to the found application. It modifies the applications in place.
// diffConfig may be nil, in which case this is a no-op.
func applyIgnoreDifferences(diffConfig argodiff.DiffConfig, found *argov1alpha1.Application, generatedApp *argov1alpha1.Application) error {
	_, err := applyIgnoreDifferencesWithContext(diffConfig, found, generatedApp)
	return err
}

func applyIgnoreDifferencesWithContext(diffConfig argodiff.DiffConfig, found *argov1alpha1.Application, generatedApp *argov1alpha1.Application) (*ignoreDiffNormContext, error) {
	if diffConfig == nil {
		return nil, nil
	}

	generatedAppCopy := generatedApp.DeepCopy()
	foundTypeMeta := found.TypeMeta

	// diffConfig's rules are scoped to Group=argoproj.io, Kind=Application, but appToUnstructured goes
	// through runtime.DefaultUnstructuredConverter, which does not populate apiVersion/kind -- and the
	// live object arrives decoded from the API server while the generated one is built in Go with no
	// TypeMeta. Without stamping the GVK the rules match one side only, so an ignored field is
	// neutralised there and left intact on the other, and the two can never compare equal.
	foundForDiff := found.DeepCopy()
	foundForDiff.SetGroupVersionKind(argov1alpha1.ApplicationSchemaGroupVersionKind)
	generatedForDiff := generatedApp.DeepCopy()
	generatedForDiff.SetGroupVersionKind(argov1alpha1.ApplicationSchemaGroupVersionKind)

	unstructuredFound, err := appToUnstructured(foundForDiff)
	if err != nil {
		return nil, fmt.Errorf("failed to convert found application to unstructured: %w", err)
	}
	unstructuredGenerated, err := appToUnstructured(generatedForDiff)
	if err != nil {
		return nil, fmt.Errorf("failed to convert generated application to unstructured: %w", err)
	}
	result, err := argodiff.Normalize([]*unstructured.Unstructured{unstructuredFound}, []*unstructured.Unstructured{unstructuredGenerated}, diffConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to normalize application spec: %w", err)
	}
	if len(result.Lives) != 1 {
		return nil, fmt.Errorf("expected 1 normalized application, got %d", len(result.Lives))
	}
	if len(result.Targets) != 1 {
		return nil, fmt.Errorf("expected 1 normalized application, got %d", len(result.Targets))
	}
	// Collapse empty parent maps (such as inside Helm valuesObject) that were created solely by
	// stripping ignored children, without affecting explicitly configured empty maps.
	prunedLiveMap, prunedDesiredMap, err := pruneStripEmptiedMapsForComparison(
		unstructuredFound.Object,
		result.Lives[0].Object,
		unstructuredGenerated.Object,
		result.Targets[0].Object,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to prune strip-emptied maps: %w", err)
	}
	foundJSONNormalized, err := json.Marshal(prunedLiveMap)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal normalized app to json: %w", err)
	}
	foundNormalized := &argov1alpha1.Application{}
	err = json.Unmarshal(foundJSONNormalized, &foundNormalized)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal normalized app to json: %w", err)
	}
	foundNormalized.DeepCopyInto(found)
	found.TypeMeta = foundTypeMeta
	generatedJSONNormalized, err := json.Marshal(prunedDesiredMap)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal normalized app to json: %w", err)
	}
	generatedAppNormalized := &argov1alpha1.Application{}
	err = json.Unmarshal(generatedJSONNormalized, &generatedAppNormalized)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal normalized app json to structured app: %w", err)
	}
	generatedAppNormalized.DeepCopyInto(generatedApp)
	// Prohibit jq queries from mutating silly things.
	generatedApp.TypeMeta = generatedAppCopy.TypeMeta
	generatedApp.Name = generatedAppCopy.Name
	generatedApp.Namespace = generatedAppCopy.Namespace
	generatedApp.Operation = generatedAppCopy.Operation

	// Removing an ignored field can leave its parent as an empty-but-present struct (e.g.
	// kustomize.images gone but kustomize: {} remains) that the caller's pre-normalization pass had
	// no reason to nil out, since the field was populated at the time. Re-normalize both sides now so
	// such leftovers collapse to nil the same way they would if the field had never been set, and
	// don't show up as a spurious diff.
	found.Spec = *argo.NormalizeApplicationSpec(&found.Spec)
	generatedApp.Spec = *argo.NormalizeApplicationSpec(&generatedApp.Spec)

	return &ignoreDiffNormContext{
		live:            unstructuredFound,
		strippedLive:    result.Lives[0],
		desired:         unstructuredGenerated,
		strippedDesired: result.Targets[0],
	}, nil
}

func appToUnstructured(app client.Object) (*unstructured.Unstructured, error) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(app)
	if err != nil {
		return nil, fmt.Errorf("failed to convert app object to unstructured: %w", err)
	}
	return &unstructured.Unstructured{Object: u}, nil
}
