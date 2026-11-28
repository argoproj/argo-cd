package application

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/glob"
)

// Filter values must match the options of the applications list filters in the UI.
const (
	hydrationStatusNone = "None"
	autoSyncEnabled     = "Enabled"
	autoSyncDisabled    = "Disabled"

	operationDeleting   = "Deleting"
	operationSyncing    = "Syncing"
	operationSyncError  = "Sync error"
	operationSyncFailed = "Sync failed"
	operationSyncOK     = "Sync OK"
	operationTerminated = "Terminated"
	operationUnknown    = "Unknown"
)

const (
	sortByName         = "name"
	sortByCreatedAt    = "createdAt"
	sortBySynchronized = "synchronized"
)

const lastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

var clusterNameAndURLRegex = regexp.MustCompile(`^(.*) [(](http.*)[)]$`)

type appPredicate func(app *v1alpha1.Application) bool

// facet is the status a filter selects on. Facet counts of a status ignore the filter on that status.
type facet int

const (
	facetNone facet = iota
	facetSync
	facetHealth
	facetHydration
	facetOperation
	facetAutoSync
)

type queryFilter struct {
	facet facet
	match appPredicate
}

// appQueryFilter matches applications against an ApplicationQuery. RBAC and enabled namespaces are checked by the caller.
type appQueryFilter struct {
	// scope limits the applications considered for both rows and facets
	scope []appPredicate
	// filters limit the rows; facets are computed leaving each of them out in turn
	filters []queryFilter
	// rowFilters limit the rows only
	rowFilters []appPredicate
}

func newAppQueryFilter(q *application.ApplicationQuery) (*appQueryFilter, error) {
	f := &appQueryFilter{}

	if name := q.GetName(); name != "" {
		f.addScope(func(app *v1alpha1.Application) bool { return app.Name == name })
	}
	if appNs := q.GetAppNamespace(); appNs != "" {
		f.addScope(func(app *v1alpha1.Application) bool { return app.Namespace == appNs })
	}
	if projects := getProjectsFromApplicationQuery(*q); len(projects) > 0 {
		f.addScope(func(app *v1alpha1.Application) bool { return slices.Contains(projects, app.Spec.GetProject()) })
	}
	if names := q.GetNames(); len(names) > 0 {
		nameFilter := argo.NewNameFilter(names)
		f.addScope(func(app *v1alpha1.Application) bool {
			return argo.MatchesNameFilter(nameFilter, app.Namespace, app.Name)
		})
	}
	if repo := q.GetRepo(); repo != "" {
		f.addScope(func(app *v1alpha1.Application) bool {
			return hasSource(app, func(src v1alpha1.ApplicationSource) bool { return src.RepoURL == repo })
		})
	}

	if q.GetSelector() != "" {
		selector, err := labels.Parse(q.GetSelector())
		if err != nil {
			return nil, fmt.Errorf("error parsing the selector: %w", err)
		}
		f.addFilter(facetNone, func(app *v1alpha1.Application) bool { return selector.Matches(labels.Set(app.Labels)) })
	}
	if q.GetAnnotationsSelector() != "" {
		selector, err := labels.Parse(q.GetAnnotationsSelector())
		if err != nil {
			return nil, fmt.Errorf("error parsing the annotations selector: %w", err)
		}
		f.addFilter(facetNone, func(app *v1alpha1.Application) bool { return selector.Matches(labels.Set(app.Annotations)) })
	}
	if statuses := q.GetSyncStatuses(); len(statuses) > 0 {
		f.addFilter(facetSync, func(app *v1alpha1.Application) bool {
			return slices.Contains(statuses, string(app.Status.Sync.Status))
		})
	}
	if statuses := q.GetHealthStatuses(); len(statuses) > 0 {
		f.addFilter(facetHealth, func(app *v1alpha1.Application) bool {
			return slices.Contains(statuses, string(app.Status.Health.Status))
		})
	}
	if statuses := q.GetHydrationStatuses(); len(statuses) > 0 {
		f.addFilter(facetHydration, func(app *v1alpha1.Application) bool {
			return slices.Contains(statuses, getHydrationStatus(app))
		})
	}
	if phases := q.GetOperationPhases(); len(phases) > 0 {
		f.addFilter(facetOperation, func(app *v1alpha1.Application) bool {
			title := getOperationStateTitle(app)
			// The UI "Syncing" option covers deleting and terminating applications too.
			if title == operationDeleting || title == operationTerminated {
				title = operationSyncing
			}
			return slices.Contains(phases, title)
		})
	}
	if q.AutoSyncEnabled != nil {
		enabled := q.GetAutoSyncEnabled()
		f.addFilter(facetAutoSync, func(app *v1alpha1.Application) bool { return isAutoSyncEnabled(app) == enabled })
	}
	if namespaces := q.GetNamespaces(); len(namespaces) > 0 {
		f.addFilter(facetNone, func(app *v1alpha1.Application) bool {
			return matchesAnyGlob(namespaces, app.Spec.Destination.Namespace)
		})
	}
	if clusters := q.GetClusters(); len(clusters) > 0 {
		f.addFilter(facetNone, func(app *v1alpha1.Application) bool {
			return slices.ContainsFunc(clusters, func(cluster string) bool { return matchesCluster(cluster, app.Spec.Destination) })
		})
	}
	if repos := q.GetRepos(); len(repos) > 0 {
		f.addFilter(facetNone, func(app *v1alpha1.Application) bool {
			return hasSource(app, func(src v1alpha1.ApplicationSource) bool { return matchesAnyGlob(repos, src.RepoURL) })
		})
	}
	if revisions := q.GetRevisions(); len(revisions) > 0 {
		f.addFilter(facetNone, func(app *v1alpha1.Application) bool {
			return hasSource(app, func(src v1alpha1.ApplicationSource) bool { return matchesAnyGlob(revisions, src.TargetRevision) })
		})
	}

	if search := q.GetSearch(); search != "" {
		match := func(value string) bool { return strings.Contains(value, search) }
		if q.GetSearchRegex() {
			re, err := regexp.Compile(search)
			if err != nil {
				// Invalid pattern matches nothing so the UI shows an empty list instead of an error.
				match = func(string) bool { return false }
			} else {
				match = re.MatchString
			}
		}
		f.addRowFilter(func(app *v1alpha1.Application) bool { return match(app.Name) || match(app.Namespace) })
	}
	if minName := q.GetMinName(); minName != "" {
		f.addRowFilter(func(app *v1alpha1.Application) bool { return app.Name >= minName })
	}
	if maxName := q.GetMaxName(); maxName != "" {
		f.addRowFilter(func(app *v1alpha1.Application) bool { return app.Name <= maxName })
	}
	return f, nil
}

