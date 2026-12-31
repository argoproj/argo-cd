
-- if UID not yet created, we are progressing
if obj.status == nil or obj.status.uid == "" then
  return {
    status = "Progressing",
    message = "",
  }
end

-- NoMatchingInstances distinguishes if we are healthy or degraded
if obj.status.NoMatchingInstances then
  return {
    status = "Degraded",
    message = "can't find matching grafana instance",
  }
end

if obj.status.conditions ~= nil then
  for _, condition in ipairs(obj.status.conditions) do
    if (condition.type == "InvalidSpec" and condition.status == "True") or
        (condition.type == "DatasourceSynchronized" and condition.status == "False") then
      return {
        status = "Degraded",
        message = condition.message,
      }
    end
  end
end

return {
  status = "Healthy",
  message = "",
}