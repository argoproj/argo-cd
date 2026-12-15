package progressivesync

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned"
	argoutil "github.com/argoproj/argo-cd/v3/util/argo"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	log "github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/argoproj/argo-cd/v3/applicationset/utils"
	argov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo/normalizers"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	ReverseDeletionOrder      = "Reverse"
	AllAtOnceDeletionOrder    = "AllAtOnce"
	revisionAndSpecChangedMsg = "Application has pending changes (revision and spec differ), setting status to Waiting"
	revisionChangedMsg        = "Application has pending changes, setting status to Waiting"
	specChangedMsg            = "Application has pending changes (spec differs), setting status to Waiting"
)

type deleteInOrder struct {
	AppName string
	Step    int
}

// Dependencies is the interface for dependencies of the Manager.
// It serves two purposes: 1) it prevents progressive sync from having direct access
// to the ApplicationSet controller, and 2) it allows for easy mocking in tests.
type Dependencies interface {
	// SetAppSetApplicationStatus persists ApplicationSet status.ApplicationStatus field
	SetAppSetApplicationStatus(
		ctx context.Context,
		logCtx *log.Entry,
		applicationSet *argov1alpha1.ApplicationSet,
		applicationStatuses []argov1alpha1.ApplicationSetApplicationStatus,
	) error

	SetApplicationSetStatusCondition(
		ctx context.Context,
		applicationSet *argov1alpha1.ApplicationSet,
		conditions []argov1alpha1.ApplicationSetCondition,
		parametersGenerated bool,
		observedGeneration int64,
	) error

	// RecordProgressiveSyncTriggered increments the sync counter for the given appset and step
	RecordProgressiveSyncTriggered(applicationSet *argov1alpha1.ApplicationSet, step string)

	// IncRefreshTriggeredCount increments the metric counter when a refresh is triggered for an application
	IncRefreshTriggeredCount(appset *argov1alpha1.ApplicationSet)

	// ObserveRolloutDuration records the duration of a completed progressive sync rollout
	ObserveRolloutDuration(appset *argov1alpha1.ApplicationSet, duration time.Duration)

	// ObserveStepCompletionDuration records the duration of a completed progressive sync step
	ObserveStepCompletionDuration(appset *argov1alpha1.ApplicationSet, step string, duration time.Duration)
}

type Manager struct {
	Client client.Client
	// APIReader reads directly from the API server, bypassing the informer cache. Reverse deletion
	// uses it to double-check an Application the cache has reported as terminating for an
	// implausibly long time, since the cache alone cannot distinguish a slow teardown from a DELETED
	// event that was never delivered. Required: with no uncached reader the cache cannot be verified,
	// so past the threshold reverse deletion errors rather than trusting it. Production supplies
	// mgr.GetAPIReader().
	APIReader        client.Reader
	AppClientset     appclientset.Interface
	dependencies     Dependencies
	validationIssues *ValidationIssues // collected during progressive sync execution
}

// NewManager creates a new manager with dependencies
func NewManager(client client.Client, apiReader client.Reader, appClientset appclientset.Interface, dependencies Dependencies) *Manager {
	return &Manager{
		Client:       client,
		APIReader:    apiReader,
		AppClientset: appClientset,
		dependencies: dependencies,
	}
}

// staleCacheThreshold is how long an Application may appear to be terminating in the informer cache
// before we stop trusting the cache and ask the API server directly.
const staleCacheThreshold = 2 * time.Minute

// applicationGoneFromAPIServer performs a live, non-cached read and reports whether the API server
// says the Application no longer exists.
func (m *Manager) applicationGoneFromAPIServer(ctx context.Context, namespace, name string) (bool, error) {
	if m.APIReader == nil {
		return false, errors.New("no uncached API reader is configured")
	}
	var live argov1alpha1.Application
	err := m.APIReader.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &live)
	switch {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, err
	default:
		return false, nil
	}
}

func (m *Manager) PerformProgressiveSyncs(ctx context.Context, logCtx *log.Entry, appset argov1alpha1.ApplicationSet, applications []argov1alpha1.Application, desiredApplications []argov1alpha1.Application, refreshGracePeriodSeconds int, observedGeneration int64) (map[string]bool, error) {
	// Initialize validation tracking
	m.validationIssues = &ValidationIssues{}

	appDependencyList, appStepMap, buildIssues := buildAppDependencyList(logCtx, appset, desiredApplications)

	// Merge validation issues from build phase
	if buildIssues.HasIssues() {
		m.validationIssues = buildIssues
	}

	// Capture the previous transition time BEFORE updating status to avoid checking against
	// the transition time that will be set in the current reconcile loop
	previousWaitingTime := GetLatestWaitingTransitionTimeOfAppset(&appset)

	_, err := m.UpdateApplicationSetApplicationStatus(ctx, logCtx, &appset, applications, desiredApplications, appStepMap)
	if err != nil {
		return nil, fmt.Errorf("failed to update applicationset app status: %w", err)
	}

	// Ensure all applications are reconciled before proceeding with progressive sync
	// Use the previous transition time to check, not the one we just set
	allReconciled, err := m.ensureApplicationsReconciled(logCtx, &appset, applications, previousWaitingTime, refreshGracePeriodSeconds)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure applications reconciled: %w", err)
	}
	if !allReconciled {
		// Not all applications are reconciled yet, return empty sync map to prevent progression
		logCtx.Debug("Progressive sync blocked until all applications are reconciled")
		return map[string]bool{}, nil
	}

	logCtx.Infof("ApplicationSet %v step list:", appset.Name)
	for stepIndex, applicationNames := range appDependencyList {
		logCtx.Infof("step %v: %+v", stepIndex+1, applicationNames)
	}

	appsToSync := getAppsToSync(appset, appDependencyList, applications)
	logCtx.Infof("Application allowed to sync before maxUpdate?: %+v", appsToSync)

	_, err = m.UpdateApplicationSetApplicationStatusProgress(ctx, logCtx, &appset, appsToSync, appStepMap, applications)
	if err != nil {
		return nil, fmt.Errorf("failed to update applicationset application status progress: %w", err)
	}

	progressingCondition := m.getProgressingCondition(&appset)
	invalidConfigCondition := m.getInvalidRolloutConfig(&appset)
	conditions := []*argov1alpha1.ApplicationSetCondition{invalidConfigCondition, progressingCondition}
	_ = m.updateApplicationSetApplicationStatusConditions(ctx, &appset, conditions, observedGeneration)

	if progressingCondition != nil &&
		progressingCondition.Reason == argov1alpha1.ApplicationSetReasonApplicationSetRolloutComplete &&
		allAppStatusesHealthy(&appset) {
		m.observeRolloutCompletion(ctx, logCtx, &appset)
	}

	m.observeStepCompletions(ctx, logCtx, &appset)

	return appsToSync, nil
}

