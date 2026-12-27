local actions = {}
local phase = nil
if obj.status ~= nil then
    phase = obj.status.phase
end
actions["terminate"] = {["disabled"] = (obj.spec.terminate or
    phase == "Successful" or
    phase == "Failed" or
    phase == "Error" or
    phase == "Inconclusive"
)}
return actions
