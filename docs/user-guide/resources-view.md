# Resources View

The Resources view (available from the **Resources** item in the left navigation, served at `/resources`) lists all
Kubernetes resources managed by your Argo CD applications in a single, filterable table. It aggregates the
resources of every application you can access, so you can search and inspect managed resources across
applications without opening each application individually.

!!! warning

    Only managed resources are listed, that is, the resources directly declared in Git and deployed by Argo CD.
    Dependent resources created by controllers on the cluster (for example, the `ReplicaSet` and `Pod` objects
    generated from a `Deployment`) are not shown, because Argo CD does not deploy them directly. To inspect those
    child resources, open the owning application and use its resource tree.

## Syncing resources in bulk

To sync several resources at once, even across applications, open the action menu at the top right of the
Resources view and select **Sync Resources**. The panel that opens lists the resources that match the current
search and filters. Select resources one by one, or use the **all**, **out of sync** and **none** shortcuts.

The panel offers the same sync flags, sync options and retry options as the **Sync Apps** panel in the Applications
view. A flag you leave untouched uses the application's
[manual sync defaults](auto_sync.md#default-manual-sync-options), when the application sets them.

Argo CD has no sync operation for a single resource, so the selected resources are grouped by the application that
manages them, and each application gets one [selective sync](selective_sync.md) of only its selected resources. Each
application syncs to its own target revision. If the sync of one application fails, for example because it already
has an operation in progress, an error is shown for that application and the other applications still sync.

> [!NOTE]
> A selective sync does not run [resource hooks](resource_hooks.md), so hook resources are not listed in the panel.

## Disabling the Resources view

Operators can disable the Resources view for an entire Argo CD instance. This is useful when the aggregated view is
not desired, for example on instances managing a very large number of resources.

To disable it, set `ui.view.resources.disabled` to `"true"` in the `argocd-cm` ConfigMap:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
  namespace: argocd
  labels:
    app.kubernetes.io/name: argocd-cm
    app.kubernetes.io/part-of: argocd
data:
  ui.view.resources.disabled: 'true'
```

When disabled:

- The **Resources** item is hidden from the left navigation.
- Navigating directly to `/resources` shows a message indicating the feature is not enabled on the instance.
