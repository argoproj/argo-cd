package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/argoproj/argo-cd/v3/controller/hydrator"
	"github.com/argoproj/argo-cd/v3/controller/hydrator/types"
	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	argoutil "github.com/argoproj/argo-cd/v3/util/argo"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

/**
This file implements the hydrator.Dependencies interface for the ApplicationController.

Hydration logic does not belong in this file. The methods here should be "bookkeeping" methods that keep hydration work
in the hydrator and app controller work in the app controller. The only purpose of this file is to provide the hydrator
safe, minimal access to certain app controller functionality to avoid duplicate code.
*/

func (ctrl *ApplicationController) GetProcessableAppProj(app *appv1.Application) (*appv1.AppProject, error) {
	return ctrl.getAppProj(app)
}

// GetProcessableApps returns a list of applications that are processable by the controller.
func (ctrl *ApplicationController) GetProcessableApps() (*appv1.ApplicationList, error) {
	// getAppList already filters out applications that are not processable by the controller.
	return ctrl.getAppList(metav1.ListOptions{})
}

// GetAppsByHydrationDestination returns the processable applications indexed under the given
// hydrator.HydrationDestinationKey, read from the application informer cache.
func (ctrl *ApplicationController) GetAppsByHydrationDestination(destinationKey string) ([]*appv1.Application, error) {
	objs, err := ctrl.appInformer.GetIndexer().ByIndex(hydrationDestinationIndex, destinationKey)
	if err != nil {
		return nil, fmt.Errorf("failed to look up applications by hydration destination: %w", err)
	}
	apps := make([]*appv1.Application, 0, len(objs))
	for _, obj := range objs {
		if app, ok := obj.(*appv1.Application); ok {
			apps = append(apps, app)
		}
	}
	return apps, nil
}

func (ctrl *ApplicationController) hydrationDestinationIndexFunc(obj any) ([]string, error) {
	app, ok := obj.(*appv1.Application)
	if !ok || !ctrl.isAppNamespaceAllowed(app) {
		return nil, nil
	}
	if key := hydrator.HydrationDestinationKey(app); key != "" {
		return []string{key}, nil
	}
	return nil, nil
}

func (ctrl *ApplicationController) EvaluateAppRevisionsChanges(ctx context.Context, app *appv1.Application, source appv1.ApplicationSource, revision string, project *appv1.AppProject, noRevisionCache bool) (bool, string, error) {
	sources := []appv1.ApplicationSource{source}
	revisions := []string{revision}

	hasChanges, resolvedRevisions, err := ctrl.appStateManager.EvaluateAppRevisionsChanges(ctx, app, sources, revisions, project, false, noRevisionCache)
	if err != nil {
		return false, "", err
	}
	if len(resolvedRevisions) != 1 {
		return false, "", fmt.Errorf("expected exactly one resolved revision for single source, got %d", len(resolvedRevisions))
	}
	if resolvedRevisions[0] == "" {
		return false, "", errors.New("resolved revision is empty for dry source")
	}
	return hasChanges, resolvedRevisions[0], nil
}

func (ctrl *ApplicationController) GetRepoObjs(ctx context.Context, app *appv1.Application, drySource appv1.ApplicationSource, revision string, project *appv1.AppProject) ([]*unstructured.Unstructured, *apiclient.ManifestResponse, error) {
	drySources := []appv1.ApplicationSource{drySource}
	dryRevisions := []string{revision}

	appLabelKey, err := ctrl.settingsMgr.GetAppInstanceLabelKey()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get app instance label key: %w", err)
	}

	// FIXME: use cache and revision cache
	objs, resp, _, err := ctrl.appStateManager.GetRepoObjs(ctx, app, drySources, appLabelKey, dryRevisions, true, true, project.EffectiveSourceIntegrity(), project, false)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get repo objects: %w", err)
	}

	trackingMethod, err := ctrl.settingsMgr.GetTrackingMethod()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get tracking method: %w", err)
	}
	for _, obj := range objs {
		if err := argoutil.NewResourceTracking().RemoveAppInstance(obj, trackingMethod); err != nil {
			return nil, nil, fmt.Errorf("failed to remove the app instance value: %w", err)
		}
	}

	if len(resp) != 1 {
		return nil, nil, fmt.Errorf("expected one manifest response, got %d", len(resp))
	}

	return objs, resp[0], nil
}

