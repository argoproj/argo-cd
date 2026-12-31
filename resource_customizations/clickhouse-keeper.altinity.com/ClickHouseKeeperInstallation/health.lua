local hs = {}
if obj.status ~= nil and obj.status.status ~= nil then
  -- The operator sets status.observedGeneration (0.28.1 and later) when a
  -- reconcile ends. While it differs from metadata.generation, status.status
  -- does not describe the current spec.
  local observed = obj.status.observedGeneration
  if observed ~= nil and obj.metadata.generation ~= nil and observed ~= obj.metadata.generation then
    hs.status = "Progressing"
    hs.message = "Waiting for ClickHouseKeeper installation to reconcile generation " .. obj.metadata.generation
    return hs
  end
  if obj.status.status == "Completed" then
    hs.status = "Healthy"
    hs.message = "ClickHouseKeeper installation completed successfully"
  elseif obj.status.status == "InProgress" then
    hs.status = "Progressing"
    hs.message = "ClickHouseKeeper installation in progress"
  else
    hs.status = "Degraded"
    hs.message = "ClickHouseKeeper status: " .. obj.status.status
  end
else
  hs.status = "Progressing"
  hs.message = "ClickHouseKeeper status not yet available"
end
return hs 