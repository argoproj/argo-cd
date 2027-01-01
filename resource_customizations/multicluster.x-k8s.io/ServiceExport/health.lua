-- ServiceExport is part of the Multicluster Services API (MCS-API). It declares
-- that a Service of the same name and namespace should be exported to other
-- clusters in the ClusterSet.
-- See https://multicluster.sigs.k8s.io/concepts/multicluster-services-api/ for
-- more information.
--
-- The API of ServiceExport and the different standard conditions can be found
-- here: https://github.com/kubernetes-sigs/mcs-api/blob/master/pkg/apis/v1beta1/serviceexport.go.
--
-- Note that the analog ServiceImports resources are created and managed by an
-- MCS controller in response to ServiceExports in different clusters, so they
-- are normally neither tracked nor in the tree of another resource tracked by
-- Argo CD. We therefore shouldn't need a health check in Argo CD for them.

local hs = {status = "Progressing", message = "Waiting for ServiceExport status"}

if obj.status == nil or obj.status.conditions == nil then
  return hs
end


local ready = {}
local valid = {}
local conflict = {}
for _, condition in ipairs(obj.status.conditions) do
  if condition.type == "Ready" then
    ready = condition
  elseif condition.type == "Valid" then
    valid = condition
  elseif condition.type == "Conflict" then
    conflict = condition
  end
end

local objGeneration = obj.metadata and obj.metadata.generation
local function isStale(condition)
  local condGeneration = condition.observedGeneration
  return objGeneration ~= nil and condGeneration ~= nil and condGeneration > 0 and condGeneration ~= objGeneration
end

local function message(condition, fallback)
  if condition.message ~= nil and condition.message ~= "" then
    return condition.message
  end
  return fallback
end

if valid.status == "False" and not isStale(valid) then
  hs.status = "Degraded"
  hs.message = message(valid, "The Service or its ServiceExport is invalid")
  return hs
end
if conflict.status == "True" and not isStale(conflict) then
  hs.status = "Degraded"
  hs.message = message(conflict, "The exported Service conflict with other clusters Services")
  return hs
end

for _, condition in ipairs({ready, valid, conflict}) do
  if isStale(condition) then
    hs.status = "Progressing"
    hs.message = "Waiting for ServiceExport reconciliation"
    return hs
  end
end

if ready.status == "True" then
  hs.status = "Healthy"
  hs.message = message(ready, "The Service has been exported")
elseif ready.reason == "Pending" then
  hs.status = "Progressing"
  hs.message = message(ready, "Waiting for the Service to be exported")
elseif ready.status == "False" then
  hs.status = "Degraded"
  hs.message = message(ready, "The Service export failed")
elseif obj.apiVersion == "multicluster.x-k8s.io/v1alpha1" and
  ready.type ~= "Ready" and valid.status == "True" then
  -- MCS-API did not originally formalize the Ready condition, so older
  -- implementations may report only the Valid condition among the standard conditions.
  hs.status = "Healthy"
  hs.message = message(valid, "The Service and its ServiceExport is valid")
  return hs
end

return hs
