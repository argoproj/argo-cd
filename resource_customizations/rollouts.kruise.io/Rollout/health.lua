hs={ status = "Progressing", message = "Rollout is still progressing" }

if obj.status ~= nil and obj.metadata.generation == obj.status.observedGeneration then

    -- Canary rollouts report their steps in canaryStatus and blue-green rollouts in blueGreenStatus.
    -- Neither is set before the controller has found the workload.
    local stepStatus = obj.status.canaryStatus or obj.status.blueGreenStatus
    if stepStatus == nil then
        return hs
    end

    if stepStatus.currentStepState == "StepUpgrade" and obj.status.phase == "Progressing" then
        hs.status = "Progressing"
        hs.message = "Rollout is still progressing"
        return hs
    end

    if stepStatus.currentStepState == "StepPaused" and obj.status.phase == "Progressing" then
        hs.status = "Suspended"
        hs.message = "Rollout is Paused need manual intervention"
        return hs
    end

    if stepStatus.currentStepState == "Completed" and obj.status.phase == "Healthy" then
        hs.status = "Healthy"
        hs.message = "Rollout is Completed"
        return hs
    end

    if stepStatus.currentStepState == "StepPaused" and (obj.status.phase == "Terminating" or obj.status.phase == "Disabled") then
        hs.status = "Degraded"
        hs.message = "Rollout is Disabled or Terminating"
        return hs
    end

end

return hs