func (m *Manager) PerformReverseDeletion(ctx context.Context, logCtx *log.Entry, appset argov1alpha1.ApplicationSet, currentApps []argov1alpha1.Application) (time.Duration, error) {
	requeueTime := 10 * time.Second
	stepLength := len(appset.Spec.Strategy.RollingSync.Steps)

	// map applications by name using current applications
	appMap := make(map[string]*argov1alpha1.Application)
	for _, app := range currentApps {
		appMap[app.Name] = &app
	}

	// Get Rolling Sync Step Maps
	_, appStepMap, _ := buildAppDependencyList(logCtx, appset, currentApps)
	// reverse the AppStepMap to perform deletion
	var reverseDeleteAppSteps []deleteInOrder
	for appName, appStep := range appStepMap {
		reverseDeleteAppSteps = append(reverseDeleteAppSteps, deleteInOrder{appName, stepLength - appStep - 1})
	}

	sort.Slice(reverseDeleteAppSteps, func(i, j int) bool {
		return reverseDeleteAppSteps[i].Step < reverseDeleteAppSteps[j].Step
	})

	for _, step := range reverseDeleteAppSteps {
		logCtx.Infof("step %v : app %v", step.Step, step.AppName)
		app := appMap[step.AppName]
		retrievedApp := argov1alpha1.Application{}
		if err := m.Client.Get(ctx, types.NamespacedName{Name: app.Name, Namespace: app.Namespace}, &retrievedApp); err != nil {
			if apierrors.IsNotFound(err) {
				logCtx.Infof("application %s successfully deleted", step.AppName)
				continue
			}
			return 0, fmt.Errorf("error retrieving application %s: %w", step.AppName, err)
		}
		// The application is already terminating: wait for the object to disappear instead of
		// re-issuing a Delete. A redundant Delete on a terminating object succeeds as a no-op,
		// and cacheSyncingClient.Delete evicts the object from the informer store on success
		// (see applicationset/utils/client.go). The next Get would then return NotFound for an
		// Application that still exists, and we would release the ApplicationSet finalizer
		// while the child is still being torn down.
		if retrievedApp.DeletionTimestamp != nil {
			logCtx.Infof("application %s has been marked for deletion, but object not removed yet", step.AppName)
			if time.Since(retrievedApp.DeletionTimestamp.Time) > staleCacheThreshold {
				// The cached read has claimed this Application is terminating for longer than any
				// real teardown plausibly takes. Two things look identical from the cache: a child
				// that is genuinely slow, and a child whose DELETED event was never delivered, so
				// the entry will never be corrected. Because the age measured here only grows,
				// trusting the cache in the second case means the ApplicationSet's finalizer can
				// never be removed and it stays in Terminating forever.
				//
				// Escalate to the API server and let it decide. Only a confirmed-absent entry may
				// proceed; every other outcome returns an error so controller-runtime applies
				// exponential backoff rather than this polling at a fixed interval for the whole
				// teardown. That is safe precisely because the stale-cache case now has an exit: the
				// conditions that remain -- a child that genuinely still exists, or an API read that
				// failed -- can both become false on a later attempt.
				gone, err := m.applicationGoneFromAPIServer(ctx, app.Namespace, app.Name)
				switch {
				case err != nil:
					return 0, fmt.Errorf("application %s has not been deleted in over %s and could not be verified against the API server: %w", step.AppName, staleCacheThreshold, err)
				case gone:
					logCtx.Infof("application %s is absent from the API server but still present in the informer cache; evicting the stale entry", step.AppName)
					// Skipping the entry is not enough: it stays in the informer store, and children
					// are indexed by owner *name*, so an ApplicationSet later recreated under the
					// same name counts the stale entry as an existing child. Under a create-only
					// policy it is then filtered out of the create set and never recreated, and
					// because no write is attempted nothing triggers the client's own eviction.
					//
					// Issue the Delete purely for that side effect: the cache-syncing client evicts
					// on a write that returns NotFound, and swallows the NotFound for deletes.
					//
					// The UID precondition matters. Between the live read above and this call another
					// Application could be created at the same name, and an unconditional delete by
					// name would remove it. Gating on the stale entry's UID makes the API server
					// reject the delete with a conflict instead, leaving that object untouched.
					// An object read from the API server always carries a UID; guard anyway so an
					// empty one cannot turn into a precondition that never matches.
					deleteOpts := []client.DeleteOption{}
					if retrievedApp.UID != "" {
						deleteOpts = append(deleteOpts, client.Preconditions{UID: &retrievedApp.UID})
					}
					if err := m.Client.Delete(ctx, &retrievedApp, deleteOpts...); err != nil {
						switch {
						case apierrors.IsNotFound(err):
							// Expected: the object is gone. The eviction has already been triggered.
						case apierrors.IsConflict(err):
							// The precondition failed, so an Application exists at this name that is
							// not the one just confirmed absent. That invalidates the verdict this
							// step rests on, and nothing here can tell whether the replacement is a
							// child of this ApplicationSet still owed an ordered deletion. Treating
							// the step as complete could release the finalizer with a live child, so
							// stop and let the next pass classify it: the informer's ADDED event
							// refreshes the entry and getCurrentApplications rebuilds the step list,
							// after which the replacement is either deleted in its proper order or is
							// not part of this ApplicationSet at all.
							return 0, fmt.Errorf("application %s was recreated while being confirmed as deleted", step.AppName)
						default:
							// Any other failure means the cache-syncing client returned before
							// evicting, so the stale entry is still in the store. Continuing would
							// release the ApplicationSet's finalizer while the phantom remains, which
							// is exactly the recreation failure this eviction exists to prevent.
							// Surface it: unlike the stale-cache condition, a write that failed once
							// can succeed on a later attempt, so the backoff has somewhere to go.
							return 0, fmt.Errorf("application %s is absent from the API server but its stale cache entry could not be evicted: %w", step.AppName, err)
						}
					}
					// A nil error above does not prove the entry was evicted: cacheSyncingClient logs
					// store lookup and store deletion failures and returns the original error, which
					// for a NotFound delete is nil. Confirm the postcondition against the cache
					// itself, because releasing the finalizer with the phantom still in the store is
					// the recreation failure this eviction exists to prevent.
					var evicted argov1alpha1.Application
					switch err := m.Client.Get(ctx, types.NamespacedName{Name: app.Name, Namespace: app.Namespace}, &evicted); {
					case apierrors.IsNotFound(err):
						// Gone from the cache, which is what this step needed.
					case err != nil:
						return 0, fmt.Errorf("could not confirm the stale cache entry for application %s was evicted: %w", step.AppName, err)
					default:
						return 0, fmt.Errorf("stale cache entry for application %s is still present after eviction", step.AppName)
					}

					logCtx.Infof("application %s confirmed absent and its stale cache entry evicted; treating it as deleted and continuing", step.AppName)
					continue
				default:
					// The Application really is still there, so it is genuinely stuck rather than a
					// stale cache entry. Surface it and let the backoff grow.
					return 0, errors.New("application has not been deleted in over 2 minutes")
				}
			}
			return requeueTime, nil
		}
		// The application has not been deleted yet, trigger its deletion.
		// A NotFound here means the object is already gone from the API server while our
		// (cache-backed) Get above still saw it — a stale informer cache. Treat it as
		// already deleted and move on, otherwise we would error-loop forever and never
		// remove the ApplicationSet finalizer.
		if err := m.Client.Delete(ctx, &retrievedApp); err != nil {
			if apierrors.IsNotFound(err) {
				logCtx.Infof("application %s already deleted", step.AppName)
				continue
			}
			return 0, err
		}
		return requeueTime, nil
	}
	logCtx.Infof("completed reverse deletion for ApplicationSet %v", appset.Name)
	return 0, nil
}

