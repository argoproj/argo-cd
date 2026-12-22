local health_status = {}

health_status.status = "Progressing"
health_status.message = "Waiting for DynamoGraphDeployment to report status..."

if obj.status == nil then
  return health_status
end

-- The Dynamo operator summarizes the graph in status.state (initializing,
-- pending, successful, failed) and in a "Ready" condition. Ready is False with
-- reason rolling_update_in_progress while a rolling update runs, and state is
-- failed while a component crash-loops or the graph cannot be reconciled.
local ready = nil
if obj.status.conditions ~= nil then
  for _, condition in ipairs(obj.status.conditions) do
    if condition.type == "Ready" then
      ready = condition
    end
  end
end

local generation = nil
if obj.metadata ~= nil then
  generation = obj.metadata.generation
end

local message = nil
if ready ~= nil and ready.message ~= nil and ready.message ~= "" then
  message = ready.message
end

-- When reconciling a new generation fails, the operator records the failure in
-- the Ready condition (with the new observedGeneration) but leaves
-- status.observedGeneration at the previous generation, so check this before
-- the staleness check below.
if obj.status.state == "failed" and ready ~= nil and ready.observedGeneration ~= nil and ready.observedGeneration == generation then
  health_status.status = "Degraded"
  health_status.message = message or "DynamoGraphDeployment failed"
  return health_status
end

-- Right after a spec change the status still describes the previous
-- generation: a stale Ready=True must not be reported as Healthy.
if generation ~= nil then
  local stale = false
  if obj.status.observedGeneration ~= nil and obj.status.observedGeneration ~= generation then
    stale = true
  end
  if ready ~= nil and ready.observedGeneration ~= nil and ready.observedGeneration ~= generation then
    stale = true
  end
  if stale then
    health_status.message = "Waiting for DynamoGraphDeployment reconciliation (generation mismatch)"
    return health_status
  end
end

if obj.status.state == "failed" then
  health_status.status = "Degraded"
  health_status.message = message or "DynamoGraphDeployment failed"
  return health_status
end

if ready == nil then
  return health_status
end

if ready.status == "True" then
  health_status.status = "Healthy"
  health_status.message = message or "DynamoGraphDeployment is ready"
  return health_status
end

health_status.message = message or ("DynamoGraphDeployment is " .. (obj.status.state or "not ready"))
return health_status
