local hs = {}
if obj.status ~= nil and obj.status.conditions ~= nil then
  for _, c in ipairs(obj.status.conditions) do
    if c.type == "Ready" then
      if c.observedGeneration ~= nil and obj.metadata.generation ~= nil and c.observedGeneration < obj.metadata.generation then
        break
      end
      hs.message = c.message or ""
      if c.status == "True" then
        hs.status = "Healthy"
      elseif c.reason == "Progressing" or c.reason == "Dependency" then
        hs.status = "Progressing"
      else
        hs.status = "Degraded"
      end
      return hs
    end
  end
end
hs.status = "Progressing"
hs.message = "Waiting for the NetBird operator"
return hs
