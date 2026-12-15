package controllers

import (
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	crtclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"

	appsetmetrics "github.com/argoproj/argo-cd/v3/applicationset/metrics"
	"github.com/argoproj/argo-cd/v3/applicationset/progressivesync"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	appfake "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned/fake"
)

func TestPerformProgressiveSyncsConcurrentInvalidRolloutConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	reconciledAt := metav1.NewTime(time.Now().Add(5 * time.Minute))

	newAppSet := func(name string, maxUpdate intstr.IntOrString) v1alpha1.ApplicationSet {
		return v1alpha1.ApplicationSet{
			Name: name, Namespace: "argocd", Generation: 1,
			Spec: v1alpha1.ApplicationSetSpec{
				Strategy: &v1alpha1.ApplicationSetStrategy{
					Type: "RollingSync",
					RollingSync: &v1alpha1.ApplicationSetRolloutStrategy{
						Steps: []v1alpha1.ApplicationSetRolloutStep{{
							MatchExpressions: []v1alpha1.ApplicationMatchExpression{{
								Key:      "appset",
								Operator: "In",
								Values:   []string{name},
							}},
							MaxUpdate: &maxUpdate,
						}},
					},
				},
			},
		}
	}
	newApp := func(appSetName string) v1alpha1.Application {
		return v1alpha1.Application{
			Name:      appSetName + "-app",
			Namespace: "argocd",
			Labels:    map[string]string{"appset": appSetName},
			Status: v1alpha1.ApplicationStatus{
				ReconciledAt: &reconciledAt,
				Health:       v1alpha1.AppHealthStatus{Status: health.HealthStatusHealthy},
				Sync:         v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync, Revision: "revision1"},
			},
		}
	}

	invalidAppSet := newAppSet("invalid", intstr.FromString("0.5%"))
	validAppSet := newAppSet("valid", intstr.FromInt(1))
	invalidApp := newApp("invalid")
	validApp := newApp("valid")

	client := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&invalidAppSet, &validAppSet, &invalidApp, &validApp).
		WithStatusSubresource(&v1alpha1.ApplicationSet{}).Build()
	r := ApplicationSetReconciler{Client: client, Scheme: scheme, Metrics: appsetmetrics.NewFakeAppsetMetrics()}
	manager := progressivesync.NewManager(client, client, appfake.NewSimpleClientset(&invalidApp, &validApp), &r)

	reconcile := func(appSet v1alpha1.ApplicationSet, app v1alpha1.Application) error {
		_, err := manager.PerformProgressiveSyncs(t.Context(), log.NewEntry(log.StandardLogger()), appSet,
			[]v1alpha1.Application{app}, []v1alpha1.Application{app}, 0, appSet.Generation)
		return err
	}
	invalidRolloutConfig := func(name string) v1alpha1.ApplicationSetCondition {
		var persisted v1alpha1.ApplicationSet
		require.NoError(t, client.Get(t.Context(), crtclient.ObjectKey{Namespace: "argocd", Name: name}, &persisted))
		for _, condition := range persisted.Status.Conditions {
			if condition.Type == v1alpha1.ApplicationSetConditionInvalidRolloutConfig {
				return condition
			}
		}
		require.Failf(t, "condition not found", "ApplicationSet %s has no InvalidRolloutConfig condition", name)
		return v1alpha1.ApplicationSetCondition{}
	}

	for i := range 50 {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Go(func() { errs[0] = reconcile(invalidAppSet, invalidApp) })
		wg.Go(func() { errs[1] = reconcile(validAppSet, validApp) })
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])

		invalid := invalidRolloutConfig("invalid")
		valid := invalidRolloutConfig("valid")
		require.Equal(t, v1alpha1.ApplicationSetConditionStatusTrue, invalid.Status, "iteration %d: %s", i, invalid.Message)
		require.Equal(t, v1alpha1.ApplicationSetConditionStatusFalse, valid.Status, "iteration %d: %s", i, valid.Message)
		assert.Contains(t, invalid.Message, "0.5%")
	}
}