// this list tracks which Applications belong to each RollingUpdate step
func buildAppDependencyList(logCtx *log.Entry, applicationSet argov1alpha1.ApplicationSet, applications []argov1alpha1.Application) ([][]string, map[string]int, *ValidationIssues) {
	issues := &ValidationIssues{}

	if applicationSet.Spec.Strategy == nil || applicationSet.Spec.Strategy.Type == "" || applicationSet.Spec.Strategy.Type == "AllAtOnce" {
		return [][]string{}, map[string]int{}, issues
	}

	steps := []argov1alpha1.ApplicationSetRolloutStep{}
	if RollingSyncStrategyEnabled(&applicationSet) {
		steps = applicationSet.Spec.Strategy.RollingSync.Steps
	}

	appDependencyList := make([][]string, 0)
	for range steps {
		appDependencyList = append(appDependencyList, make([]string, 0))
	}

	appStepMap := map[string]int{}

	// use applicationLabelSelectors to filter generated Applications into steps and status by name
	for _, app := range applications {
		for i, step := range steps {
			selected := true // default to true, assuming the current Application is a match for the given step matchExpression

			for _, matchExpression := range step.MatchExpressions {
				if val, ok := app.Labels[matchExpression.Key]; ok {
					valueMatched, operatorErr := labelMatchedExpression(val, matchExpression)
					if operatorErr != nil && !issues.alreadyExists(i, matchExpression.Operator) {
						issues.InvalidMatchExpressions = append(issues.InvalidMatchExpressions, InvalidMatchExpression{
							StepIndex: i,
							Operator:  matchExpression.Operator,
						})
						selected = false
						break
					}

					if !valueMatched { // none of the matchExpression values was a match with the Application's labels
						selected = false
						break
					}
				} else if matchExpression.Operator == "In" {
					selected = false // no matching label key with "In" operator means this Application will not be included in the current step
					break
				}
			}

			if selected {
				appDependencyList[i] = append(appDependencyList[i], app.Name)
				if val, ok := appStepMap[app.Name]; ok {
					logCtx.Warnf("AppSet '%v' has a invalid matchExpression that selects Application '%v' label twice, in steps %v and %v", applicationSet.Name, app.Name, val+1, i+1)
					// Collect duplicate selection issue
					if issues.DuplicateAppSelections == nil {
						issues.DuplicateAppSelections = map[string][]int{}
					}
					if _, found := issues.DuplicateAppSelections[app.Name]; !found {
						issues.DuplicateAppSelections[app.Name] = []int{appStepMap[app.Name]}
					}
					issues.DuplicateAppSelections[app.Name] = append(issues.DuplicateAppSelections[app.Name], i)
				} else {
					appStepMap[app.Name] = i
				}
			}
		}
	}

	// Detect empty steps
	for stepIdx, apps := range appDependencyList {
		if len(apps) == 0 {
			issues.EmptySteps = append(issues.EmptySteps, stepIdx)
		}
	}

	return appDependencyList, appStepMap, issues
}

func labelMatchedExpression(val string, matchExpression argov1alpha1.ApplicationMatchExpression) (bool, error) {
	if matchExpression.Operator != "In" && matchExpression.Operator != "NotIn" {
		return false, fmt.Errorf("skipping AppSet rollingUpdate step Application selection, invalid matchExpression operator provided: %q ", matchExpression.Operator)
	}

	// if operator == In, default to false
	// if operator == NotIn, default to true
	valueMatched := matchExpression.Operator == "NotIn"

	if slices.Contains(matchExpression.Values, val) {
		// first "In" match returns true
		// first "NotIn" match returns false
		return matchExpression.Operator == "In", nil
	}
	return valueMatched, nil
}

func getAppStep(appName string, appStepMap map[string]int) int {
	// if an application is not selected by any match expression, it defaults to step -1
	step := -1
	if appStep, ok := appStepMap[appName]; ok {
		// 1-based indexing
		step = appStep + 1
	}
	return step
}

// resolveMaxUpdate returns the effective maxUpdate for a step and whether
// maxUpdate admission applies to it. An unset maxUpdate allows all updates.
// An invalid value, one that fails to parse or is negative, is
// logged, recorded as a validation issue once per step and admits one
// application at a time, so both admission sites enforce the same limit.
func (m *Manager) resolveMaxUpdate(statusLogCtx *log.Entry, applicationSet *argov1alpha1.ApplicationSet, step, totalCount int) (int, bool) {
	if !RollingSyncStrategyEnabled(applicationSet) {
		return 0, false
	}
	maxUpdate := applicationSet.Spec.Strategy.RollingSync.Steps[step].MaxUpdate
	if maxUpdate == nil {
		return 0, false
	}
	maxUpdateVal, err := intstr.GetScaledValueFromIntOrPercent(maxUpdate, totalCount, false)
	if err == nil && maxUpdateVal < 0 {
		err = fmt.Errorf("negative value %q", maxUpdate.String())
	}
	if err != nil {
		// A value that is invalid (for example "0.5%", a quoted "2", "-10%"
		// or -1) still admits one application at a time: resolving it to
		// zero or below would leave every application in the step that
		// needs a sync stuck forever, and the docs promise values above 0%
		// are floored at one application. The misconfiguration stays
		// visible through the validation issue.
		statusLogCtx.Warnf("AppSet has an invalid maxUpdate value '%+v', allowing one Application to update at a time in this step: %v", maxUpdate, err)
		m.recordInvalidMaxUpdate(step, maxUpdate, err)
		return 1, true
	}

	// ensure that percentage values greater than 0% always result in at least 1 Application being selected.
	// Compare the parsed percentage, not its spelling: "00%" parses to zero
	// just like "0%" and must not gain the one-slot minimum.
	if maxUpdate.Type == intstr.String && maxUpdateVal < 1 {
		if percent, err := strconv.ParseFloat(strings.TrimSuffix(maxUpdate.StrVal, "%"), 64); err == nil && percent > 0 {
			maxUpdateVal = 1
		}
	}
	return maxUpdateVal, true
}

func (m *Manager) recordInvalidMaxUpdate(step int, maxUpdate *intstr.IntOrString, err error) {
	if m.validationIssues == nil {
		return
	}
	for _, issue := range m.validationIssues.InvalidMaxUpdates {
		if issue.StepIndex == step {
			return
		}
	}
	m.validationIssues.InvalidMaxUpdates = append(m.validationIssues.InvalidMaxUpdates, InvalidMaxUpdate{
		StepIndex: step,
		MaxUpdate: maxUpdate,
		Error:     err.Error(),
	})
}

