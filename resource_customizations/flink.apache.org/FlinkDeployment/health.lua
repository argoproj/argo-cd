local health_status = {}

local status = obj.status
local job_spec = obj.spec ~= nil and obj.spec.job or nil
local job_suspended = job_spec ~= nil and job_spec.state == "suspended"

local function error_message()
  if status.error ~= nil and status.error ~= "" then
    return status.error
  end
  if status.reconciliationStatus ~= nil then
    return status.reconciliationStatus.error
  end
  return nil
end

if status ~= nil then
  -- The JobManager deployment status reflects the live state of the cluster, so it is
  -- checked before the reconciliation state, which stays DEPLOYED after a failure.
  if status.jobManagerDeploymentStatus == "ERROR" then
    health_status.status = "Degraded"
    health_status.message = error_message()
    return health_status
  end

  if status.jobManagerDeploymentStatus == "DEPLOYED_NOT_READY" or status.jobManagerDeploymentStatus == "DEPLOYING" then
    health_status.status = "Progressing"
    health_status.message = "Waiting for deploying"
    return health_status
  end
end

if status ~= nil and status.reconciliationStatus ~= nil then
  local reconciliation = status.reconciliationStatus
  local job_state = status.jobStatus ~= nil and status.jobStatus.state or nil

  if job_state == "FAILED" and not job_suspended and reconciliation.state ~= "UPGRADING" then
    health_status.status = "Degraded"
    health_status.message = error_message() or "Job has failed"
    return health_status
  end

  if reconciliation.success or reconciliation.state == "DEPLOYED" then
    if obj.metadata ~= nil and obj.metadata.generation ~= nil and status.observedGeneration ~= nil
        and obj.metadata.generation ~= status.observedGeneration then
      if status.error ~= nil and status.error ~= "" then
        health_status.status = "Degraded"
        health_status.message = status.error
      else
        health_status.status = "Progressing"
        health_status.message = "Waiting for Flink operator to observe the latest generation"
      end
      return health_status
    end

    if job_spec ~= nil and not job_suspended and job_state ~= "RUNNING" and job_state ~= "FINISHED" then
      health_status.status = "Progressing"
      if job_state ~= nil then
        health_status.message = "Job is " .. job_state
      else
        health_status.message = "Waiting for job to start"
      end
      return health_status
    end

    health_status.status = "Healthy"
    return health_status
  end
end

-- A FlinkDeployment submitted with `job.state: suspended` is never deployed: the
-- operator returns before its first deployment, so no `lastReconciledSpec` is ever
-- recorded, `reconciliationStatus` keeps its default `UPGRADING` state and
-- `jobManagerDeploymentStatus` stays `MISSING`. The deployment already is in its
-- desired state, so waiting for the operator here would keep it Progressing forever.
-- A job suspended after it had been deployed is not matched here: it records a
-- `lastReconciledSpec` and is still converging, so it stays Progressing.
if job_suspended
    and (status == nil or status.reconciliationStatus == nil
      or status.reconciliationStatus.lastReconciledSpec == nil) then
  health_status.status = "Healthy"
  health_status.message = "Job is suspended"
  return health_status
end

health_status.status = "Progressing"
health_status.message = "Waiting for Flink operator"
return health_status
