# API Server Sync Warnings

When Argo CD syncs an Application, the Kubernetes API server can return non-blocking warnings alongside a successful response. Argo CD captures these warnings during sync (`apply`, `create`, and `replace`) and surfaces them on the Application so developers can see and address them in the Argo CD UI and CLI without blocking deployments.

A warning does not fail the sync: the operation still completes with phase `Succeeded` and the Application remains `Synced`.

## Background

Kubernetes provides a built-in warning mechanism that lets the API server return advisory messages to clients via the HTTP `Warning` response header (see the Kubernetes blog post [Warning: Helpful Warnings Ahead](https://kubernetes.io/blog/2020/09/03/warnings/)). Unlike admission errors, warnings do not reject the request — the resource is still created or updated, while the client is informed about settings that should be changed.

Common sources of Kubernetes API server warnings include:

- [Deprecated APIs](https://kubernetes.io/docs/reference/using-api/deprecation-guide/) that are scheduled for removal in a future Kubernetes version.
- [Pod Security Admission](https://kubernetes.io/docs/concepts/security/pod-security-admission/) configured in warn mode (for example, namespaces labeled with `pod-security.kubernetes.io/warn=restricted`).
- [Validating Admission Policy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) rules with `validationActions: ["Warn"]`.
- [Validating Admission Webhooks](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/) (such as policy engines running in warn or audit mode).

When you run `kubectl` directly, it prints these warnings to `stderr`. In Argo CD, however, syncs are performed by the application controller in the background, so without this feature warnings would only appear in the application controller logs and remain invisible to Application users.

## Use Cases

- **Preparing for Kubernetes cluster upgrades:** Ahead of a Kubernetes upgrade, developers can spot deprecated API warnings directly on their Applications in the Argo CD UI and update their manifests proactively, instead of relying on cluster administrators to track down and notify each team.
- **Rolling out security and stability guardrails safely:** When introducing new guardrails with [Pod Security Admission](https://kubernetes.io/docs/concepts/security/pod-security-admission/), [Validating Admission Policy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/), or [Validating Admission Webhooks](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/), platform teams often start in warn-only mode so existing workloads are not disrupted. Surfacing those warnings in Argo CD lets application teams see and fix violations on their own before the rules are switched to enforce mode.

## Where to Find Warnings

API server warnings are surfaced in two places on the `Application` status:

1. **Application condition (`SyncWarning`):** During reconciliation, if the last successful sync recorded one or more warned resources, the application controller adds a `SyncWarning` condition to `status.conditions`. The Argo CD UI displays this condition as a warning in the Application status bar. To keep the condition concise, it lists up to 10 affected resources (formatted as `group/kind:namespace/name`) and folds any remaining resources into a count (`and N more`), without duplicating the warning text itself.
2. **Per-resource sync result message:** The full warning text returned by the API server (prefixed with `Warning: `) is appended to each affected resource's `status.operationState.syncResult.resources[].message`. You can inspect it in the Argo CD UI under **Sync Status** (Operation Details) or via the CLI (`argocd app get <app-name>`).

Example `Application` status with a warning:

```yaml
status:
  conditions:
    - type: SyncWarning
      message: >-
        The last sync completed successfully but reported warnings for 1 resource:
        apps/Deployment:my-namespace/guestbook-ui.
        See each resource's message in the sync result for details.
      lastTransitionTime: "2026-09-10T07:02:00Z"
  operationState:
    phase: Succeeded
    syncResult:
      resources:
        - group: apps
          version: v1
          kind: Deployment
          namespace: my-namespace
          name: guestbook-ui
          status: Synced
          message: >-
            deployment.apps/guestbook-ui created.
            Warning: would violate PodSecurity "restricted:latest": allowPrivilegeEscalation != false ...
```

## Behavior and Lifecycle

### When `SyncWarning` Clears

The `SyncWarning` condition reflects the last completed sync operation (`status.operationState`) and is managed automatically by the application controller:

- It is **cleared** when a subsequent sync succeeds with no API server warnings.
- It is **not reported** (and any previous `SyncWarning` is cleared) if the last sync failed, because `SyncWarning` only applies to successful syncs.

### Client-Side Apply vs. Server-Side Apply

Admission policies and webhooks only run when a request actually creates or updates a resource on the API server.

- With default **client-side apply**, re-syncing a resource that has no changes sends no write request to the API server (`unchanged`), so warnings reported on the initial sync will not reappear on subsequent no-op syncs.
- With [**Server-Side Apply**](sync-options.md#server-side-apply) (`ServerSideApply=true`), Argo CD sends the desired state to the API server on every sync, so admission checks run each time and warnings are reported consistently.

> [!TIP]
> If you want admission warnings to be re-evaluated and surfaced on every sync even when manifests have not changed, enable [Server-Side Apply](sync-options.md#server-side-apply) for the Application.

## Security and Visibility

> [!NOTE]
> Warning text returned by the Kubernetes API server is stored in `Application.status.operationState.syncResult.resources[].message`. Anyone with `applications, get` [RBAC](../operator-manual/rbac.md) permission on the Application can read it, following the same visibility and trust model as sync error messages.

Built-in Kubernetes warnings (such as API deprecations, Pod Security, and server-side field validation) do not include secret values or sensitive payload data. If your cluster runs custom admission webhooks or `ValidatingAdmissionPolicy` rules, ensure their warning messages do not include sensitive information.

## Scope and Limitations

- Warnings are captured only during Application sync operations, not during diff calculations or direct live resource edits/deletions performed outside of a sync.
- Client-side `kubectl` stderr notices (such as missing `last-applied-configuration` annotations) are excluded so they are not misreported as API server warnings.
- Warnings returned only during `CREATE` in client-side RBAC `auth reconcile`, or during `UPDATE` when `Replace=true` updates an existing `Namespace` or `CustomResourceDefinition`, are not currently captured in the sync result message. Under [Server-Side Apply](sync-options.md#server-side-apply), `auth reconcile` is skipped and RBAC `CREATE` warnings are captured.