// check the status of each Application's status and promote Applications to the next status if needed
// update AppSet status in-memory, controller will persist it
func (m *Manager) UpdateApplicationSetApplicationStatus(ctx context.Context, logCtx *log.Entry, applicationSet *argov1alpha1.ApplicationSet, applications []argov1alpha1.Application, desiredApplications []argov1alpha1.Application, appStepMap map[string]int) ([]argov1alpha1.ApplicationSetApplicationStatus, error) {
	now := metav1.Now()
	hasNewWaiting := false
	appStatuses := make([]argov1alpha1.ApplicationSetApplicationStatus, 0, len(applications))

	// Build a map of desired applications for quick lookup
	desiredAppsMap := make(map[string]*argov1alpha1.Application)
	for i := range desiredApplications {
		desiredAppsMap[desiredApplications[i].Name] = &desiredApplications[i]
	}

	// Built once per call, as CreateOrUpdate documents. Fatal on failure, matching
	// createOrUpdateInCluster: a nil config would skip the ignore rules entirely.
	diffConfig, err := utils.BuildIgnoreDiffConfig(applicationSet.Spec.IgnoreApplicationDifferences, normalizers.IgnoreNormalizerOpts{})
	if err != nil {
		return nil, fmt.Errorf("failed to build ignore diff config: %w", err)
	}

	// Per-step counts used to enforce maxUpdate admission on the Synced
	// shortcut below. updateCountMap counts applications already Pending or
	// Progressing (from the persisted statuses, plus promotions made in this
	// call); totalCountMap counts the applications in each step. Both mirror
	// the admission accounting in UpdateApplicationSetApplicationStatusProgress.
	// Applications no step selects are excluded from both counts: they have
	// no step whose limit they could consume.
	var updateCountMap, totalCountMap []int
	if RollingSyncStrategyEnabled(applicationSet) {
		stepCount := len(applicationSet.Spec.Strategy.RollingSync.Steps)
		updateCountMap = make([]int, stepCount)
		totalCountMap = make([]int, stepCount)
		for _, app := range applications {
			if step, ok := appStepMap[app.Name]; ok {
				totalCountMap[step]++
			}
		}
		// Only statuses of applications that still exist consume a slot:
		// appStepMap is built from desired applications, so a deleted
		// application keeps its step mapping, but no sync can be in flight
		// for it. Its persisted Pending/Progressing status must not block a
		// live waiter; the application re-acquires a slot if it is
		// recreated and admitted again.
		liveApps := make(map[string]struct{}, len(applications))
		for _, app := range applications {
			liveApps[app.Name] = struct{}{}
		}
		for _, appStatus := range applicationSet.Status.ApplicationStatus {
			if appStatus.Status == argov1alpha1.ProgressiveSyncPending || appStatus.Status == argov1alpha1.ProgressiveSyncProgressing {
				if _, live := liveApps[appStatus.Application]; !live {
					continue
				}
				if step, ok := appStepMap[appStatus.Application]; ok {
					updateCountMap[step]++
				}
			}
		}
	}

	for _, app := range applications {
		appHealthStatus := app.Status.Health.Status
		appSyncStatus := app.Status.Sync.Status

		currentAppStatus := argov1alpha1.ApplicationSetApplicationStatus{}
		idx := utils.FindApplicationStatusIndex(applicationSet.Status.ApplicationStatus, app.Name)
		if idx == -1 {
			// AppStatus not found, set default status of "Waiting"
			currentAppStatus = argov1alpha1.ApplicationSetApplicationStatus{
				Application:        app.Name,
				TargetRevisions:    app.Status.GetRevisions(),
				LastTransitionTime: &now,
				Message:            "No Application status found, defaulting status to Waiting",
				Status:             argov1alpha1.ProgressiveSyncWaiting,
				Step:               strconv.Itoa(getAppStep(app.Name, appStepMap)),
			}
			// New app in Waiting status should record rollout start time in status
			hasNewWaiting = true
		} else {
			// we have an existing AppStatus
			currentAppStatus = applicationSet.Status.ApplicationStatus[idx]
		}

		statusLogCtx := logCtx.WithFields(log.Fields{
			"app.name":               currentAppStatus.Application,
			"app.health":             appHealthStatus,
			"app.sync":               appSyncStatus,
			"status.status":          currentAppStatus.Status,
			"status.message":         currentAppStatus.Message,
			"status.step":            currentAppStatus.Step,
			"status.targetRevisions": strings.Join(currentAppStatus.TargetRevisions, ","),
		})

		newAppStatus := currentAppStatus.DeepCopy()
		newAppStatus.Step = strconv.Itoa(getAppStep(newAppStatus.Application, appStepMap))

		revisionsChanged := !reflect.DeepEqual(currentAppStatus.TargetRevisions, app.Status.GetRevisions())

		// Check if the desired Application spec differs from the current Application spec
		specChanged := false
		if desiredApp, ok := desiredAppsMap[app.Name]; ok {
			// Compare the desired spec with the current spec to detect non-Git changes
			// This will catch changes to generator parameters like image tags, helm values, etc.
			//
			// Via SpecsEquivalent, so this agrees with what the write path will actually do; see its
			// doc comment for why comparing specs directly loops.
			desiredForCompare := desiredApp.DeepCopy()
			disableAutomatedSync(desiredForCompare)

			equivalent, cmpErr := utils.SpecsEquivalent(diffConfig, &app, desiredForCompare)
			if cmpErr != nil {
				// Failures here are persistent (for example a malformed jsonPointer), so reporting
				// "changed" would loop forever. Leave the status alone and surface it.
				statusLogCtx.WithError(cmpErr).Warn("could not compare desired and live specs; leaving progressive sync status unchanged")
			} else {
				specChanged = !equivalent
			}
		}

		if revisionsChanged || specChanged {
			newAppStatus.TargetRevisions = app.Status.GetRevisions()

			switch {
			case revisionsChanged && specChanged:
				newAppStatus.Message = revisionAndSpecChangedMsg
			case revisionsChanged:
				newAppStatus.Message = revisionChangedMsg
			default:
				newAppStatus.Message = specChangedMsg
			}
			newAppStatus.Status = argov1alpha1.ProgressiveSyncWaiting
			newAppStatus.LastTransitionTime = &now
			hasNewWaiting = true
		}

		if newAppStatus.Status == argov1alpha1.ProgressiveSyncWaiting {
			// App has changed to waiting because the TargetRevisions changed or it is a new selected app
			// This does not mean we should always sync the app. The app may not be OutOfSync
			// and may not require a sync if it does not have differences.
			step, inStep := appStepMap[app.Name]
			// An application whose recorded status is Pending or
			// Progressing already holds one of its step's maxUpdate
			// slots: updateCountMap was built from those recorded
			// statuses above. Leaving a counted status releases the
			// slot; staying in a counted status keeps it, so a reset
			// must not reserve a second one.
			wasCounted := inStep && updateCountMap != nil &&
				(currentAppStatus.Status == argov1alpha1.ProgressiveSyncPending || currentAppStatus.Status == argov1alpha1.ProgressiveSyncProgressing)
			if appSyncStatus == argov1alpha1.SyncStatusCodeSynced {
				if app.Status.Health.Status == health.HealthStatusHealthy {
					newAppStatus.LastTransitionTime = &now
					newAppStatus.Status = argov1alpha1.ProgressiveSyncHealthy
					newAppStatus.Message = "Application resource has synced, updating status to Healthy"
					if wasCounted {
						updateCountMap[step]--
					}
				} else {
					// A Synced but unhealthy application skips the sync queue, so
					// promote it to Progressing only if the step still has a free
					// maxUpdate slot. Otherwise it stays Waiting and this same
					// check admits it on a later reconcile once a slot frees up.
					// The Waiting -> Pending admission skips Synced applications.
					// A slot the application already holds does not count
					// against it: it keeps updating under the same slot.
					admitted := true
					if inStep && updateCountMap != nil {
						if maxUpdateVal, ok := m.resolveMaxUpdate(statusLogCtx, applicationSet, step, totalCountMap[step]); ok {
							effectiveCount := updateCountMap[step]
							if wasCounted {
								effectiveCount--
							}
							if effectiveCount >= maxUpdateVal {
								admitted = false
								statusLogCtx.Infof("Application is not allowed to progress yet, %v/%v Applications already updating in step %v", updateCountMap[step], maxUpdateVal, getAppStep(app.Name, appStepMap))
								newAppStatus.Message = "Application resource has synced but is waiting for an available update slot in this step"
							}
						}
					}
					if admitted {
						newAppStatus.LastTransitionTime = &now
						newAppStatus.Status = argov1alpha1.ProgressiveSyncProgressing
						newAppStatus.Message = "Application resource has synced, updating status to Progressing"
						if updateCountMap != nil && inStep && !wasCounted {
							updateCountMap[step]++
						}
					} else if wasCounted {
						// The application leaves its counted status for
						// Waiting without being admitted, so it stops
						// consuming a slot for the rest of this call.
						updateCountMap[step]--
					}
				}
			} else if wasCounted {
				// An OutOfSync application reset to Waiting leaves its
				// counted status just like a Synced one: release its slot
				// now so a waiter later in this pass can use it. It
				// re-acquires a slot when it later moves from Waiting to
				// Pending.
				updateCountMap[step]--
			}
		} else {
			// The target revision is the same, so we need to evaluate the current revision progress
			if currentAppStatus.Status == argov1alpha1.ProgressiveSyncPending {
				// No need to evaluate status health further if the application did not change since our last transition
				if app.Status.ReconciledAt == nil || (newAppStatus.LastTransitionTime != nil && app.Status.ReconciledAt.After(newAppStatus.LastTransitionTime.Time)) {
					// Validate that at least one sync was triggered after the pending transition time
					if app.Status.OperationState != nil && app.Status.OperationState.StartedAt.After(currentAppStatus.LastTransitionTime.Time) {
						statusLogCtx = statusLogCtx.WithField("app.operation", app.Status.OperationState.Phase)
						newAppStatus.LastTransitionTime = &now
						newAppStatus.Status = argov1alpha1.ProgressiveSyncProgressing

						switch {
						case app.Status.OperationState.Phase.Successful():
							newAppStatus.Message = "Application resource completed a sync successfully, updating status from Pending to Progressing"
						case app.Status.OperationState.Phase.Completed():
							newAppStatus.Message = "Application resource completed a sync, updating status from Pending to Progressing"
						default:
							// If a sync fails or has errors, the Application should be configured with retry. It is not the appset's job to retry failed syncs
							newAppStatus.Message = "Application resource became Progressing, updating status from Pending to Progressing"
						}
					} else if isApplicationWithError(app) {
						// Validate if the application has errors preventing it to be reconciled and perform syncs
						// If it does, we move it to progressing.
						newAppStatus.LastTransitionTime = &now
						newAppStatus.Status = argov1alpha1.ProgressiveSyncProgressing
						newAppStatus.Message = "Application resource has error and cannot sync, updating status to Progressing"
					}
				}
			}

			if currentAppStatus.Status == argov1alpha1.ProgressiveSyncProgressing {
				// If the status has reached progressing, we know a sync has been triggered. No matter the result of that operation,
				// we want an the app to reach the Healthy state for the current revision.
				if appHealthStatus == health.HealthStatusHealthy && appSyncStatus == argov1alpha1.SyncStatusCodeSynced {
					newAppStatus.LastTransitionTime = &now
					newAppStatus.Status = argov1alpha1.ProgressiveSyncHealthy
					newAppStatus.Message = "Application resource became Healthy, updating status from Progressing to Healthy"
					// The application stops consuming a maxUpdate slot here, so
					// release it for applications evaluated later in this call.
					// Otherwise a Synced application admitted later in the same
					// call still sees the slot as full.
					if step, inStep := appStepMap[app.Name]; inStep && updateCountMap != nil {
						updateCountMap[step]--
					}
				}
			}
		}

		if newAppStatus.LastTransitionTime == &now {
			statusLogCtx.WithFields(log.Fields{
				"new_status.status":          newAppStatus.Status,
				"new_status.message":         newAppStatus.Message,
				"new_status.step":            newAppStatus.Step,
				"new_status.targetRevisions": strings.Join(newAppStatus.TargetRevisions, ","),
			}).Info("Progressive sync application changed status")
		}
		appStatuses = append(appStatuses, *newAppStatus)
	}

	if hasNewWaiting {
		// Reset when there is no prior rollout, or when the previous rollout has already completed
		// (RolloutFinishedAt is at or after RolloutStartedAt). Comparing against RolloutFinishedAt
		// directly, rather than against "now", avoids clobbering the start time of a rollout that is
		// still in progress when more apps transition to Waiting mid-rollout.
		if applicationSet.Status.RolloutStartedAt == nil ||
			(applicationSet.Status.RolloutFinishedAt != nil && !applicationSet.Status.RolloutStartedAt.After(applicationSet.Status.RolloutFinishedAt.Time)) {
			if setErr := m.setRolloutStartedAt(ctx, applicationSet, now.Time); setErr != nil {
				return nil, fmt.Errorf("failed to set rollout startedAt in status: %w", setErr)
			}
		}
	}

	err = m.dependencies.SetAppSetApplicationStatus(ctx, logCtx, applicationSet, appStatuses)
	if err != nil {
		return nil, fmt.Errorf("failed to set AppSet application statuses: %w", err)
	}

	return appStatuses, nil
}

