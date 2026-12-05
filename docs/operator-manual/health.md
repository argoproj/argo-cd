# Resource Health

## Overview

Argo CD provides built-in health assessment for several standard Kubernetes types, which is then
surfaced to the overall Application health status as a whole. The following checks are made for
specific types of Kubernetes resources:

### Deployment, ReplicaSet, StatefulSet, DaemonSet

- Observed generation is equal to desired generation.
- Number of **updated** replicas equals the number of desired replicas.

### Service

- If service type is of type `LoadBalancer`, the `status.loadBalancer.ingress` list is non-empty,
  with at least one value for `hostname` or `IP`.

### Ingress

- The `status.loadBalancer.ingress` list is non-empty, with at least one value for `hostname` or `IP`.

### CronJob

* If the last scheduled job for this CronJob failed, the CronJob will be marked as "Degraded"
* If the last scheduled job for this CronJob is running, the CronJob will be marked as "Healthy"

### Job

- If job `.spec.suspend` is set to `true`, the Job health is `Suspended`. The Job aggregates as `Healthy`, so it does not make the Application `Suspended`.
- A job that was suspended and then resumed is marked as progressing until it completes or fails.

### PersistentVolumeClaim

- The `status.phase` is `Bound`

### Pod
* A Pod with a `restartPolicy` of `Always` is considered "Healthy" once it is ready, and "Degraded" if a container is in an error state (e.g. `CrashLoopBackOff`, `ImagePullBackOff`) or has terminated.
* A Pod with a `restartPolicy` of `Never` or `OnFailure` is expected to run to completion, like a Job. It is considered "Progressing" while it is running and only becomes "Healthy" once it has succeeded. This is intended behavior, since such Pods are commonly used as resource hooks and must finish before an application is considered "Healthy".

This assessment is wrong for long-running Pods that are created with a `restartPolicy` of `Never` or `OnFailure` by an operator and are never expected to terminate. Such Pods would keep the application in a "Progressing" state forever. To have them assessed like long-running Pods instead, set the following annotation on the Pod:

```yaml
metadata:
  annotations:
    argocd.argoproj.io/ignore-restart-policy: "true"
```

