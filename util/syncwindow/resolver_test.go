package syncwindow

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	listers "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
)

func newFakeLister(objects ...*v1alpha1.SyncWindow) listers.SyncWindowLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, obj := range objects {
		_ = indexer.Add(obj)
	}
	return listers.NewSyncWindowLister(indexer)
}

func newSyncWindow(name, namespace string, labels map[string]string, windows []v1alpha1.SyncWindowDefinition) *v1alpha1.SyncWindow {
	return &v1alpha1.SyncWindow{
		APIVersion: "argoproj.io/v1alpha1",
		Kind:       "SyncWindow",
		Name:       name,
		Namespace:  namespace,
		Labels:     labels,
		Spec: v1alpha1.SyncWindowSpec{
			Windows: windows,
		},
	}
}

func TestResolveProjectRefs_ByName(t *testing.T) {
	sw := newSyncWindow("my-window", "argocd", nil, []v1alpha1.SyncWindowDefinition{
		{
			Kind:         "allow",
			Schedule:     "0 0 * * *",
			Duration:     "1h",
			Applications: []string{"*-prod"},
		},
	})

	lister := newFakeLister(sw)
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{
			Ref: v1alpha1.SyncWindowRef{Name: "my-window"},
		},
	}

	windows, err := resolver.ResolveProjectRefs(refs)
	require.NoError(t, err)
	assert.Len(t, windows, 1)
	assert.Equal(t, "allow", windows[0].Kind)
	assert.Equal(t, "0 0 * * *", windows[0].Schedule)
	assert.Equal(t, "1h", windows[0].Duration)
	assert.Equal(t, []string{"*-prod"}, windows[0].Applications)
}

func TestResolveProjectRefs_WithOverrides(t *testing.T) {
	sw := newSyncWindow("my-window", "argocd", nil, []v1alpha1.SyncWindowDefinition{
		{
			Kind:         "deny",
			Schedule:     "0 22 * * *",
			Duration:     "2h",
			Applications: []string{"*"},
			Namespaces:   []string{"default"},
		},
	})

	lister := newFakeLister(sw)
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{
			Ref:          v1alpha1.SyncWindowRef{Name: "my-window"},
			Applications: []string{"prod-*"},
			Clusters:     []string{"cluster1"},
		},
	}

	windows, err := resolver.ResolveProjectRefs(refs)
	require.NoError(t, err)
	assert.Len(t, windows, 1)
	assert.Equal(t, "deny", windows[0].Kind)
	assert.Equal(t, []string{"prod-*"}, windows[0].Applications)
	assert.Equal(t, []string{"cluster1"}, windows[0].Clusters)
	// Namespaces not overridden, so keeps the original
	assert.Equal(t, []string{"default"}, windows[0].Namespaces)
}

func TestResolveProjectRefs_BySelector(t *testing.T) {
	sw1 := newSyncWindow("window-1", "argocd", map[string]string{"env": "prod"}, []v1alpha1.SyncWindowDefinition{
		{Kind: "allow", Schedule: "0 0 * * *", Duration: "1h"},
	})
	sw2 := newSyncWindow("window-2", "argocd", map[string]string{"env": "prod"}, []v1alpha1.SyncWindowDefinition{
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "2h"},
	})
	sw3 := newSyncWindow("window-3", "argocd", map[string]string{"env": "dev"}, []v1alpha1.SyncWindowDefinition{
		{Kind: "allow", Schedule: "0 6 * * *", Duration: "12h"},
	})

	lister := newFakeLister(sw1, sw2, sw3)
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{
			Ref: v1alpha1.SyncWindowRef{
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"env": "prod"},
				},
			},
		},
	}

	windows, err := resolver.ResolveProjectRefs(refs)
	require.NoError(t, err)
	assert.Len(t, windows, 2)
}

