---
title: Restrict the default AppProject
authors:
  - "@nitishfy" # Authors' github accounts here.
sponsors:
  - TBD        # List all interested parties here.
reviewers:
  - TBD
approvers:
  - TBD

creation-date: 2026-12-08
last-updated: 2026-12-14
---

# Restrict the default AppProject

Create the `default` AppProject with a minimal, locked-down spec instead of an unrestricted one.

Tracking issue: [#11058](https://github.com/argoproj/argo-cd/issues/11058)

## Open Questions

1. **Do we agree on the spec?** Especially: destinations limited to the in-cluster cluster and the `default`
   namespace, and the ten namespaced kinds listed in "Implementation Details/Notes/Constraints".
2. **Is the kind list right?** The list was chosen from what common Helm charts need (see "Choice of kinds"). It
   leaves out `PersistentVolumeClaim`, `Ingress`, `Job`, `CronJob`, `HorizontalPodAutoscaler` and all RBAC kinds.
   Should any of the non-RBAC kinds be added?
3. **Should we do anything for existing installs** that still have the unrestricted project? For example a warning
   in the UI, or an Application condition when the `default` project is unrestricted.
4. **Do we need an opt-out?** Options: documentation only (users patch the project back), or a setting to keep the
   old spec or to skip creating the project ([#15518](https://github.com/argoproj/argo-cd/issues/15518)).
5. **Anything to coordinate with the argo-helm chart?** The chart does not manage the `default` project today, so it
   should need no change, but chart users would benefit from a mention in its release notes.

## Summary

Argo CD creates a `default` AppProject that allows any source repository, any destination cluster and namespace, and
any resource kind, including cluster-scoped ones. Anyone who can create an Application in that project can deploy
anything anywhere, including into the `argocd` namespace itself.

This proposal changes the spec that Argo CD uses when it creates the `default` project. A newly created project
allows only the in-cluster cluster, only the `default` namespace, and only the namespaced kinds that common
application charts use (`Deployment`, `StatefulSet`, `Service`, `ConfigMap`, `Secret`, `ServiceAccount` and a few
more), with no RBAC and no cluster-scoped kinds. That is enough for the guestbook example in the getting-started
guide and for common application charts. Existing installs are not affected, because Argo CD only creates the
`default` project when it does not exist.

## Motivation

Today a fresh install creates this project (`initializeDefaultProject` in `server/server.go`):

```yaml
spec:
  sourceRepos: ['*']
  destinations:
  - server: '*'
    namespace: '*'
  clusterResourceWhitelist:
  - group: '*'
    kind: '*'
```

The [Argo CD threat model](https://github.com/argoproj/argoproj/blob/main/docs/end_user_threat_model.pdf) calls
this out, and users have asked for a fix since 2022. Most users never change the `default` project, so most
installs run with it fully open.

Earlier discussion on [#11058](https://github.com/argoproj/argo-cd/issues/11058):

- The first concern was that locking down the project would break setups that use `default` for everything, and
  that deleting it would prune Applications.
- It was then pointed out that Argo CD only creates the project when it is absent, so upgrades and downgrades keep
  whatever project exists. Only fresh installs, or installs where someone deletes the project, would change. The
  maintainers in that discussion agreed to lock it down.
- [#15518](https://github.com/argoproj/argo-cd/issues/15518) and
  [#15530](https://github.com/argoproj/argo-cd/pull/15530) (allow users to disable creating the default project)
  were closed in favour of locking it down.

### Goals

- A fresh Argo CD install does not allow deploying into the `argocd` namespace, into other system namespaces, to
  remote clusters, or any cluster-scoped resource through the `default` project.
- The getting-started guide keeps working without changes.
- Existing installs keep their current `default` project on upgrade.

### Non-Goals

- Changing the `default` project of existing installs.
- Making the spec of the `default` project configurable (flag, `argocd-cm` key or Helm value).
- Letting users pick another project as the default, or skip creating it
  ([#15518](https://github.com/argoproj/argo-cd/issues/15518)).

## Proposal

### Use cases

#### Use case 1:
As an admin installing Argo CD, I want a user who can create Applications in the `default` project to be unable to
deploy into the `argocd` namespace or create cluster-scoped resources, without having to lock down the project
myself after installing.

#### Use case 2:
As a new user following the getting-started guide, I want to deploy the guestbook example to the `default`
namespace of the local cluster without changing any project settings.

#### Use case 3:
As an admin who needs the previous behavior, I want a documented way to widen the `default` project again.

### Implementation Details/Notes/Constraints

`initializeDefaultProject` in `server/server.go` creates the project when the API server starts and the project
does not exist. Only the spec it uses changes:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: default
  namespace: argocd
spec:
  sourceRepos:
  - '*'
  destinations:
  - server: https://kubernetes.default.svc
    namespace: default
  namespaceResourceWhitelist:
  # workloads and their children
  - group: apps
    kind: Deployment
  - group: apps
    kind: StatefulSet
  - group: apps
    kind: ReplicaSet
  - group: ''
    kind: Pod
  # networking
  - group: ''
    kind: Service
  - group: networking.k8s.io
    kind: NetworkPolicy
  # configuration and identity
  - group: ''
    kind: ConfigMap
  - group: ''
    kind: Secret
  - group: ''
    kind: ServiceAccount
  # availability
  - group: policy
    kind: PodDisruptionBudget
  # clusterResourceWhitelist omitted: no cluster-scoped kinds are allowed
```

| Field | Value | Reason |
|---|---|---|
| `sourceRepos` | `*` | The risk comes from where things are deployed and which kinds, not from the repository. Restricting repositories would break the getting-started guide without a security gain. |
| `destinations` | in-cluster, namespace `default` | Blocks deploying into `argocd`, `kube-system` and remote clusters. The getting-started guide already uses this destination. |
| `namespaceResourceWhitelist` | the ten kinds above | The kinds that common application charts use (see "Choice of kinds" below), plus the `ReplicaSet` and `Pod` children Argo CD needs to show the resource tree and pod logs. No RBAC kinds. |
| `clusterResourceWhitelist` | none | No cluster-scoped kinds: no `ClusterRole`, `ClusterRoleBinding`, `CustomResourceDefinition`, `Namespace`, and so on. |

#### Choice of kinds

The guestbook example only needs `Deployment` and `Service`, but almost every Helm chart needs more. The kinds were
chosen by rendering 11 popular charts with `helm template` and their default values, and checking what each one
needs beyond `Deployment`, `Service`, `ReplicaSet` and `Pod`:

| Chart | Additional kinds needed |
|---|---|
| podinfo | none |
| `helm create` scaffold | `ServiceAccount` |
| bitnami/nginx | `Secret`, `ServiceAccount`, `NetworkPolicy`, `PodDisruptionBudget` |
| bitnami/postgresql | `Secret`, `ServiceAccount`, `StatefulSet`, `NetworkPolicy`, `PodDisruptionBudget` |
| bitnami/redis, bitnami/mysql | `ConfigMap`, `Secret`, `ServiceAccount`, `StatefulSet`, `NetworkPolicy`, `PodDisruptionBudget` |
| bitnami/wordpress | as bitnami/mysql, plus `PersistentVolumeClaim` |
| grafana, ingress-nginx, cert-manager, prometheus | `ClusterRole` and `ClusterRoleBinding`, plus `Role`, `RoleBinding`, webhooks or `Job`s depending on the chart |

How many of the 11 charts have all their resources permitted, depending on the allowed kinds:

| Allowed kinds | Charts permitted |
|---|---|
| `Deployment`, `Service`, `ReplicaSet`, `Pod` | 1 |
| + `ConfigMap`, `Secret` | 1 |
| + `ServiceAccount` | 2 |
| + `StatefulSet`, `NetworkPolicy`, `PodDisruptionBudget` (proposed) | 6 |
| + `PersistentVolumeClaim` | 7 |

`ConfigMap` and `Secret` alone do not permit any additional chart: `ServiceAccount` is the most common missing kind.
A sync of bitnami/redis against a project with only `ConfigMap` and `Secret` added confirms this: it fails with
`resource :ServiceAccount is not permitted in project`, followed by the same error for `StatefulSet`,
`NetworkPolicy` and `PodDisruptionBudget`.

The proposed list covers the common Bitnami application charts. The four charts that are still not permitted install
cluster-wide components and need cluster-scoped RBAC, which a restricted default project should not allow.

Constraints:

- **An absent `namespaceResourceWhitelist` allows every namespaced kind.** A non-nil empty list denies them all, but
  it does not survive Argo CD writing the project: the field is `omitempty`, so `initializeDefaultProject` cannot
  store it, and a project created with `namespaceResourceWhitelist: []` through `kubectl` silently becomes
  allow-all after any edit through the API, CLI or UI. "No namespaced kinds" can be expressed reliably with a
  `namespaceResourceBlacklist` of `group: '*'`, `kind: '*'`, which is applied even when the whitelist is absent and
  survives edits. This proposal lists the allowed kinds in the whitelist instead (see "Alternatives").
- **A missing `clusterResourceWhitelist` denies all cluster-scoped kinds**, which is the intended behavior.
- **`CreateNamespace=true`** fails for a new namespace in a project without cluster-scoped kinds
  (`resource :Namespace is not permitted in project`). With this spec the only allowed destination is `default`,
  which always exists, and a sync with `CreateNamespace=true` into `default` succeeds. The exception is an
  Application that also sets `syncPolicy.managedNamespaceMetadata`: Argo CD then adds a task to update the existing
  `Namespace`, and the sync fails with `resource :Namespace is not permitted in project`. Users who need managed
  namespace metadata have to allow the `Namespace` kind, or use a dedicated project.
- **The whitelist also filters the resource tree.** The application controller drops any child resource whose kind
  the project does not permit, so with only `Deployment` and `Service` allowed the guestbook tree shows no
  `ReplicaSet` or `Pod`, and `argocd app logs` returns no output without an error. `apps/ReplicaSet` and `/Pod` are
  therefore in the whitelist. `Endpoints` and `EndpointSlice` are not needed because the default
  `resource.exclusions` in `argocd-cm` already hide them. For a `StatefulSet`, the `ControllerRevision` and the
  `PersistentVolumeClaim`s it creates are not shown in the tree; this does not affect the sync.
- **A sync fails as a whole** when any resource is not permitted, and the error lists every denied kind, so a user
  sees in one message what the project would need to allow.
- **Core mode** creates the project through the same code path, so it gets the same spec.
- **e2e tests** are not affected: the test fixture overwrites the `default` project spec.

The code change is limited to `initializeDefaultProject` and its unit tests. No API, CRD or code generation changes
are needed. The documentation changes are the "The Default Project" section of `docs/user-guide/projects.md` and an
upgrade note.

### Detailed examples

An Application in the `default` project that deploys the guestbook example to the `default` namespace syncs as
before.

An Application in the `default` project that deploys a `Deployment` into the `argocd` namespace with
`serviceAccountName: argocd-application-controller` is rejected, because `argocd` is not a permitted destination.
Today the same Application syncs, and the Deployment runs with the application controller's permissions.

An Application in the `default` project that deploys a `RoleBinding` in the `default` namespace is rejected with
`resource rbac.authorization.k8s.io:RoleBinding is not permitted in project default`. Today it syncs, whatever role
it binds.

### Security Considerations

This proposal reduces the default attack surface of a fresh install. The most important restriction is the
destination: restricting kinds alone is not enough. A project limited to `Deployment` and `Service` but with
`destinations: '*'` still allows the escalation in the example above, because a single `Deployment` in the `argocd`
namespace can run as the application controller's service account, which has broad permissions on every managed
cluster.

Within the `default` namespace, the allowed kinds do not widen what an Application can already do with a
`Deployment` or a `Pod`. Either can run as any `ServiceAccount` in the namespace and mount its token, so allowing
`Secret` and `ServiceAccount` adds no new identity: a new `ServiceAccount` has no permissions until something binds a
role to it. `ConfigMap`, `NetworkPolicy`, `PodDisruptionBudget` and `StatefulSet` only affect workloads in the same
namespace.

The kinds that would cross that boundary are the RBAC kinds, and they are left out on purpose. A single
`RoleBinding` that references the `cluster-admin` `ClusterRole` gives full control of the namespace, and Argo CD
can create it because the application controller has the permissions to grant it.

Users who widen the `default` project again take on the same risk as today.

### Risks and Mitigations

- **Users of a fresh install hit permission errors** when they deploy a kind outside the list, for example a chart
  with `Role`/`RoleBinding`, a `PersistentVolumeClaim` or cluster-scoped resources. Mitigation: the error names the
  project and every denied kind, and the documentation explains how to create a dedicated project or widen
  `default`.
- **Tools or tutorials that assume an unrestricted `default` project** stop working on fresh installs. Mitigation:
  release notes and an upgrade note.

### Upgrade / Downgrade Strategy

The change targets 4.0.0. Reviewers agreed that a major release is the right place for it, and that it is acceptable
for users who delete and recreate the `default` project to get the restricted spec.

| Situation | Behavior after the change |
|---|---|
| Existing install, upgraded | No change. The existing `default` project is kept as is. |
| Fresh install | Gets the restricted project. |
| `default` project deleted by a user | Recreated with the restricted spec. Today it is recreated unrestricted. |
| Downgrade | No change. The existing project is kept as is. |

No action is needed on upgrade to keep the previous behavior. To restore the previous unrestricted project on a
fresh install:

```bash
kubectl -n argocd patch appproject default --type merge -p '{
  "spec": {
    "sourceRepos": ["*"],
    "destinations": [{"server": "*", "namespace": "*"}],
    "clusterResourceWhitelist": [{"group": "*", "kind": "*"}],
    "namespaceResourceWhitelist": null
  }
}'
```

## Drawbacks

- Installs differ depending on when they were created: an old install has an unrestricted `default` project, and a
  new one has a restricted project.
- Deleting the `default` project to reset it now gives a restricted project instead of the previous unrestricted one.
- New users reach the limits of the `default` project sooner and have to learn about projects earlier.

## Alternatives

| Alternative | Why not |
|---|---|
| Do not create a `default` project at all ([#15530](https://github.com/argoproj/argo-cd/pull/15530)) | Breaks the getting-started guide and every tool that assumes `default` exists. Closed in favour of locking it down. |
| Create the project without any permissions (a `namespaceResourceBlacklist` of `*`/`*`) | The getting-started guide fails immediately. Of 11 popular Helm charts, none is permitted, so every new user has to edit the project or create a new one before deploying anything (see "Choice of kinds"). |
| Make the spec configurable (flag, `argocd-cm` key or Helm value) | Useful, but a larger change. Can follow if there is demand. |
| Only document the risk | That is the current state, and it has not changed defaults since 2022. |