// getAppsToSync returns a Map of Applications that should be synced in this progressive sync wave
func getAppsToSync(applicationSet argov1alpha1.ApplicationSet, appDependencyList [][]string, currentApplications []argov1alpha1.Application) map[string]bool {
	appSyncMap := map[string]bool{}
	currentAppsMap := map[string]bool{}

	for _, app := range currentApplications {
		currentAppsMap[app.Name] = true
	}

	for stepIndex := range appDependencyList {
		// set the syncEnabled boolean for every Application in the current step
		for _, appName := range appDependencyList[stepIndex] {
			appSyncMap[appName] = true
		}

		// evaluate if we need to sync next waves
		syncNextWave := true
		for _, appName := range appDependencyList[stepIndex] {
			// Check if application is created and managed by this AppSet, if it is not created yet, we cannot progress
			if _, ok := currentAppsMap[appName]; !ok {
				syncNextWave = false
				break
			}

			idx := utils.FindApplicationStatusIndex(applicationSet.Status.ApplicationStatus, appName)
			if idx == -1 {
				// No Application status found, likely because the Application is being newly created
				// This mean this wave is not yet completed
				syncNextWave = false
				break
			}

			appStatus := applicationSet.Status.ApplicationStatus[idx]
			if appStatus.Status != argov1alpha1.ProgressiveSyncHealthy {
				// At least one application in this wave is not yet healthy. We cannot proceed to the next wave
				syncNextWave = false
				break
			}
		}
		if !syncNextWave {
			break
		}
	}

	return appSyncMap
}

func IsRollingSyncStrategy(appset *argov1alpha1.ApplicationSet) bool {
	// It's only RollingSync if the type specifically sets it
	return appset.Spec.Strategy != nil && appset.Spec.Strategy.Type == "RollingSync" && appset.Spec.Strategy.RollingSync != nil
}

func IsStepsEmpty(appset *argov1alpha1.ApplicationSet) bool {
	return len(appset.Spec.Strategy.RollingSync.Steps) == 0
}

func RollingSyncStrategyEnabled(appset *argov1alpha1.ApplicationSet) bool {
	// ProgressiveSync is enabled if the strategy is set to `RollingSync` + steps slice is not empty
	return IsRollingSyncStrategy(appset) && len(appset.Spec.Strategy.RollingSync.Steps) > 0
}

func IsDeletionOrderReversed(appset *argov1alpha1.ApplicationSet) bool {
	// When progressive sync is enabled + deletionOrder is set to Reverse (case-insensitive)
	return RollingSyncStrategyEnabled(appset) && strings.EqualFold(appset.Spec.Strategy.DeletionOrder, ReverseDeletionOrder)
}

func isApplicationWithError(app argov1alpha1.Application) bool {
	for _, condition := range app.Status.Conditions {
		if condition.Type == argov1alpha1.ApplicationConditionInvalidSpecError {
			return true
		}
		if condition.Type == argov1alpha1.ApplicationConditionUnknownError {
			return true
		}
	}
	return false
}

// GetLatestWaitingTransitionTimeOfAppset extracts the latest (most recent) LastTransitionTime from
// ApplicationSet status for Applications in Waiting state that have pending changes (not new apps).
// New apps are excluded because they have no prior revision; their LastTransitionTime doesn't represent a change requiring reconcile window
// Returns nil if first reconcile of Appset, since ApplicationStatus would be empty.
// Returns nil if no such Waiting applications are found.
// Using the latest time anchors the reconcile window so all apps must reconcile after the last
// detected change, not after the first (which can let apps through that reconciled before they
// were marked Waiting).
func GetLatestWaitingTransitionTimeOfAppset(appset *argov1alpha1.ApplicationSet) *metav1.Time {
	var latest *metav1.Time
	for _, appStatus := range appset.Status.ApplicationStatus {
		// Only consider apps in Waiting state that have a transition time
		// The message "Application has pending changes" indicates a revision change (not a new app)
		if appStatus.Status != argov1alpha1.ProgressiveSyncWaiting ||
			appStatus.LastTransitionTime == nil ||
			!hasPendingChanges(appStatus) {
			continue
		}

		if latest == nil || appStatus.LastTransitionTime.After(latest.Time) {
			latest = appStatus.LastTransitionTime
		}
	}
	return latest
}

func hasPendingChanges(appStatus argov1alpha1.ApplicationSetApplicationStatus) bool {
	return appStatus.Message == revisionChangedMsg || appStatus.Message == revisionAndSpecChangedMsg || appStatus.Message == specChangedMsg
}

// addRefreshAnnotationToApplications adds the refresh annotation to all Applications owned by the ApplicationSet
func (m *Manager) addRefreshAnnotationToApplications(logCtx *log.Entry, applications []argov1alpha1.Application, appset *argov1alpha1.ApplicationSet) error {
	for _, app := range applications {
		// Check if annotation already exists
		if app.Annotations != nil && app.Annotations[argov1alpha1.AnnotationKeyRefresh] != "" {
			logCtx.WithField("app", app.Name).Debug("Refresh annotation already present, skipping")
			continue
		}

		// Patch the application with the refresh annotation
		appClient := m.AppClientset.ArgoprojV1alpha1().Applications(app.Namespace)
		_, err := argoutil.RefreshApp(appClient, app.Name, argov1alpha1.RefreshTypeNormal, nil)
		if err != nil {
			return fmt.Errorf("error adding refresh annotation to app %s: %w", app.Name, err)
		}

		m.dependencies.IncRefreshTriggeredCount(appset)

		logCtx.WithField("app", app.Name).Debug("Added refresh annotation to Application")
	}
	return nil
}

