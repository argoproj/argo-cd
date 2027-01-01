-- AtlasMigration follows kstatus since Atlas Operator v0.7.16. Older versions only set the Ready condition.
-- https://github.com/ariga/atlas-operator/blob/v0.10.0/api/v1alpha1/atlasmigration_types.go
hs = {}

local function getCondition(obj, conditionType)
  if obj.status ~= nil and obj.status.conditions ~= nil then
    for _, condition in ipairs(obj.status.conditions) do
      if condition.type == conditionType then
        return condition
      end
    end
  end
  return nil
end

local ready = getCondition(obj, "Ready")
local reconciling = getCondition(obj, "Reconciling")

if ready == nil or (obj.status.observedGeneration ~= nil and obj.status.observedGeneration ~= obj.metadata.generation) then
  hs.status = "Progressing"
  hs.message = "Waiting for Atlas Operator"
  return hs
end

if ready.status == "True" then
  hs.status = "Healthy"
  hs.message = ready.reason
  return hs
end

if ready.reason == "Reconciling" or (reconciling ~= nil and reconciling.status == "True") then
  hs.status = "Progressing"
else
  hs.status = "Degraded"
end

hs.message = ready.reason

return hs

