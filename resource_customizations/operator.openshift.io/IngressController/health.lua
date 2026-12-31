-- healthcheck for IngressController resources
local hs = {}
if obj.status ~= nil then
  if obj.status.conditions ~= nil then
      -- if the status conditions are present, iterate over them and check their status
    for _, condition in pairs(obj.status.conditions) do
      if condition.type == "Degraded" and condition.status == "True" then
        hs.status = "Degraded"
        hs.message = condition.message
        return hs
      elseif condition.type == "DeploymentReplicasAllAvailable" and condition.status == "False" and hs.status ~= "Progressing" then
        hs.status = "Progressing"
        hs.message =  condition.message
      elseif condition.type == "Progressing" and condition.status == "True" and hs.status ~= "Progressing" then
        hs.status = "Progressing"
        hs.message =  condition.reason
      elseif condition.type == "Available" and condition.status == "True" and hs.status == nil then
        hs.status = "Healthy"
        hs.message = "IngressController is available"
      end
    end
  end
end

if hs.status ~= nil then
  return hs
end

-- default status when none of the previous condition matches
hs.status = "Progressing"
hs.message = "Status of IngressController is not known yet"
return hs