func TestResolveAppRefs_ClearsFilters(t *testing.T) {
	sw := newSyncWindow("my-window", "argocd", nil, []v1alpha1.SyncWindowDefinition{
		{
			Kind:         "allow",
			Schedule:     "0 0 * * *",
			Duration:     "1h",
			Applications: []string{"*-prod"},
			Namespaces:   []string{"default"},
			Clusters:     []string{"cluster1"},
		},
	})

	lister := newFakeLister(sw)
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowRef{
		{Name: "my-window"},
	}

	windows, err := resolver.ResolveAppRefs(refs, "argocd")
	require.NoError(t, err)
	assert.Len(t, windows, 1)
	assert.Equal(t, "allow", windows[0].Kind)
	// Filters should be cleared for app-level refs
	assert.Nil(t, windows[0].Applications)
	assert.Nil(t, windows[0].Namespaces)
	assert.Nil(t, windows[0].Clusters)
}

// TestResolveAppRefs_ResolvesFromAppNamespace verifies that app-level refs are resolved from the
// application's own namespace (self-service, "apps in any namespace"), not the control-plane namespace.
func TestResolveAppRefs_ResolvesFromAppNamespace(t *testing.T) {
	// A SyncWindow named "team-window" exists in the team's namespace, not in "argocd".
	sw := newSyncWindow("team-window", "team-a", nil, []v1alpha1.SyncWindowDefinition{
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "2h"},
	})

	lister := newFakeLister(sw)
	// Resolver's control-plane namespace is "argocd".
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowRef{
		{Name: "team-window"},
	}

	// Resolving from the app's namespace finds it.
	windows, err := resolver.ResolveAppRefs(refs, "team-a")
	require.NoError(t, err)
	require.Len(t, windows, 1)
	assert.Equal(t, "deny", windows[0].Kind)

	// Resolving from the control-plane namespace does not find it.
	windows, err = resolver.ResolveAppRefs(refs, "argocd")
	require.Error(t, err)
	assert.Empty(t, windows)
}

// TestResolveProjectRefs_IgnoresAppNamespace verifies that project-level refs are always resolved
// from the control-plane namespace (admin-owned), regardless of any application namespace.
func TestResolveProjectRefs_IgnoresAppNamespace(t *testing.T) {
	// A SyncWindow with the same name exists in both a team namespace and the control-plane namespace.
	teamSW := newSyncWindow("shared", "team-a", nil, []v1alpha1.SyncWindowDefinition{
		{Kind: "allow", Schedule: "0 0 * * *", Duration: "1h"},
	})
	cpSW := newSyncWindow("shared", "argocd", nil, []v1alpha1.SyncWindowDefinition{
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "2h"},
	})

	lister := newFakeLister(teamSW, cpSW)
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{Ref: v1alpha1.SyncWindowRef{Name: "shared"}},
	}

	windows, err := resolver.ResolveProjectRefs(refs)
	require.NoError(t, err)
	require.Len(t, windows, 1)
	// The control-plane copy (deny) must win; the team-namespace copy must be ignored.
	assert.Equal(t, "deny", windows[0].Kind)
}

func TestResolveRef_NotFound(t *testing.T) {
	lister := newFakeLister()
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{Ref: v1alpha1.SyncWindowRef{Name: "nonexistent"}},
	}

	windows, err := resolver.ResolveProjectRefs(refs)
	require.Error(t, err)
	assert.Empty(t, windows)
}

// TestResolveProjectRefs_BadRefDoesNotDropValidWindows verifies that a bad ref does not
// silently discard windows resolved from earlier valid refs.  A deny window from a valid ref must
// still be returned alongside the error so callers can enforce it.
func TestResolveProjectRefs_BadRefDoesNotDropValidWindows(t *testing.T) {
	sw := newSyncWindow("valid-window", "argocd", nil, []v1alpha1.SyncWindowDefinition{
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "2h"},
	})

	lister := newFakeLister(sw)
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{Ref: v1alpha1.SyncWindowRef{Name: "valid-window"}},
		{Ref: v1alpha1.SyncWindowRef{Name: "nonexistent"}},
	}

	windows, err := resolver.ResolveProjectRefs(refs)
	require.ErrorIs(t, err, ErrUnresolvedRef)
	assert.Contains(t, err.Error(), "nonexistent")
	// The deny window from the valid ref must still be present.
	require.Len(t, windows, 1)
	assert.Equal(t, "deny", windows[0].Kind)
}

