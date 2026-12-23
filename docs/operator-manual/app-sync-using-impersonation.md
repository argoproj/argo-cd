# Application Sync using impersonation

> [!WARNING]
> **Beta Feature (Since v3.5.0)**
>
> This is a [beta-quality](https://github.com/argoproj/argoproj/blob/main/community/feature-status.md#beta)
> feature that allows you to control the service account used for the sync operation. The configured service account
> could have lesser privileges required for creating resources compared to the highly privileged access required for
> the control plane operations.

> [!WARNING]
> Please read this documentation carefully before you enable this feature. Misconfiguration could lead to potential security issues.

## Introduction

Argo CD supports syncing `Application` resources using the same service account used for its control plane operations. This feature enables users to decouple service account used for application sync from the service account used for control plane operations.

By default, application syncs in Argo CD have the same privileges as the Argo CD control plane. As a consequence, in a multi-tenant setup, the Argo CD control plane privileges needs to match the tenant that needs the highest privileges. As an example, if an Argo CD instance has 10 Applications and only one of them requires admin privileges, then the Argo CD control plane must have admin privileges in order to be able to sync that one Application. This provides an opportunity for malicious tenants to gain admin level access. Argo CD provides a multi-tenancy model to restrict what each `Application` is authorized to do using `AppProjects`, however it is not secure enough and if Argo CD is compromised, attackers will easily gain `cluster-admin` access to the cluster.

Some manual steps will need to be performed by the Argo CD administrator in order to enable this feature, as it is disabled by default.

> [!NOTE]
> This feature is considered beta. While the API is stable, some implementation details may change as we gather feedback from users before promoting it to stable status.

### What is Impersonation

Impersonation is a feature in Kubernetes and enabled in the `kubectl` CLI client, using which, a user can act as another user through impersonation headers. For example, an admin could use this feature to debug an authorization policy by temporarily impersonating another user and seeing if a request was denied.

Impersonation requests first authenticate as the requesting user, then switch to the impersonated user info.

### Feature scope

Impersonation is supported for the lifecycle of objects managed by an Application directly, which includes sync operations (creation, update and pruning of resources) and deletion as part of Application finalizer logic. It is also supported for UI operations triggered by the user.

## Prerequisites

In a multi-team/multi-tenant environment, a team/tenant is typically granted access to a target namespace to self-manage their kubernetes resources in a declarative way.
A typical tenant onboarding process looks like below:

1. The platform admin creates a tenant namespace and the service account to be used for creating the resources is also created in the same tenant namespace.
2. The platform admin creates one or more Role(s) to manage kubernetes resources in the tenant namespace
3. The platform admin creates one or more RoleBinding(s) to map the service account to the role(s) created in the previous steps.
4. The platform admin can choose to use either the [apps-in-any-namespace](./app-any-namespace.md) feature or provide access to tenants to create applications in the ArgoCD control plane namespace.
5. If the platform admin chooses apps-in-any-namespace feature, tenants can self-service their Argo applications in their respective tenant namespaces and no additional access needs to be provided for the control plane namespace.

## Implementation details

### Overview

In order for an application to use a different service account for the application sync operation, the following steps needs to be performed:

1. The impersonation feature flag should be enabled. Please refer the steps provided in [Enable application sync with impersonation feature](#enable-application-sync-with-impersonation-feature)

2. The `AppProject` referenced by the `.spec.project` field of the `Application` must have the `DestinationServiceAccounts` mapping the destination server and namespace to a service account to be used for the sync operation. Please refer the steps provided in [Configuring destination service accounts](#configuring-destination-service-accounts)

### Enable application sync with impersonation feature

In order to enable this feature, the Argo CD administrator must reconfigure the `application.sync.impersonation.enabled` settings in the `argocd-cm` ConfigMap as below:

```yaml
data:
  application.sync.impersonation.enabled: 'true'
```

### Disable application sync with impersonation feature

In order to disable this feature, the Argo CD administrator must reconfigure the `application.sync.impersonation.enabled` settings in the `argocd-cm` ConfigMap as below:

```yaml
data:
  application.sync.impersonation.enabled: 'false'
```

> [!NOTE]
> This feature is disabled by default.

> [!NOTE]
> This feature can be enabled/disabled only at the system level and once enabled/disabled it is applicable to all Applications managed by ArgoCD.

### Configure enforcement behavior

By default, when impersonation is enabled, Argo CD strictly enforces that every project must have a matching service account configured. If no match is found, the sync operation will fail.

You can disable this enforcement by setting `application.sync.impersonation.enforced` to `false` in the `argocd-cm` ConfigMap:

```yaml
data:
  application.sync.impersonation.enabled: 'true'
  application.sync.impersonation.enforced: 'false'
```

When enforcement is disabled, if no matching service account is found, Argo CD will fall back to using the controller's service account.

This is useful for gradually migrating to impersonation. Argo CD administrators can:

1. Enable impersonation with enforcement disabled
2. Configure service accounts in each project over time
3. Enable enforcement once all projects are properly configured

> [!WARNING]
> Disabling enforcement reduces the security isolation between applications. Only disable enforcement if you understand the security implications and trust all applications managed by your Argo CD instance.

## Configuring destination service accounts

Destination service accounts can be added to the `AppProject` under `.spec.destinationServiceAccounts`. Specify the target destination `server` and `namespace` and provide the service account to be used for the sync operation using `defaultServiceAccount` field. Applications that refer this `AppProject` will use the corresponding service account configured for its destination.

During the application sync operation, the controller loops through the available `destinationServiceAccounts` in the mapped `AppProject` and tries to find a matching candidate. If there are multiple matches for a destination server and namespace combination, then the first valid match will be considered. If there are no matches, then an error is reported during the sync operation. In order to avoid such sync errors, it is highly recommended that a valid service account may be configured as a catch-all configuration, for all target destinations and kept in lowest order of priority.

It is possible to specify service accounts along with its namespace. eg: `tenant1-ns:guestbook-deployer`. If no namespace is provided for the service account, then the Application's `spec.destination.namespace` will be used. If no namespace is provided for the service account and the optional `spec.destination.namespace` field is also not provided in the `Application`, then the Application's namespace will be used.

`DestinationServiceAccounts` associated to a `AppProject` can be created and managed, either declaratively or through the Argo CD API (e.g. using the CLI, the web UI, the REST API, etc).

### Using declarative yaml

For declaratively configuring destination service accounts, create an yaml file for the `AppProject` as below and apply the changes using `kubectl apply` command.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: my-project
  namespace: argocd
spec:
  description: Example Project
  # Allow manifests to deploy from any Git repos
  sourceRepos:
    - '*'
  destinations:
    - '*'
  destinationServiceAccounts:
    - server: https://kubernetes.default.svc
      namespace: guestbook
      defaultServiceAccount: guestbook-deployer
    - server: https://kubernetes.default.svc
      namespace: guestbook-dev
      defaultServiceAccount: guestbook-dev-deployer
    - server: https://kubernetes.default.svc
      namespace: guestbook-stage
      defaultServiceAccount: guestbook-stage-deployer
    - server: https://kubernetes.default.svc # catch-all configuration
      namespace: '*'
      defaultServiceAccount: default
```

### Using the CLI

Destination service accounts can be added to an `AppProject` using the ArgoCD CLI.

For example, to add a destination service account for `in-cluster` and `guestbook` namespace, you can use the following CLI command:

```shell
argocd proj add-destination-service-account my-project https://kubernetes.default.svc guestbook guestbook-sa
```

Likewise, to remove the destination service account from an `AppProject`, you can use the following CLI command:

```shell
argocd proj remove-destination-service-account my-project https://kubernetes.default.svc guestbook
```

### Using the UI

Similar to the CLI, you can add destination service account when creating or updating an `AppProject` from the UI

## Validating sync permissions

The following example demonstrates how Application Sync Impersonation changes the Kubernetes permissions used during synchronization.

Assume an Application targets `carwash-auto`, while its AppProject permits deployments to both `carwash-auto` and `carwash-truck`.

### Test 1: Without impersonation

With impersonation disabled, the application controller has sufficient permissions to synchronize a ConfigMap into `carwash-truck`, even though the Application targets `carwash-auto`.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: auto-sync-test
  namespace: carwash-truck
data:
  message: test-before-impersonation
```

The synchronization succeeds because the AppProject permits the namespace and the application controller has the required Kubernetes permissions.

![Successful cross-namespace sync without impersonation](../assets/app-sync-impersonation-before.webp)

### Test 2: With impersonation

Create a ServiceAccount with permissions limited to `carwash-auto`:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: carwash-auto-sync
  namespace: carwash-auto
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: carwash-auto-sync
  namespace: carwash-auto
rules:
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: carwash-auto-sync
  namespace: carwash-auto
subjects:
  - kind: ServiceAccount
    name: carwash-auto-sync
    namespace: carwash-auto
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: carwash-auto-sync
```

The Argo CD application controller must also be allowed to impersonate `carwash-auto-sync`. If this permission is not already provided by the installation, grant it for this specific ServiceAccount:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: argocd-sync-impersonator
  namespace: carwash-auto
rules:
  - apiGroups: [""]
    resources: ["serviceaccounts"]
    resourceNames: ["carwash-auto-sync"]
    verbs: ["impersonate"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: argocd-sync-impersonator
  namespace: carwash-auto
subjects:
  - kind: ServiceAccount
    name: argocd-application-controller
    namespace: argocd
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: argocd-sync-impersonator
```

Configure the existing AppProject to use that ServiceAccount for the Application destination:

```yaml
spec:
  destinationServiceAccounts:
    - server: https://kubernetes.default.svc
      namespace: carwash-auto
      defaultServiceAccount: carwash-auto-sync
```

The AppProject must still permit both namespaces, as in the first test. Enable impersonation using the configuration described earlier in this guide.

Update the ConfigMap value in Git and synchronize again, keeping `metadata.namespace` set to `carwash-truck`.

Kubernetes now rejects the request:

```text
configmaps "auto-sync-test" is forbidden:
User "system:serviceaccount:carwash-auto:carwash-auto-sync"
cannot get resource "configmaps" in namespace "carwash-truck"
```

![Cross-namespace sync denied with impersonation](../assets/app-sync-impersonation-denied.webp)

The AppProject still permits the destination, but the impersonated ServiceAccount does not have the required Kubernetes permissions.

### Test 3: Authorized synchronization

Change the ConfigMap destination to `carwash-auto`:

```yaml
metadata:
  name: auto-sync-test
  namespace: carwash-auto
```

Before synchronizing, remove the ConfigMap created in Test 1 from `carwash-truck` using an authorized identity. Otherwise, Argo CD may attempt to prune the old resource using `carwash-auto-sync`, which has no permissions in that namespace:

```bash
kubectl -n carwash-truck delete configmap auto-sync-test
```

Refresh the Application in Argo CD and wait until the deleted ConfigMap no longer appears in the resource tree. Then trigger a manual Sync with impersonation enabled. The operation succeeds because the ServiceAccount has permission to manage ConfigMaps in `carwash-auto`.

![Successful sync with impersonation](../assets/app-sync-impersonation-allowed.webp)

These tests demonstrate the difference between AppProject destination restrictions and Kubernetes RBAC enforced through impersonation. The feature restricts permissions used for synchronization without removing the application controller's broader control-plane permissions.
