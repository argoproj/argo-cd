package health

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

const annotationKStatusHealth = "argocd.argoproj.io/kstatus-health"

func getKStatusHealth(obj *unstructured.Unstructured) (*HealthStatus, error) {
	if obj.GetAnnotations()[annotationKStatusHealth] != "true" {
		return nil, nil
	}

	result, err := status.Compute(obj)
	if err != nil {
		return nil, fmt.Errorf("failed to compute kstatus: %w", err)
	}

	health := &HealthStatus{Message: result.Message}
	switch result.Status {
	case status.CurrentStatus:
		health.Status = HealthStatusHealthy
	case status.InProgressStatus, status.TerminatingStatus:
		health.Status = HealthStatusProgressing
	case status.FailedStatus:
		health.Status = HealthStatusDegraded
	case status.NotFoundStatus:
		health.Status = HealthStatusMissing
	default:
		health.Status = HealthStatusUnknown
	}
	return health, nil
}