// TestResolveAppRefs_BadRefDoesNotDropValidWindows is the application-ref equivalent of the above.
func TestResolveAppRefs_BadRefDoesNotDropValidWindows(t *testing.T) {
	sw := newSyncWindow("valid-window", "argocd", nil, []v1alpha1.SyncWindowDefinition{
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "2h"},
	})

	lister := newFakeLister(sw)
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowRef{
		{Name: "valid-window"},
		{Name: "nonexistent"},
	}

	windows, err := resolver.ResolveAppRefs(refs, "argocd")
	require.ErrorIs(t, err, ErrUnresolvedRef)
	assert.Contains(t, err.Error(), "nonexistent")
	// The deny window from the valid ref must still be present.
	require.Len(t, windows, 1)
	assert.Equal(t, "deny", windows[0].Kind)
}

func TestResolveRefs_InvalidWindowIsReportedAndKept(t *testing.T) {
	sw := newSyncWindow("broken", "argocd", nil, []v1alpha1.SyncWindowDefinition{
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "2h"},
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "tomorrow"},
		{Kind: "deny", Schedule: "not a cron", Duration: "1h"},
	})
	resolver := NewResolver(newFakeLister(sw), "argocd")

	t.Run("project ref", func(t *testing.T) {
		windows, err := resolver.ResolveProjectRefs([]v1alpha1.SyncWindowProjectRef{{Ref: v1alpha1.SyncWindowRef{Name: "broken"}}})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrUnresolvedRef)
		assert.Contains(t, err.Error(), "argocd/broken windows[1]")
		assert.Contains(t, err.Error(), "argocd/broken windows[2]")
		assert.NotContains(t, err.Error(), "windows[0]")
		// Invalid windows must still be returned so they keep blocking syncs.
		require.Len(t, windows, 3)
		assert.Empty(t, windows[1].TimeZone, "validation must not mutate the returned window")
	})

	t.Run("app ref", func(t *testing.T) {
		windows, err := resolver.ResolveAppRefs([]v1alpha1.SyncWindowRef{{Name: "broken"}}, "argocd")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "argocd/broken windows[1]")
		assert.Contains(t, err.Error(), "argocd/broken windows[2]")
		require.Len(t, windows, 3)
	})
}

func TestResolveRef_EmptyRef(t *testing.T) {
	lister := newFakeLister()
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{Ref: v1alpha1.SyncWindowRef{}},
	}

	_, err := resolver.ResolveProjectRefs(refs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must specify either name or selector")
}

func TestResolveRef_EmptySelector(t *testing.T) {
	sw := newSyncWindow("freeze", "argocd", map[string]string{"team": "ops"}, []v1alpha1.SyncWindowDefinition{
		{Kind: "deny", Schedule: "0 22 * * *", Duration: "2h"},
	})
	resolver := NewResolver(newFakeLister(sw), "argocd")

	for name, selector := range map[string]*metav1.LabelSelector{
		"no fields":   {},
		"empty lists": {MatchLabels: map[string]string{}, MatchExpressions: []metav1.LabelSelectorRequirement{}},
	} {
		ref := v1alpha1.SyncWindowRef{Selector: selector}

		windows, err := resolver.ResolveProjectRefs([]v1alpha1.SyncWindowProjectRef{{Ref: ref}})
		require.ErrorIs(t, err, ErrUnresolvedRef, name)
		require.ErrorContains(t, err, "selector must not be empty", name)
		assert.Empty(t, windows, name)

		windows, err = resolver.ResolveAppRefs([]v1alpha1.SyncWindowRef{ref}, "argocd")
		require.ErrorIs(t, err, ErrUnresolvedRef, name)
		require.ErrorContains(t, err, "selector must not be empty", name)
		assert.Empty(t, windows, name)
	}
}

func TestResolveRef_NameAndSelectorMutuallyExclusive(t *testing.T) {
	lister := newFakeLister()
	resolver := NewResolver(lister, "argocd")

	refs := []v1alpha1.SyncWindowProjectRef{
		{Ref: v1alpha1.SyncWindowRef{
			Name:     "some-window",
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "sre"}},
		}},
	}

	_, err := resolver.ResolveProjectRefs(refs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot specify both name and selector")
}