func (f *appQueryFilter) addScope(match appPredicate) {
	f.scope = append(f.scope, match)
}

func (f *appQueryFilter) addFilter(facet facet, match appPredicate) {
	f.filters = append(f.filters, queryFilter{facet: facet, match: match})
}

func (f *appQueryFilter) addRowFilter(match appPredicate) {
	f.rowFilters = append(f.rowFilters, match)
}

func (f *appQueryFilter) inScope(app *v1alpha1.Application) bool {
	return matchesAll(f.scope, app)
}

func (f *appQueryFilter) matchesRow(app *v1alpha1.Application) bool {
	return matchesAll(f.rowFilters, app)
}

// failingFilters returns indexes of the filters app does not match. It stops at two since facets don't need more.
func (f *appQueryFilter) failingFilters(app *v1alpha1.Application) []int {
	var failing []int
	for i, filter := range f.filters {
		if !filter.match(app) {
			failing = append(failing, i)
			if len(failing) > 1 {
				break
			}
		}
	}
	return failing
}

func (f *appQueryFilter) matches(app *v1alpha1.Application) bool {
	return f.inScope(app) && len(f.failingFilters(app)) == 0 && f.matchesRow(app)
}

func matchesAll(predicates []appPredicate, app *v1alpha1.Application) bool {
	for _, match := range predicates {
		if !match(app) {
			return false
		}
	}
	return true
}

func matchesAnyGlob(patterns []string, value string) bool {
	return value != "" && slices.ContainsFunc(patterns, func(pattern string) bool { return glob.Match(pattern, value) })
}

func hasSource(app *v1alpha1.Application, match func(src v1alpha1.ApplicationSource) bool) bool {
	return slices.ContainsFunc(app.Spec.GetSources(), match)
}

// matchesCluster matches a destination against a server URL, a cluster name pattern or "name (url)".
func matchesCluster(cluster string, dest v1alpha1.ApplicationDestination) bool {
	if res := clusterNameAndURLRegex.FindStringSubmatch(cluster); len(res) == 3 {
		return res[2] == dest.Server || res[1] == dest.Name
	}
	if strings.HasPrefix(cluster, "http") {
		return cluster == dest.Server
	}
	return dest.Name != "" && glob.Match(cluster, dest.Name)
}