// checkAllApplicationsReconciled verifies that all Applications have been reconciled since the given time,
// if all applications not reconciled, returns list of applications that need to be reconciled by adding refresh annotation
func checkAllApplicationsReconciled(applications []argov1alpha1.Application, logCtx *log.Entry, sinceTime *metav1.Time) (bool, []argov1alpha1.Application) {
	if sinceTime == nil {
		return true, nil
	}
	var addAnnotations []argov1alpha1.Application
	allReconciled := true
	for _, app := range applications {
		if needsReconcile(logCtx, app, sinceTime) {
			allReconciled = false
			if _, requested := app.IsRefreshRequested(); !requested {
				addAnnotations = append(addAnnotations, app)
				logCtx.WithField("application", app.Name).Debug("Application needs refresh annotation")
			}
		}
	}
	return allReconciled, addAnnotations
}

func needsReconcile(logCtx *log.Entry, app argov1alpha1.Application, sinceTime *metav1.Time) bool {
	if app.Status.ReconciledAt == nil {
		logCtx.Debug("Application ReconciledAt is nil, not yet reconciled")
		return true
	}
	if app.Status.ReconciledAt.Before(sinceTime) {
		logCtx.WithFields(log.Fields{
			"app":                app.Name,
			"reconciledAt":       app.Status.ReconciledAt.Time,
			"sinceTime":          sinceTime.Time,
			"reconciledIsBefore": app.Status.ReconciledAt.Before(sinceTime),
		}).Debug("Application reconciled before transition time")
		return true
	}

	return false
}

// ensureApplicationsReconciled ensures all Applications are reconciled before proceeding with progressive sync
// It adds refresh annotations if needed and checks if all apps have been reconciled
// previousWaitingTime is the transition time captured before updateApplicationSetApplicationStatus ran,
// to avoid checking against the transition time that was just set in the current reconcile loop
func (m *Manager) ensureApplicationsReconciled(logCtx *log.Entry, appset *argov1alpha1.ApplicationSet, applications []argov1alpha1.Application, previousWaitingTime *metav1.Time, refreshGracePeriodSeconds int) (bool, error) {
	// Use the provided previous transition time to check reconciliation status
	// This prevents the endless loop where apps can never catch up to a transition time
	// that was just set in the current reconcile loop
	var latestWaitingTime *metav1.Time
	if previousWaitingTime != nil {
		latestWaitingTime = previousWaitingTime
	} else {
		// apps didn't have pending changes before this reconcile, but check if the status update before this call changed anything
		latestWaitingTime = GetLatestWaitingTransitionTimeOfAppset(appset)
	}

	if latestWaitingTime == nil {
		logCtx.Debug("No applications with pending revision changes, skipping reconciliation check") // Or a new app
		return true, nil
	}

	logCtx.WithField("latest_waiting_time", latestWaitingTime.Time).Info("Applications have pending revision changes, checking if reconciliation needed")
	// Check if grace period is defined, wait till its elapsed before forcing refresh
	if refreshGracePeriodSeconds > 0 {
		elapsed := time.Since(latestWaitingTime.Time)
		gracePeriod := time.Second * time.Duration(refreshGracePeriodSeconds)
		if elapsed < gracePeriod {
			logCtx.Info("Within grace period, waiting for reconciliation")
			return false, nil
		}
	}
	// Check if all applications have been reconciled since the latestWaitingTime
	allReconciled, appsNeedReconcile := checkAllApplicationsReconciled(applications, logCtx, latestWaitingTime)
	if allReconciled {
		logCtx.Info("All Applications have been reconciled, proceeding with progressive sync")
		return true, nil
	}

	// add refresh annotations to trigger reconciliation
	err := m.addRefreshAnnotationToApplications(logCtx, appsNeedReconcile, appset)
	if err != nil {
		return false, fmt.Errorf("failed to add refresh annotations: %w", err)
	}

	if len(appsNeedReconcile) > 0 {
		logCtx.Info(fmt.Sprintf("Finished adding refresh annotations to %v, waiting for application controller to reconcile them", appsNeedReconcile))
	}
	return false, nil
}

// check Applications that are in Waiting status and promote them to Pending if needed
func (m *Manager) UpdateApplicationSetApplicationStatusProgress(ctx context.Context, logCtx *log.Entry, applicationSet *argov1alpha1.ApplicationSet, appsToSync map[string]bool, appStepMap map[string]int, applications []argov1alpha1.Application) ([]argov1alpha1.ApplicationSetApplicationStatus, error) {
	now := metav1.Now()

	appStatuses := make([]argov1alpha1.ApplicationSetApplicationStatus, 0, len(applicationSet.Status.ApplicationStatus))

	// Live sync status per application. A Waiting application that is already
	// Synced never goes to Pending: Pending triggers a sync, and the Synced
	// shortcut in UpdateApplicationSetApplicationStatus already owns admission
	// for those applications (it promotes them straight to Progressing once a
	// maxUpdate slot frees up). Only applications that are not Synced need the
	// Pending step. Applications missing from this list keep the previous
	// behaviour, so direct callers without live data are unaffected.
	syncedApps := make(map[string]bool, len(applications))
	for _, app := range applications {
		if app.Status.Sync.Status == argov1alpha1.SyncStatusCodeSynced {
			syncedApps[app.Name] = true
		}
	}

	// if we have no RollingUpdate steps, clear out the existing ApplicationStatus entries
	if RollingSyncStrategyEnabled(applicationSet) {
		length := len(applicationSet.Spec.Strategy.RollingSync.Steps)

		updateCountMap := make([]int, length)
		totalCountMap := make([]int, length)

		// populate updateCountMap with counts of existing Pending and Progressing Applications.
		// Applications no step selects are excluded from both counts: they have
		// no step whose limit they could consume.
		for _, appStatus := range applicationSet.Status.ApplicationStatus {
			if step, ok := appStepMap[appStatus.Application]; ok {
				totalCountMap[step]++

				if appStatus.Status == argov1alpha1.ProgressiveSyncPending || appStatus.Status == argov1alpha1.ProgressiveSyncProgressing {
					updateCountMap[step]++
				}
			}
		}

		newPendingSteps := map[string]bool{}

		for _, appStatus := range applicationSet.Status.ApplicationStatus {
			statusLogCtx := logCtx.WithFields(log.Fields{
				"app.name":               appStatus.Application,
				"status.status":          appStatus.Status,
				"status.message":         appStatus.Message,
				"status.step":            appStatus.Step,
				"status.targetRevisions": strings.Join(appStatus.TargetRevisions, ","),
			})

			// by default allow all applications to update if maxUpdate is unset.
			// Applications no step selects have no step limit to enforce.
			step, inStep := appStepMap[appStatus.Application]
			maxUpdateAllowed := true
			if inStep {
				if maxUpdateVal, ok := m.resolveMaxUpdate(statusLogCtx, applicationSet, step, totalCountMap[step]); ok {
					if updateCountMap[step] >= maxUpdateVal {
						maxUpdateAllowed = false
						statusLogCtx.Infof("Application is not allowed to update yet, %v/%v Applications already updating in step %v", updateCountMap[step], maxUpdateVal, getAppStep(appStatus.Application, appStepMap))
					}
				}
			}

			if appStatus.Status == argov1alpha1.ProgressiveSyncWaiting && appsToSync[appStatus.Application] && maxUpdateAllowed && !syncedApps[appStatus.Application] {
				appStatus.LastTransitionTime = &now
				appStatus.Status = argov1alpha1.ProgressiveSyncPending
				appStatus.Message = "Application moved to Pending status, watching for the Application resource to start Progressing"

				statusLogCtx.WithFields(log.Fields{
					"new_status.status":          appStatus.Status,
					"new_status.message":         appStatus.Message,
					"new_status.step":            appStatus.Step,
					"new_status.targetRevisions": strings.Join(appStatus.TargetRevisions, ","),
				}).Info("Progressive sync application changed status")

				if inStep {
					updateCountMap[step]++
					newPendingSteps[appStatus.Step] = true
				}
			}

			appStatuses = append(appStatuses, appStatus)
		}

		if len(newPendingSteps) > 0 {
			stepStarts := getStepStartTimesFromStatus(applicationSet)
			needsUpdate := false
			for step := range newPendingSteps {
				existingTime, exists := stepStarts[step]
				finishedAt, finished := applicationSet.Status.StepFinishedAt[step]
				// Only begin a new measured interval for this step when it has no prior start time,
				// or when its prior interval has already completed (finishedAt at or after the
				// existing start time). Otherwise a later Pending batch within the same still-running
				// step would clobber the step's original start time.
				if !exists || (finished && !existingTime.After(finishedAt.Time)) {
					stepStarts[step] = now
					needsUpdate = true
				}
			}
			if needsUpdate {
				if setErr := m.setStepStartTimesInStatus(ctx, applicationSet, stepStarts); setErr != nil {
					return nil, fmt.Errorf("failed to set step start times in status: %w", setErr)
				}
			}
		}
	}

	err := m.dependencies.SetAppSetApplicationStatus(ctx, logCtx, applicationSet, appStatuses)
	if err != nil {
		return nil, fmt.Errorf("failed to set AppSet app status: %w", err)
	}

	return appStatuses, nil
}

