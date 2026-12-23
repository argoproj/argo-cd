-- Health check for Strimzi KafkaRebalance resources.
-- States and condition handling follow Strimzi's KafkaRebalanceState and StatusUtils:
-- https://github.com/strimzi/strimzi-kafka-operator/blob/1.4.0/api/src/main/java/io/strimzi/api/kafka/model/rebalance/KafkaRebalanceState.java
-- https://github.com/strimzi/strimzi-kafka-operator/blob/1.4.0/operator-common/src/main/java/io/strimzi/operator/common/model/StatusUtils.java

local hs = {}

local function annotation(name)
  if obj.metadata ~= nil and obj.metadata.annotations ~= nil then
    return obj.metadata.annotations[name]
  end
  return nil
end

-- The operator skips rebalance templates entirely, so they never receive a status.
if annotation("strimzi.io/rebalance-template") == "true" then
  hs.status = "Healthy"
  hs.message = "Rebalance template, no rebalance requested"
  return hs
end

if obj.status == nil or obj.status.conditions == nil then
  hs.status = "Progressing"
  hs.message = "Waiting for KafkaRebalance"
  return hs
end

-- Paused reconciliation takes precedence over a stale status.
for _, condition in ipairs(obj.status.conditions) do
  if condition.type == "ReconciliationPaused" and condition.status == "True" then
    hs.status = "Suspended"
    hs.message = "Reconciliation is paused"
    return hs
  end
end

if obj.metadata ~= nil and obj.metadata.generation ~= nil and obj.status.observedGeneration ~= nil and obj.status.observedGeneration < obj.metadata.generation then
  hs.status = "Progressing"
  hs.message = "Waiting for KafkaRebalance spec update to be observed"
  return hs
end

for _, condition in ipairs(obj.status.conditions) do
  if condition.status ~= "True" then
    -- Strimzi sets the previous state's condition to False; the active one is True.
  elseif condition.type == "NotReady" then
    hs.status = "Degraded"
    hs.message = condition.message or condition.reason or "KafkaRebalance is not ready"
    return hs
  elseif condition.type == "Ready" then
    hs.status = "Healthy"
    hs.message = ""
    return hs
  elseif condition.type == "ProposalReady" then
    if annotation("strimzi.io/rebalance-auto-approval") == "true" then
      hs.status = "Progressing"
      hs.message = "Optimization proposal approved automatically, waiting for rebalance to start"
    else
      hs.status = "Healthy"
      hs.message = "Optimization proposal ready, waiting for manual approval"
    end
    return hs
  elseif condition.type == "Stopped" then
    hs.status = "Healthy"
    hs.message = "Rebalance stopped"
    return hs
  elseif condition.type == "PendingProposal" then
    hs.status = "Progressing"
    hs.message = "Waiting for Cruise Control to prepare an optimization proposal"
    return hs
  elseif condition.type == "Rebalancing" then
    hs.status = "Progressing"
    hs.message = "Rebalance in progress"
    return hs
  end
end

hs.status = "Progressing"
hs.message = "Waiting for KafkaRebalance"
return hs