func getHydrationStatus(app *v1alpha1.Application) string {
	if app.Spec.SourceHydrator == nil || app.Status.SourceHydrator.CurrentOperation == nil {
		return hydrationStatusNone
	}
	return string(app.Status.SourceHydrator.CurrentOperation.Phase)
}

func isAutoSyncEnabled(app *v1alpha1.Application) bool {
	return app.Spec.SyncPolicy != nil && app.Spec.SyncPolicy.IsAutomatedSyncEnabled()
}

func getAutoSyncStatus(app *v1alpha1.Application) string {
	if isAutoSyncEnabled(app) {
		return autoSyncEnabled
	}
	return autoSyncDisabled
}

// getOperationStateTitle mirrors getOperationStateTitle in the UI.
func getOperationStateTitle(app *v1alpha1.Application) string {
	if app.DeletionTimestamp != nil && app.Operation == nil {
		return operationDeleting
	}
	if app.Operation != nil {
		if app.Operation.Sync == nil {
			return operationUnknown
		}
		return operationSyncing
	}
	state := app.Status.OperationState
	if state == nil || state.Operation.Sync == nil {
		return operationUnknown
	}
	switch state.Phase {
	case synccommon.OperationRunning:
		return operationSyncing
	case synccommon.OperationError:
		return operationSyncError
	case synccommon.OperationFailed:
		return operationSyncFailed
	case synccommon.OperationSucceeded:
		return operationSyncOK
	case synccommon.OperationTerminating:
		return operationTerminated
	}
	return operationUnknown
}

type stringSet map[string]struct{}

func (s stringSet) add(value string) {
	if value != "" {
		s[value] = struct{}{}
	}
}

func (s stringSet) sorted() []string {
	return slices.Sorted(maps.Keys(s))
}

type destinationSet map[v1alpha1.ApplicationDestination]struct{}

func (s destinationSet) add(dest v1alpha1.ApplicationDestination) {
	s[v1alpha1.ApplicationDestination{Name: dest.Name, Server: dest.Server}] = struct{}{}
}

func (s destinationSet) sorted() []v1alpha1.ApplicationDestination {
	return slices.SortedFunc(maps.Keys(s), func(a, b v1alpha1.ApplicationDestination) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Server, b.Server))
	})
}

type metadataValues map[string]stringSet

func (m metadataValues) add(values map[string]string) {
	for key, value := range values {
		if key == lastAppliedConfigAnnotation {
			continue
		}
		if m[key] == nil {
			m[key] = stringSet{}
		}
		m[key][value] = struct{}{}
	}
}

func (m metadataValues) sorted() []v1alpha1.ApplicationLabelStats {
	result := make([]v1alpha1.ApplicationLabelStats, 0, len(m))
	for _, key := range slices.Sorted(maps.Keys(m)) {
		result = append(result, v1alpha1.ApplicationLabelStats{Key: key, Values: m[key].sorted()})
	}
	return result
}

// facetsCollector accumulates ApplicationListFacets over the applications in scope.
type facetsCollector struct {
	filters      []queryFilter
	counts       v1alpha1.ApplicationListFacets
	destinations destinationSet
	namespaces   stringSet
	labels       metadataValues
	annotations  metadataValues
	revisions    stringSet
	repos        stringSet
}

func newFacetsCollector(filters []queryFilter) *facetsCollector {
	return &facetsCollector{
		filters: filters,
		counts: v1alpha1.ApplicationListFacets{
			TotalBySyncStatus:      map[string]int64{},
			TotalByHealthStatus:    map[string]int64{},
			TotalByHydrationStatus: map[string]int64{},
			TotalByOperationStatus: map[string]int64{},
			TotalByAutoSyncStatus:  map[string]int64{},
		},
		destinations: destinationSet{},
		namespaces:   stringSet{},
		labels:       metadataValues{},
		annotations:  metadataValues{},
		revisions:    stringSet{},
		repos:        stringSet{},
	}
}