func allAppStatusesHealthy(appset *argov1alpha1.ApplicationSet) bool {
	if len(appset.Status.ApplicationStatus) == 0 {
		return false
	}
	for _, appStatus := range appset.Status.ApplicationStatus {
		if appStatus.Status != argov1alpha1.ProgressiveSyncHealthy {
			return false
		}
	}
	return true
}

func (m *Manager) setRolloutStartedAt(ctx context.Context, appset *argov1alpha1.ApplicationSet, startTime time.Time) error {
	patch := appset.DeepCopy()
	t := metav1.NewTime(startTime.UTC())
	patch.Status.RolloutStartedAt = &t
	return m.Client.Status().Patch(ctx, patch, client.MergeFrom(appset))
}

func (m *Manager) setRolloutFinishedAt(ctx context.Context, appset *argov1alpha1.ApplicationSet, finishedAt time.Time) error {
	patch := appset.DeepCopy()
	t := metav1.NewTime(finishedAt.UTC())
	patch.Status.RolloutFinishedAt = &t
	return m.Client.Status().Patch(ctx, patch, client.MergeFrom(appset))
}

func (m *Manager) observeRolloutCompletion(ctx context.Context, logCtx *log.Entry, appset *argov1alpha1.ApplicationSet) {
	now := time.Now()
	if appset.Status.RolloutStartedAt == nil || (appset.Status.RolloutFinishedAt != nil &&
		appset.Status.RolloutFinishedAt.After(appset.Status.RolloutStartedAt.Time)) {
		return
	}

	if err := m.setRolloutFinishedAt(ctx, appset, now); err != nil {
		logCtx.WithError(err).Warn("Failed to set rollout finished at in status")
		return
	}
	m.dependencies.ObserveRolloutDuration(appset, now.Sub(appset.Status.RolloutStartedAt.Time)) // observe after noting FinishedAt
}

func (m *Manager) observeStepCompletions(ctx context.Context, logCtx *log.Entry, appset *argov1alpha1.ApplicationSet) {
	stepStartTimes := getStepStartTimesFromStatus(appset)
	if len(stepStartTimes) == 0 {
		return
	}
	completedSteps := getCompletedSteps(appset)
	newFinishedTimes := map[string]time.Time{}
	durations := map[string]time.Duration{}
	for step, startTime := range stepStartTimes {
		finishedAt, ok := appset.Status.StepFinishedAt[step]
		alreadyRecorded := ok && !finishedAt.IsZero() && !finishedAt.Before(&startTime)
		if completedSteps[step] && !alreadyRecorded {
			now := time.Now()
			newFinishedTimes[step] = now
			durations[step] = now.Sub(startTime.Time)
		}
	}
	if len(newFinishedTimes) == 0 {
		return
	}
	if err := m.setStepFinishedAtInStatus(ctx, appset, newFinishedTimes); err != nil {
		logCtx.WithError(err).Warn("Failed to set step finished at in status")
		return
	}
	for step, duration := range durations {
		m.dependencies.ObserveStepCompletionDuration(appset, step, duration) // observe after noting finishedAt
	}
}

func getStepStartTimesFromStatus(appset *argov1alpha1.ApplicationSet) map[string]metav1.Time {
	if appset.Status.StepStartedAt == nil {
		return map[string]metav1.Time{}
	}
	result := make(map[string]metav1.Time, len(appset.Status.StepStartedAt))
	maps.Copy(result, appset.Status.StepStartedAt)
	return result
}

func getCompletedSteps(appset *argov1alpha1.ApplicationSet) map[string]bool {
	stepHealthy := map[string]bool{}
	for _, appStatus := range appset.Status.ApplicationStatus {
		if v, ok := stepHealthy[appStatus.Step]; !ok {
			stepHealthy[appStatus.Step] = appStatus.Status == argov1alpha1.ProgressiveSyncHealthy
		} else {
			stepHealthy[appStatus.Step] = v && appStatus.Status == argov1alpha1.ProgressiveSyncHealthy
		}
	}
	return stepHealthy
}

func (m *Manager) setStepStartTimesInStatus(ctx context.Context, appset *argov1alpha1.ApplicationSet, times map[string]metav1.Time) error {
	patch := appset.DeepCopy()
	if len(times) > 0 {
		patch.Status.StepStartedAt = make(map[string]metav1.Time, len(times))
		for step, t := range times {
			patch.Status.StepStartedAt[step] = metav1.NewTime(t.UTC())
		}
	}
	return m.Client.Status().Patch(ctx, patch, client.MergeFrom(appset))
}

func (m *Manager) setStepFinishedAtInStatus(ctx context.Context, appset *argov1alpha1.ApplicationSet, times map[string]time.Time) error {
	patch := appset.DeepCopy()
	if patch.Status.StepFinishedAt == nil {
		patch.Status.StepFinishedAt = make(map[string]metav1.Time, len(times))
	}
	for step, t := range times {
		patch.Status.StepFinishedAt[step] = metav1.NewTime(t.UTC())
	}
	return m.Client.Status().Patch(ctx, patch, client.MergeFrom(appset))
}

func (m *Manager) getProgressingCondition(applicationSet *argov1alpha1.ApplicationSet) *argov1alpha1.ApplicationSetCondition {
	if !IsRollingSyncStrategy(applicationSet) {
		return nil
	}
	completedWaves := map[string]bool{}
	for _, appStatus := range applicationSet.Status.ApplicationStatus {
		if v, ok := completedWaves[appStatus.Step]; !ok {
			completedWaves[appStatus.Step] = appStatus.Status == argov1alpha1.ProgressiveSyncHealthy
		} else {
			completedWaves[appStatus.Step] = v && appStatus.Status == argov1alpha1.ProgressiveSyncHealthy
		}
	}

	isProgressing := false
	progressingStep := ""
	for i := range applicationSet.Spec.Strategy.RollingSync.Steps {
		step := strconv.Itoa(i + 1)
		isCompleted, ok := completedWaves[step]
		if !ok {
			// Step has no applications, so it is completed
			continue
		}
		if !isCompleted {
			isProgressing = true
			progressingStep = step
			break
		}
	}

	if isProgressing {
		return &argov1alpha1.ApplicationSetCondition{
			Type:    argov1alpha1.ApplicationSetConditionRolloutProgressing,
			Status:  argov1alpha1.ApplicationSetConditionStatusTrue,
			Message: "ApplicationSet is performing rollout of step " + progressingStep,
			Reason:  argov1alpha1.ApplicationSetReasonApplicationSetModified,
		}
	}

	return &argov1alpha1.ApplicationSetCondition{
		Type:    argov1alpha1.ApplicationSetConditionRolloutProgressing,
		Status:  argov1alpha1.ApplicationSetConditionStatusFalse,
		Message: "ApplicationSet Rollout has completed",
		Reason:  argov1alpha1.ApplicationSetReasonApplicationSetRolloutComplete,
	}
}

