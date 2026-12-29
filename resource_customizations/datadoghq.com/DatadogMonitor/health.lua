-- Reference CRD can be found here:
-- https://github.com/DataDog/helm-charts/blob/main/charts/datadog-crds/templates/datadoghq.com_datadogmonitors_v1.yaml
--
-- The Datadog Operator sets the Error condition to True whenever a reconcile fails, including
-- transient API errors while it reads a monitor that already exists ("error getting monitor").
-- Every other error means Datadog doesn't have the monitor, or has an outdated definition of it:
-- creating, validating or updating it failed. This includes recreating a monitor that was deleted
-- in Datadog, where the operator keeps the old ID and reports the error of the failed create.
-- The monitor's own alert state (status.monitorState) is not the health of the resource.

local hs = {}

local function getCondition(conditions, conditionType)
  if conditions == nil then
    return nil
  end
  for _, condition in ipairs(conditions) do
    if condition.type == conditionType then
      return condition
    end
  end
  return nil
end

if obj.status == nil then
  hs.status = "Progressing"
  hs.message = "Waiting for the Datadog Operator to create the monitor"
  return hs
end

local conditions = obj.status.conditions

local orphaned = getCondition(conditions, "Orphaned")
if orphaned ~= nil and orphaned.status == "True" then
  hs.status = "Healthy"
  hs.message = orphaned.message or "The Datadog Operator does not manage this monitor"
  return hs
end

local hasID = obj.status.id ~= nil and obj.status.id ~= 0

local errorCondition = getCondition(conditions, "Error")
if errorCondition ~= nil and errorCondition.status == "True" then
  local message = errorCondition.message or "unknown error"
  if not hasID then
    hs.status = "Degraded"
    hs.message = "The monitor could not be created in Datadog: " .. message
    return hs
  end
  if string.find(message, "error getting monitor", 1, true) ~= 1 then
    hs.status = "Degraded"
    hs.message = "The monitor could not be synced to Datadog: " .. message
    return hs
  end
end

if not hasID then
  hs.status = "Progressing"
  hs.message = "Waiting for the Datadog Operator to create the monitor"
  return hs
end

hs.status = "Healthy"
hs.message = "DatadogMonitor is in sync with Datadog"
return hs