> [!NOTE]
> The annotation only changes how the health of a running Pod is assessed: the Pod is still marked
> "Degraded" if it fails. If you instead want to exclude a Pod from the application health entirely,
> use the `argocd.argoproj.io/ignore-healthcheck: "true"` annotation described
> [below](#ignoring-child-resource-health-check-in-applications).

> [!WARNING]
> The annotation has no effect on Pods that are used as [resource hooks](../user-guide/sync-waves.md).
> Hook completion is derived from resource health, so honoring the annotation would mark the hook
> successful while the Pod is still running.

### HorizontalPodAutoscaler
* An `AbleToScale` condition with reason `FailedGetScale` or `FailedUpdateScale`, or a `ScalingActive` condition with reason `FailedComputeMetricsReplicas` or `InvalidSelector`, makes the HPA "Degraded".
* A `ScalingActive` condition with reason `FailedGetResourceMetric`, `FailedGetObjectMetric`, `FailedGetPodsMetric` or `FailedGetExternalMetric` leaves the HPA "Progressing" while the condition's `lastTransitionTime` is less than 2 minutes old. After that, or if the condition has no `lastTransitionTime`, the HPA is "Degraded". The HPA controller sets these conditions briefly during normal rollouts, while new pods have no usable metrics yet.
* Otherwise, the HPA is "Healthy" if an `AbleToScale` or `ScalingLimited` condition has status `True`, and "Progressing" (`Waiting to Autoscale`) if not.

> [!NOTE]
> Application health is re-evaluated when the resource changes or the application is refreshed. A lasting metric
> failure can therefore turn the application "Degraded" up to one reconciliation later than 2 minutes.
> The HPA's own node in the resource tree is only re-evaluated when the HPA object changes, and the HPA controller
> doesn't rewrite an HPA whose status hasn't changed. During a lasting failure, that node can keep showing
> "Progressing" while the application shows "Degraded".

### Argocd App

The health assessment of `argoproj.io/Application` CRD has been removed in argocd 1.8 (see [#3781](https://github.com/argoproj/argo-cd/issues/3781) for more information).
You might need to restore it if you are using app-of-apps pattern and orchestrating synchronization using sync waves. Add the following resource customization in
`argocd-cm` ConfigMap:

```yaml
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
  namespace: argocd
  labels:
    app.kubernetes.io/name: argocd-cm
    app.kubernetes.io/part-of: argocd
data:
  resource.customizations.health.argoproj.io_Application: |
    hs = {}
    hs.status = "Progressing"
    hs.message = ""
    if obj.status ~= nil then
      if obj.status.health ~= nil then
        hs.status = obj.status.health.status
        if obj.status.health.message ~= nil then
          hs.message = obj.status.health.message
        end
      end
    end
    return hs
```

## Custom Health Checks

### Preface

Argo CD supports custom health checks written in [Lua](https://www.lua.org/). This is useful if you:

- Are affected by known issues where your `Ingress` or `StatefulSet` resources are stuck in `Progressing` state because of bug in your resource controller.
- Have a custom resource for which Argo CD does not have a built-in health check.

Argo CD relies on the health and status fields provided by Kubernetes CRDs. These fields are defined and maintained by the creators of each CRD, not by Argo CD. Since CRDs do not follow a consistent or standardized status format, Argo CD can only determine their health reliably when custom health checks are explicitly contributed for each CRD.

### Guidelines for Writing Good Health Checks

#### Exploring the documentation/code of the relevant K8s controller
CRDs do not follow a consistent or standardized status format, but in most of the cases, it is fairly easy to write custom health checks based on observing the `status` sub-resource for the different conditions you encounter in your K8s cluster.   

However, for some controllers, the `status` sub-resource is complex and challenging to understand and interpret correctly. For those cases, you may want to consult the controller's docs or even code (especially where the status conditions are handled) to write the health check correctly.

#### Using kstatus
If the CRD status is in [kstatus](https://github.com/kubernetes-sigs/cli-utils/blob/master/pkg/kstatus/README.md) format, please state it as a comment in the health check (as Argo CD maintainers evaluate the usage of kstatus-based health calculation, having the knowledge about which CRDs follow this standard can help us with adoption).

#### Using K8s observedGeneration field
If the CRD uses the [observedGeneration](https://alenkacz.medium.com/kubernetes-operator-best-practices-implementing-observedgeneration-250728868792) field correctly and it is present in the `status` sub-resource, please use this field in the health check. Using this field in calculating the CRD health is important for preventing situations in which the health status in Argo CD may flap if Argo CD is evaluating the health status before the CRD controller finished reconciling the changed CR.   
This is an [example](https://github.com/argoproj/argo-cd/blob/stable/resource_customizations/argoproj.io/Rollout/health.lua) of using this field in a health check.  

### Configuring Custom Health Checks

There are two ways to configure a custom health check. The next two sections describe those ways.

### Way 1. Define a Custom Health Check in `argocd-cm` ConfigMap

Custom health checks can be defined in

```yaml
resource.customizations.health.<group>_<kind>: |
```

field of `argocd-cm`. If you are using argocd-operator, this is overridden by [the argocd-operator resourceCustomizations](https://argocd-operator.readthedocs.io/en/latest/reference/argocd/#resource-customizations).

> [!NOTE]
> The `<group>_` prefix is used for resources that belong to an API group (for example, `resource.customizations.health.batch_Job` for `batch/Job`).
> Core Kubernetes resources (such as `PersistentVolumeClaim`, `Pod`, or `Service`) do not belong to an API group. For core resources, omit the `<group>_` prefix and use the resource kind directly:
>
> `resource.customizations.health.PersistentVolumeClaim`

The following example demonstrates a health check for `cert-manager.io/Certificate`.

```yaml
data:
  resource.customizations.health.cert-manager.io_Certificate: |
    hs = {}
    if obj.status ~= nil then
      if obj.status.conditions ~= nil then
        for i, condition in ipairs(obj.status.conditions) do
          if condition.type == "Ready" and condition.status == "False" then
            hs.status = "Degraded"
            hs.message = condition.message
            return hs
          end
          if condition.type == "Ready" and condition.status == "True" then
            hs.status = "Healthy"
            hs.message = condition.message
            return hs
          end
        end
      end
    end

    hs.status = "Progressing"
    hs.message = "Waiting for certificate"
    return hs
```

In order to prevent duplication of custom health checks for potentially multiple resources, it is also possible to
specify a wildcard in the resource kind, and anywhere in the resource group, like this:

```yaml
resource.customizations: |
  ec2.aws.crossplane.io/*:
    health.lua: |
      ...
```

```yaml
# If a key _begins_ with a wildcard, please ensure that the GVK key is quoted.
resource.customizations: |
  "*.aws.crossplane.io/*":
    health.lua: |
      ...
```

> [!IMPORTANT]
> Please, note that wildcards are only supported when using the `resource.customizations` key, the `resource.customizations.health.<group>_<kind>`
> style keys do not work since wildcards (`*`) are not supported in Kubernetes configmap keys.

The `obj` is a global variable which contains the resource. The script must return an object with status and optional message field.
The custom health check might return one of the following health statuses:

- `Healthy` - the resource is healthy
- `Progressing` - the resource is not healthy yet but still making progress and might be healthy soon
- `Degraded` - the resource is degraded
- `Suspended` - the resource is suspended and waiting for some external event to resume (e.g. suspended CronJob or paused Deployment)

By default, health typically returns a `Progressing` status.

> [!NOTE]
> As a security measure, access to the standard Lua libraries will be disabled by default.
> Admins can control access by setting `resource.customizations.useOpenLibs.<group>_<kind>`.
> In the following example, standard libraries are enabled for health check of `cert-manager.io/Certificate`.
>
> ```yaml
> data:
>   resource.customizations.useOpenLibs.cert-manager.io_Certificate: true
>   resource.customizations.health.cert-manager.io_Certificate: |
>     # Lua standard libraries are enabled for this script
> ```

### Terminating resources

When a resource has `metadata.deletionTimestamp` set (and it is not blocked on the Argo CD hook
finalizer `argocd.argoproj.io/hook-finalizer`), Argo CD runs the health check and may adjust the
result.

If the check does **not** set `deletionMessage`, Argo CD returns a Progressing health with a default
message listing pending finalizers.

If the check **does** set `deletionMessage`, Argo CD uses the returned status and `deletionMessage`
(ignoring any set `message` value).

This feature exists mostly so that health checks can help users understand the finalizers that are
set, what they're for, and what might go wrong if the user were to manually clear them.

Example:

```lua
local finalizerMessages = {
  ["widget.example.com/cleanup"] = "Waiting for the external API to acknowledge deletion before the Widget can be removed.",
}

if obj.metadata ~= nil and obj.metadata.deletionTimestamp ~= nil then
  local hs = {}
  hs.status = "Progressing"
  local parts = { "Widget is being deleted." }
  if obj.metadata.finalizers ~= nil then
    for _, f in ipairs(obj.metadata.finalizers) do
      local msg = finalizerMessages[f]
      if msg ~= nil then
        table.insert(parts, f .. ": " .. msg)
      else
        table.insert(parts, f .. ": still present.")
      end
    end
  end
  hs.deletionMessage = table.concat(parts, " ")
  return hs
end

local hs = {}
hs.status = "Progressing"
hs.message = "Initializing"

-- ... evaluate normal health into hs ...

return hs
```

### Way 2. Contribute a Custom Health Check

A health check can be bundled into Argo CD. Custom health check scripts are located in the `resource_customizations` directory of [https://github.com/argoproj/argo-cd](https://github.com/argoproj/argo-cd). This must have the following directory structure:

```
argo-cd
|-- resource_customizations
|    |-- your.crd.group.io               # CRD group
|    |    |-- MyKind                     # Resource kind
|    |    |    |-- health.lua            # Health check
|    |    |    |-- health_test.yaml      # Test inputs and expected results
|    |    |    +-- testdata              # Directory with test resource YAML definitions
```

Each health check must have tests defined in `health_test.yaml` file. The `health_test.yaml` is a YAML file with the following structure:

```yaml
tests:
  - healthStatus:
      status: ExpectedStatus
      message: Expected message
    inputPath: testdata/test-resource-definition.yaml
```
For the files you add in `testdata` folder - please make sure those are full K8s manifests, extracted from the cluster where the controller is installed by running `kubectl get ... -oyaml`. If the resulting file is very long, you can omit some of the spec, but it is critical for the files in `testdata` to contain the full `status` sub-resource, extracted from your cluster.

For the cases when the `status` sub-resource is complex and you had to consult the controller docs/code in order to write the health check, please provide a comment with a link - to the controller docs/code that you based the health check on - in the `health.lua` file.

> [!IMPORTANT]
> Argo CD maintainers do not have the full expertise on the different CRDs and their health conditions, so in cases of complex `status` conditions, the Argo CD maintainers may ask you to reach out to the CRD maintainers to help review the health check PR. 

To test the implemented custom health checks, run `go test -v ./util/lua/`.

The [PR#1139](https://github.com/argoproj/argo-cd/pull/1139) is an example of Cert Manager CRDs custom health check.

#### Update the upgrade notes
In your PR, if you are adding new health checks, please update the corresponding [upgrade notes](./upgrading/overview.md),
under the section `Custom Healthchecks Added` with the new health check(s).

#### Wildcard Support for Built-in Health Checks

You can use a single health check for multiple resources by using a wildcard in the group or kind directory names.

The `_` character behaves like a `*` wildcard. For example, consider the following directory structure:

```
argo-cd
|-- resource_customizations
|    |-- _.group.io               # CRD group
|    |    |-- _                   # Resource kind
|    |    |    |-- health.lua     # Health check
```

Any resource with a group that ends with `.group.io` will use the health check in `health.lua`.

Wildcard checks are only evaluated if there is no specific check for the resource.

If multiple wildcard checks match, the first one in the directory structure is used.

We use the [doublestar](https://github.com/bmatcuk/doublestar) glob library to match the wildcard checks. We currently
only treat a path as a wildcard if it contains a `_` character, but this may change in the future.

> [!IMPORTANT]
> **Avoid Massive Scripts**
>
> Avoid writing massive scripts to handle multiple resources. They'll get hard to read and maintain. Instead, just
> duplicate the relevant parts in resource-specific scripts.

## Overriding Go-Based Health Checks

Health checks for some resources were [hardcoded as Go code](https://github.com/argoproj/argo-cd/tree/master/gitops-engine/pkg/health)
because Lua support was introduced later. Also, the logic of health checks for some resources were too complex, so it
was easier to implement it in Go.

It is possible to override health checks for built-in resource. Argo will prefer the configured health check over the
Go-based built-in check.

The following resources have Go-based health checks:

- PersistentVolumeClaim
- Pod
- Service
- apiregistration.k8s.io/APIService
- apps/DaemonSet
- apps/Deployment
- apps/ReplicaSet
- apps/StatefulSet
- argoproj.io/Workflow
- autoscaling/HorizontalPodAutoscaler
- batch/Job
- extensions/Ingress
- networking.k8s.io/Ingress

## Health Checks

Argo CD App health is inferred from the health of its immediate child resources as represented in the application source.
The App health will be the **worst health of its immediate child resources**, based on the following priority (from most to least healthy):
**Healthy, Suspended, Progressing, Missing, Degraded, Unknown.**
For example, if an App has a Missing resource and a Degraded resource, the App's health will be **Degraded**.

But the health of a resource is not inherited from child resources - it is calculated using only information about the
resource itself. A resource's status field may or may not contain information about the health of a child resource, and
the resource's health check may or may not take that information into account.

The lack of inheritance is by design. A resource's health can't be inferred from its children because the health of a
child resource may not be relevant to the health of the parent resource. For example, a Deployment's health is not
necessarily affected by the health of its Pods.

```
App (healthy)
└── Deployment (healthy)
    └── ReplicaSet (healthy)
        └── Pod (healthy)
    └── ReplicaSet (unhealthy)
        └── Pod (unhealthy)
```

If you want the health of a child resource to affect the health of its parent, you need to configure the parent's health
check to take the child's health into account. Since only the parent resource's state is available to the health check,
the parent resource's controller needs to make the child resource's health available in the parent resource's status
field.

```
App (healthy)
└── CustomResource (healthy) <- This resource's health check needs to be fixed to mark the App as unhealthy
    └── CustomChildResource (unhealthy)
```

## Ignoring Child Resource Health Check in Applications

To ignore the health check of an immediate child resource within an Application, set the annotation `argocd.argoproj.io/ignore-healthcheck` to `true`. For example:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  annotations:
    argocd.argoproj.io/ignore-healthcheck: 'true'
```

By doing this, the health status of the Deployment will not affect the health of its parent Application.

This annotation only affects the health of the Application. It does not change how [sync waves](../user-guide/sync-waves.md)
wait for the resource to become healthy. To let later waves proceed without waiting for the resource, use the
[`SkipHealthCheck=true` sync option](../user-guide/sync-options.md#skip-health-check-during-sync).

## Customizing Child Resource Health Check in Applications

Ignoring a resource entirely is useful when none of its health states should affect the Application. In other cases, you may want the resource to retain its actual health status while contributing a different status to the Application's aggregated health.

These are separate concepts:

- The resource health status is the status shown for the resource in the resource tree.
- The aggregated health status is the status used when calculating the health of the parent Application.
- An aggregation override changes only the status used for the parent Application. It does not change the resource's own health status.

### Using Custom Health Check

You can use a Lua health check to set `hs.aggregateAs` to the status that should be used for Application aggregation. For example, to display a suspended resource as `Suspended` while treating it as `Healthy` for the Application:

```lua
hs = {}
if obj.spec.suspend == true then
  hs.status = "Suspended"    -- Status shown for the resource
  hs.aggregateAs = "Healthy" -- Status used for Application aggregation
  return hs
end
-- ... rest of health check logic
return hs
```

The `aggregateAs` field is optional. When it is not set, the resource's `hs.status` is used for Application aggregation as before.

**Note**: Argo CD includes built-in health checks for Jobs and CronJobs that set `aggregateAs = "Healthy"` when they are suspended. Therefore, suspended Jobs and CronJobs remain `Suspended` individually but do not make the Application `Suspended` by default.

### Using an annotation for a specific resource

For a per-resource override, use the `argocd.argoproj.io/health-aggregate-overrides` annotation. Each mapping has the form `ResourceStatus=ApplicationStatus`:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: my-job
  annotations:
    # The Job remains Suspended, but the Application aggregates it as Progressing
    argocd.argoproj.io/health-aggregate-overrides: 'Suspended=Progressing'
spec:
  suspend: true
```

Multiple mappings can be specified as a comma-separated list:

```yaml
annotations:
  argocd.argoproj.io/health-aggregate-overrides: 'Suspended=Healthy,Progressing=Degraded'
```

The annotation is evaluated against the resource's actual health status (`hs.status`), not against a previously configured `aggregateAs` value. If the actual status has no matching mapping, the Lua `aggregateAs` value is used when present; otherwise, the actual status is used.

**Precedence**: For a matching status, the annotation override takes precedence over `aggregateAs` from a Lua or built-in health check. This allows a specific resource to override the default aggregation behavior without changing its displayed health.