func (m *Manager) getInvalidRolloutConfig(applicationSet *argov1alpha1.ApplicationSet) *argov1alpha1.ApplicationSetCondition {
	if !IsRollingSyncStrategy(applicationSet) {
		return nil
	}
	if m.validationIssues.HasIssues() {
		return &argov1alpha1.ApplicationSetCondition{
			Type:    argov1alpha1.ApplicationSetConditionInvalidRolloutConfig,
			Status:  argov1alpha1.ApplicationSetConditionStatusTrue,
			Reason:  argov1alpha1.ApplicationSetReasonInvalidRolloutConfig,
			Message: m.validationIssues.getConditionMessage(),
		}
	}

	return &argov1alpha1.ApplicationSetCondition{
		Type:    argov1alpha1.ApplicationSetConditionInvalidRolloutConfig,
		Status:  argov1alpha1.ApplicationSetConditionStatusFalse,
		Message: "Rolling Sync Configured correctly",
		Reason:  argov1alpha1.ApplicationSetReasonValidRolloutConfig,
	}
}

func (m *Manager) updateApplicationSetApplicationStatusConditions(ctx context.Context, applicationSet *argov1alpha1.ApplicationSet, conditions []*argov1alpha1.ApplicationSetCondition, observedGeneration int64) []argov1alpha1.ApplicationSetCondition {
	// filter out nil conditions
	var filteredConditions []argov1alpha1.ApplicationSetCondition
	for _, condition := range conditions {
		if condition != nil {
			filteredConditions = append(filteredConditions, *condition)
		}
	}
	if len(filteredConditions) != 0 {
		_ = m.dependencies.SetApplicationSetStatusCondition(ctx,
			applicationSet,
			filteredConditions,
			true,
			observedGeneration,
		)
	}

	return applicationSet.Status.Conditions
}

// disableAutomatedSync clears automated sync on a RollingSync-managed Application, since the
// ApplicationSet controller triggers those syncs itself. Anything comparing a generated Application
// against its live counterpart must apply this first: the mutation lands on the written copy, so the
// live object carries automated.enabled=false while a freshly generated one leaves it unset.
func disableAutomatedSync(app *argov1alpha1.Application) {
	if app.Spec.SyncPolicy == nil || app.Spec.SyncPolicy.Automated == nil {
		return
	}
	app.Spec.SyncPolicy.Automated.Enabled = new(false)
}

// progressiveSyncOptions holds the sync flags RollingSync applies when it triggers an Application sync.
type progressiveSyncOptions struct {
	prune    bool
	strategy *argov1alpha1.SyncStrategy
}

// resolveProgressiveSyncOptions derives controller-triggered sync flags from the Application syncPolicy.
// Prune prefers automated.prune when automated sync is enabled (legacy RollingSync), otherwise
// manualDefaults.prune. applyOnly/force come from manualDefaults when that object is set.
// dryRun is intentionally ignored: a dry-run sync never leaves the Application Synced/Healthy,
// so the RollingSync step would stall and later steps would never start.
func resolveProgressiveSyncOptions(sp *argov1alpha1.SyncPolicy) progressiveSyncOptions {
	opts := progressiveSyncOptions{}
	if sp == nil {
		return opts
	}
	if sp.IsAutomatedSyncEnabled() {
		opts.prune = sp.Automated.GetPrune()
	} else if sp.ManualDefaults != nil {
		opts.prune = sp.GetPrune()
	}
	if sp.ManualDefaults != nil {
		opts.strategy = sp.GetSyncStrategy()
	}
	return opts
}

func (m *Manager) SyncDesiredApplications(logCtx *log.Entry, applicationSet *argov1alpha1.ApplicationSet, appsToSync map[string]bool, desiredApplications []argov1alpha1.Application) []argov1alpha1.Application {
	rolloutApps := []argov1alpha1.Application{}
	for i := range desiredApplications {
		syncOpts := resolveProgressiveSyncOptions(desiredApplications[i].Spec.SyncPolicy)

		// ensure that Applications generated with RollingSync do not have an automated sync policy, since the AppSet controller will handle triggering the sync operation instead
		disableAutomatedSync(&desiredApplications[i])

		appSetStatusPending := false
		var pinnedRevisions []string
		idx := utils.FindApplicationStatusIndex(applicationSet.Status.ApplicationStatus, desiredApplications[i].Name)
		if idx > -1 && applicationSet.Status.ApplicationStatus[idx].Status == argov1alpha1.ProgressiveSyncPending {
			// only trigger a sync for Applications that are in Pending status, since this is governed by maxUpdate
			appSetStatusPending = true
			// Pin the sync to the revision recorded when this step was unblocked, so a commit that
			// lands mid-rollout cannot hijack a step that is already in flight. See needsReconcile /
			// UpdateApplicationSetApplicationStatus for how TargetRevisions is kept in sync with
			// app.Status.Sync.Revision(s) independent of RollingSync gating.
			pinnedRevisions = applicationSet.Status.ApplicationStatus[idx].TargetRevisions
		}

		// check appsToSync to determine which Applications are ready to be updated and which should be skipped
		if appsToSync[desiredApplications[i].Name] && appSetStatusPending {
			logCtx.Infof("triggering sync for application: %v, prune=%v force=%v",
				desiredApplications[i].Name, syncOpts.prune, syncOpts.strategy != nil && syncOpts.strategy.Force())

			desiredApplications[i] = syncApplication(desiredApplications[i], syncOpts, pinnedRevisions)
			m.dependencies.RecordProgressiveSyncTriggered(applicationSet, applicationSet.Status.ApplicationStatus[idx].Step)
		}

		rolloutApps = append(rolloutApps, desiredApplications[i])
	}
	return rolloutApps
}

// used by the RollingSync Progressive Sync strategy to trigger a sync of a particular Application resource
// revisions pins the sync to the revision(s) recorded on the appset's ApplicationStatus at the time this
// step was unblocked, so a commit landing while this step is queued or in flight cannot cause it to sync
// against a newer, unvalidated revision than the one the rollout is progressing.
func syncApplication(application argov1alpha1.Application, opts progressiveSyncOptions, revisions []string) argov1alpha1.Application {
	operation := argov1alpha1.Operation{
		InitiatedBy: argov1alpha1.OperationInitiator{
			Username:  "applicationset-controller",
			Automated: true,
		},
		Info: []*argov1alpha1.Info{
			{
				Name:  "Reason",
				Value: "ApplicationSet RollingSync triggered a sync of this Application resource",
			},
		},
		Sync: &argov1alpha1.SyncOperation{
			Prune:        opts.prune,
			SyncStrategy: opts.strategy,
		},
		// Set a retry limit of 5, aligning with the default in Argo CD's appcontroller auto-sync behavior.
		// This provides consistency for retry behavior across controllers.
		// See: https://github.com/argoproj/argo-cd/blob/af9ebac0bb35dc16eb034c1cefaf7c92d1029927/controller/appcontroller.go#L2126
		Retry: argov1alpha1.RetryStrategy{Limit: 5},
	}

	if application.Spec.HasMultipleSources() {
		operation.Sync.Revisions = revisions
	} else if len(revisions) > 0 {
		operation.Sync.Revision = revisions[0]
	}

	if application.Spec.SyncPolicy != nil {
		if application.Spec.SyncPolicy.Retry != nil {
			operation.Retry = *application.Spec.SyncPolicy.Retry
		}
		if application.Spec.SyncPolicy.SyncOptions != nil {
			operation.Sync.SyncOptions = application.Spec.SyncPolicy.SyncOptions
		}
	}
	application.Operation = &operation

	return application
}
