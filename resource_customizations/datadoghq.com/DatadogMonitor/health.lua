-- Reference CRD can be found here:
-- https://github.com/DataDog/helm-charts/blob/main/charts/datadog-crds/templates/datadoghq.com_datadogmonitors_v1.yaml
--
-- The Datadog Operator sets the Error condition to True whenever a reconcile fails, including
-- transient API errors while it polls the state of a monitor that already exists. Only failures
-- that leave Datadog without the monitor, or with an outdated definition of it, are Degraded.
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
local syncStatus = obj.status.monitorStateSyncStatus

local errorCondition = getCondition(conditions, "Error")
if errorCondition ~= nil and errorCondition.status == "True" then
  if not hasID then
    hs.status = "Degraded"
    hs.message = "The monitor could not be created in Datadog: " .. (errorCondition.message or "unknown error")
    return hs
  end
  if syncStatus == "error validating monitor" or syncStatus == "error updating monitor" then
    hs.status = "Degraded"
    hs.message = "The monitor could not be updated in Datadog: " .. (errorCondition.message or syncStatus)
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