// add records an application in scope. failing holds the indexes of the filters it does not match.
func (c *facetsCollector) add(app *v1alpha1.Application, failing []int) {
	c.destinations.add(app.Spec.Destination)
	c.namespaces.add(app.Spec.Destination.Namespace)
	c.labels.add(app.Labels)
	c.annotations.add(app.Annotations)
	for _, src := range app.Spec.GetSources() {
		c.revisions.add(src.TargetRevision)
		c.repos.add(src.RepoURL)
	}

	// An application counts towards a status only if it matches every filter except the one on that status.
	if len(failing) > 1 {
		return
	}
	count := func(f facet, counts map[string]int64, value string) {
		if value != "" && (len(failing) == 0 || c.filters[failing[0]].facet == f) {
			counts[value]++
		}
	}
	count(facetSync, c.counts.TotalBySyncStatus, string(app.Status.Sync.Status))
	count(facetHealth, c.counts.TotalByHealthStatus, string(app.Status.Health.Status))
	count(facetHydration, c.counts.TotalByHydrationStatus, getHydrationStatus(app))
	count(facetOperation, c.counts.TotalByOperationStatus, getOperationStateTitle(app))
	count(facetAutoSync, c.counts.TotalByAutoSyncStatus, getAutoSyncStatus(app))
}

func (c *facetsCollector) result() v1alpha1.ApplicationListFacets {
	facets := c.counts
	facets.Destinations = c.destinations.sorted()
	facets.Namespaces = c.namespaces.sorted()
	facets.Labels = c.labels.sorted()
	facets.Annotations = c.annotations.sorted()
	facets.Revisions = c.revisions.sorted()
	facets.Repos = c.repos.sorted()
	return facets
}

func getAppListStats(apps []v1alpha1.Application) v1alpha1.ApplicationListStats {
	stats := v1alpha1.ApplicationListStats{
		Total:                  int64(len(apps)),
		TotalBySyncStatus:      map[string]int64{},
		TotalByHealthStatus:    map[string]int64{},
		TotalByHydrationStatus: map[string]int64{},
	}
	destinations := destinationSet{}
	namespaces := stringSet{}
	for i := range apps {
		app := &apps[i]
		stats.TotalBySyncStatus[string(app.Status.Sync.Status)]++
		stats.TotalByHealthStatus[string(app.Status.Health.Status)]++
		stats.TotalByHydrationStatus[getHydrationStatus(app)]++
		destinations.add(app.Spec.Destination)
		namespaces.add(app.Spec.Destination.Namespace)
	}
	stats.Destinations = destinations.sorted()
	stats.Namespaces = namespaces.sorted()
	return stats
}

// getAppsComparator returns the list order for ApplicationQuery.sortBy. The UI uses the same comparators.
func getAppsComparator(sortBy string) (func(a, b v1alpha1.Application) int, error) {
	switch sortBy {
	case "", sortByName:
		return compareAppNames, nil
	case sortByCreatedAt:
		return func(a, b v1alpha1.Application) int {
			return cmp.Or(b.CreationTimestamp.Compare(a.CreationTimestamp.Time), compareAppNames(a, b))
		}, nil
	case sortBySynchronized:
		return func(a, b v1alpha1.Application) int {
			return cmp.Or(compareNewestFirst(syncFinishedAt(a), syncFinishedAt(b)), compareAppNames(a, b))
		}, nil
	}
	return nil, fmt.Errorf("unsupported sortBy %q, expected one of %s, %s, %s", sortBy, sortByName, sortByCreatedAt, sortBySynchronized)
}

// compareAppNames orders by name, then namespace so that pages are stable.
func compareAppNames(a, b v1alpha1.Application) int {
	return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Namespace, b.Namespace))
}

// compareNewestFirst orders the most recent time first and nil last.
func compareNewestFirst(a, b *metav1.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return b.Compare(a.Time)
}

func syncFinishedAt(app v1alpha1.Application) *metav1.Time {
	if app.Status.OperationState == nil {
		return nil
	}
	return app.Status.OperationState.FinishedAt
}

// paginateApps returns the page selected by offset and limit. An offset past the end returns the last page,
// which is what the UI paginator shows in that case.
func paginateApps(apps []v1alpha1.Application, offset int64, limit *int64) []v1alpha1.Application {
	start := int(max(0, offset))
	if limit == nil || *limit < 0 {
		return apps[min(start, len(apps)):]
	}
	size := int(*limit)
	if start >= len(apps) && len(apps) > 0 && size > 0 {
		start = (len(apps) - 1) / size * size
	}
	apps = apps[min(start, len(apps)):]
	return apps[:min(size, len(apps))]
}