func (ctrl *ApplicationController) GetWriteCredentials(ctx context.Context, repoURL string, project string) (*appv1.Repository, error) {
	return ctrl.db.GetWriteRepository(ctx, repoURL, project)
}

func (ctrl *ApplicationController) RequestAppRefresh(appName string, appNamespace string) error {
	// We request a refresh by setting the annotation instead of by adding it to the refresh queue, because there is no
	// guarantee that the hydrator is running on the same controller shard as is processing the application.

	// This function is called for each app after a hydrate operation is completed so that the app controller can pick
	// up the newly-hydrated changes. So we pass nil hydrateType to avoid a hydrate loop.
	_, err := argoutil.RefreshApp(ctrl.applicationClientset.ArgoprojV1alpha1().Applications(appNamespace), appName, appv1.RefreshTypeNormal, nil)
	if err != nil {
		return fmt.Errorf("failed to request app refresh: %w", err)
	}
	return nil
}

func (ctrl *ApplicationController) PersistHydrationStatus(orig *appv1.Application, newStatus *appv1.SourceHydratorStatus) {
	status := orig.Status.DeepCopy()
	status.SourceHydrator = *newStatus
	ctrl.persistAppStatus(context.Background(), orig, status)
}

// PersistHydrationBaseline repairs a skipped hydration without rewriting the operation
// or its timestamps. Return the patch error so the hydrator can keep the request pending.
func (ctrl *ApplicationController) PersistHydrationBaseline(app *appv1.Application, drySHA string) error {
	var before, after appv1.Application
	before.Status.SourceHydrator.LastComparedDryRevision = app.Status.SourceHydrator.LastComparedDryRevision
	after.Status.SourceHydrator.LastComparedDryRevision = drySHA
	patch, modified, err := createMergePatch(&before, &after)
	if err != nil || !modified {
		return err
	}
	_, err = ctrl.PatchAppWithWriteBack(context.Background(), app.Name, app.Namespace, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func (ctrl *ApplicationController) AddHydrationQueueItem(key types.HydrationQueueKey) {
	ctrl.hydrationQueue.AddRateLimited(key)
}

func (ctrl *ApplicationController) RetryHydrationQueueItem(key types.HydrationQueueKey) {
	// Per-item backoff is disabled by default. Avoid a tight loop while the API is unavailable.
	ctrl.hydrationQueue.AddAfter(key, 10*time.Second)
}

func (ctrl *ApplicationController) GetHydratorCommitMessageTemplate() (string, error) {
	sourceHydratorCommitMessageKey, err := ctrl.settingsMgr.GetSourceHydratorCommitMessageTemplate()
	if err != nil {
		return "", fmt.Errorf("failed to get sourceHydrator commit message template key: %w", err)
	}

	return sourceHydratorCommitMessageKey, nil
}

func (ctrl *ApplicationController) GetHydratorReadmeMessageTemplate() (string, error) {
	readmeTemplate, err := ctrl.settingsMgr.GetHydratorReadmeTemplate()
	if err != nil {
		return "", fmt.Errorf("failed to get sourceHydrator README message template: %w", err)
	}

	return readmeTemplate, nil
}

func (ctrl *ApplicationController) GetCommitAuthorName() (string, error) {
	authorName, err := ctrl.settingsMgr.GetCommitAuthorName()
	if err != nil {
		return "", fmt.Errorf("failed to get commit author name: %w", err)
	}
	return authorName, nil
}

func (ctrl *ApplicationController) GetCommitAuthorEmail() (string, error) {
	authorEmail, err := ctrl.settingsMgr.GetCommitAuthorEmail()
	if err != nil {
		return "", fmt.Errorf("failed to get commit author email: %w", err)
	}
	return authorEmail, nil
}

func (ctrl *ApplicationController) RemoveHydrationAnnotations(app *appv1.Application) {
	// Remove the nil check in handleRefreshAnnotation when hydrator gets tracing support
	//nolint:staticcheck // nil context is intentional here
	ctrl.handleRefreshAnnotation(nil, app, appv1.AnnotationKeyHydrate, appv1.AnnotationKeyHydrateTimestamp)
}
