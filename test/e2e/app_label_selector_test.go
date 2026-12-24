package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	. "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"

	. "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/test/e2e/fixture"
	. "github.com/argoproj/argo-cd/v3/test/e2e/fixture/app"
)

// TestControllerReconcilesOnlyAppsMatchingLabelSelector tests that a controller started with an application
// label selector reconciles matching applications, ignores the others, and picks an application up once it is
// relabelled to match.
func TestControllerReconcilesOnlyAppsMatchingLabelSelector(t *testing.T) {
	if fixture.IsRemote() {
		t.Skip("At the moment this test only works when not in cluster")
	}

	ctx := Given(t)
	require.NoError(t, fixture.RestartProcess(fixture.ApplicationControllerProcName, map[string]string{
		"ARGOCD_APPLICATION_CONTROLLER_APPLICATION_LABEL_SELECTOR": "shard=a",
	}))

	ctx.
		Path("shards-sync-assigned-apps/app-1").
		Name("label-selector-match").
		When().
		CreateApp("--label=shard=a").
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(ResourceHealthIs("ConfigMap", "app-1-cm", health.HealthStatusHealthy))

	ignored := GivenWithSameState(ctx).
		Path("shards-sync-assigned-apps/app-2").
		Timeout(5).
		Name("label-selector-no-match").
		When().
		IgnoreErrors().
		CreateApp("--label=shard=b").
		Sync().
		Then().
		Expect(OperationPhaseIs(OperationRunning)).
		Expect(ResourceHealthIs("ConfigMap", "app-2-cm", health.HealthStatusMissing))

	ignored.And(func(app *Application) {
		_, err := fixture.AppClientset.ArgoprojV1alpha1().Applications(app.Namespace).Patch(
			t.Context(), app.Name, types.MergePatchType, []byte(`{"metadata":{"labels":{"shard":"a"}}}`), metav1.PatchOptions{})
		require.NoError(t, err)
	}).
		Expect(OperationPhaseIs(OperationSucceeded)).
		Expect(SyncStatusIs(SyncStatusCodeSynced)).
		Expect(ResourceHealthIs("ConfigMap", "app-2-cm", health.HealthStatusHealthy))
}
