hs={ status = "Progressing", message = "Waiting for initialization" }

if obj.status ~= nil then
    -- these counters are omitempty, so they are missing when they are 0
    local updatedAvailableReplicas = obj.status.updatedAvailableReplicas or 0
    local replicas = obj.status.replicas or 0

    if obj.metadata.generation == obj.status.observedGeneration then

        if obj.spec.updateStrategy.rollingUpdate.paused == true then
            hs.status = "Suspended"
            hs.message = "Statefulset is paused"
            return hs
        elseif obj.spec.updateStrategy.rollingUpdate.partition ~= nil and obj.spec.updateStrategy.rollingUpdate.partition ~= 0 and obj.metadata.generation > 1 then
            if (obj.status.updatedReplicas or 0) > (replicas - obj.spec.updateStrategy.rollingUpdate.partition) then
                hs.status = "Suspended"
                hs.message = "Statefulset needs manual intervention"
                return hs
            end

        elseif updatedAvailableReplicas == replicas and (replicas > 0 or obj.spec.replicas == 0) then
            hs.status = "Healthy"
            hs.message = "All Statefulset workloads are ready and updated"    
            return hs
        
        else
            if updatedAvailableReplicas ~= replicas then
                hs.status = "Degraded"
                hs.message = "Some replicas are not ready or available"
                return hs
            end
        end

    end

end

return hs
