package syncwindow

import (
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	listers "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
)

// ErrUnresolvedRef marks a ref that could not be resolved. Such a ref blocks syncs for its tier.
var ErrUnresolvedRef = errors.New("unresolved sync window ref")

// Resolver resolves SyncWindowRef references into concrete SyncWindow objects
// that can be evaluated by the existing sync window logic.
type Resolver struct {
	lister    listers.SyncWindowLister
	namespace string
}

// NewResolver creates a new Resolver with the given lister and namespace.
func NewResolver(lister listers.SyncWindowLister, namespace string) *Resolver {
	return &Resolver{
		lister:    lister,
		namespace: namespace,
	}
}

// ResolveProjectRefs resolves SyncWindowProjectRef entries from an AppProject into SyncWindow objects.
// The returned windows incorporate any application/namespace/cluster filters from the project ref.
//
// If one ref cannot be resolved, resolution continues with the remaining refs and the
// successfully-resolved windows are still returned, alongside a joined error covering the failures.
//
// The failing ref contributes no windows and is reported as ErrUnresolvedRef.
func (r *Resolver) ResolveProjectRefs(refs []v1alpha1.SyncWindowProjectRef) (v1alpha1.SyncWindows, error) {
	var result v1alpha1.SyncWindows
	var errs []error
	for _, ref := range refs {
		// Project refs are admin-owned and always resolved from the control-plane namespace.
		resources, err := r.resolveRef(ref.Ref, r.namespace)
		if err != nil {
			errs = append(errs, fmt.Errorf("%w in project: %w", ErrUnresolvedRef, err))
			continue
		}
		for _, res := range resources {
			for i := range res.Spec.Windows {
				def := &res.Spec.Windows[i]
				sw := definitionToSyncWindow(def)
				if err := validateDefinition(res, i, sw); err != nil {
					errs = append(errs, err)
				}
				// If the project ref specifies filters, override the ones from the definition
				if len(ref.Applications) > 0 {
					sw.Applications = ref.Applications
				}
				if len(ref.Namespaces) > 0 {
					sw.Namespaces = ref.Namespaces
				}
				if len(ref.Clusters) > 0 {
					sw.Clusters = ref.Clusters
				}
				result = append(result, sw)
			}
		}
	}
	return result, errors.Join(errs...)
}

// ResolveAppRefs resolves SyncWindowRef entries from an Application into SyncWindow objects.
// The returned windows have their application/namespace/cluster filters cleared since
// they apply directly to the referencing application.
//
// App refs are self-service: they are resolved from the application's own namespace so that,
// with the "apps in any namespace" feature, users can define SyncWindow objects alongside their
// Applications without needing write access to the control-plane namespace. When apps in any
// namespace is not enabled, the app namespace equals the control-plane namespace.
//
// If one ref cannot be resolved, resolution continues with the remaining refs and the
// successfully-resolved windows are still returned. The failing ref is reported as ErrUnresolvedRef.
func (r *Resolver) ResolveAppRefs(refs []v1alpha1.SyncWindowRef, namespace string) (v1alpha1.SyncWindows, error) {
	var result v1alpha1.SyncWindows
	var errs []error
	for _, ref := range refs {
		resources, err := r.resolveRef(ref, namespace)
		if err != nil {
			errs = append(errs, fmt.Errorf("%w in application: %w", ErrUnresolvedRef, err))
			continue
		}
		for _, res := range resources {
			for i := range res.Spec.Windows {
				def := &res.Spec.Windows[i]
				sw := definitionToSyncWindow(def)
				if err := validateDefinition(res, i, sw); err != nil {
					errs = append(errs, err)
				}
				// Clear filters - when referenced from an app, the window applies directly
				sw.Applications = nil
				sw.Namespaces = nil
				sw.Clusters = nil
				result = append(result, sw)
			}
		}
	}
	return result, errors.Join(errs...)
}

// resolveRef resolves a single SyncWindowRef to a list of SyncWindow objects from the given namespace.
func (r *Resolver) resolveRef(ref v1alpha1.SyncWindowRef, namespace string) ([]*v1alpha1.SyncWindow, error) {
	if r.lister == nil {
		return nil, nil
	}
	if ref.Name != "" && ref.Selector != nil {
		return nil, errors.New("sync window ref cannot specify both name and selector")
	}
	if ref.Name != "" {
		sw, err := r.lister.SyncWindows(namespace).Get(ref.Name)
		if err != nil {
			return nil, fmt.Errorf("sync window resource %q not found: %w", ref.Name, err)
		}
		return []*v1alpha1.SyncWindow{sw}, nil
	}
	if ref.Selector != nil {
		if len(ref.Selector.MatchLabels) == 0 && len(ref.Selector.MatchExpressions) == 0 {
			return nil, errors.New("sync window ref selector must not be empty")
		}
		selector, err := convertLabelSelector(ref.Selector)
		if err != nil {
			return nil, fmt.Errorf("invalid label selector: %w", err)
		}
		return r.lister.SyncWindows(namespace).List(selector)
	}
	return nil, errors.New("sync window ref must specify either name or selector")
}

// convertLabelSelector converts a metav1.LabelSelector to a labels.Selector.
func convertLabelSelector(ls *metav1.LabelSelector) (labels.Selector, error) {
	return metav1.LabelSelectorAsSelector(ls)
}

// validateDefinition reports an invalid window. The window is still returned so it keeps blocking syncs.
func validateDefinition(res *v1alpha1.SyncWindow, index int, sw *v1alpha1.InlineSyncWindow) error {
	// Validate on a copy because it defaults the time zone in place.
	candidate := *sw
	if err := candidate.Validate(); err != nil {
		return fmt.Errorf("sync window %s/%s windows[%d] is invalid and blocks syncs: %w", res.Namespace, res.Name, index, err)
	}
	return nil
}

// definitionToSyncWindow converts a SyncWindowDefinition from a CRD into the existing InlineSyncWindow type.
func definitionToSyncWindow(def *v1alpha1.SyncWindowDefinition) *v1alpha1.InlineSyncWindow {
	return &v1alpha1.InlineSyncWindow{
		Kind:           def.Kind,
		Schedule:       def.Schedule,
		Duration:       def.Duration,
		Applications:   def.Applications,
		Namespaces:     def.Namespaces,
		Clusters:       def.Clusters,
		ManualSync:     def.ManualSync,
		TimeZone:       def.TimeZone,
		UseAndOperator: def.UseAndOperator,
		Description:    def.Description,
		SyncOverrun:    def.SyncOverrun,
	}
}
