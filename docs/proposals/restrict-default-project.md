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

1. **Do we agree on the spec?** Especially: destinations limited to the in-cluster cluster and a dedicated
   `argocd-apps` namespace that Argo CD may create, and the ten namespaced kinds listed in "Implementation
   Details/Notes/Constraints".
2. **Is the kind list right?** The list was chosen from what common Helm charts need (see "Choice of kinds"). It
   leaves out `PersistentVolumeClaim`, `Ingress`, `Job`, `CronJob`, `HorizontalPodAutoscaler` and all RBAC kinds.
   Should any of the non-RBAC kinds be added?
3. **How should existing installs that still have the unrestricted project be warned?** Reviewers support a
   warning. Options: a UI warning, a CLI warning on commands such as `argocd app create` and `argocd app sync` for
   users who do not use the UI, or an Application condition when the `default` project is unrestricted. This could
   ship separately from the spec change.
4. **Do we need an opt-out?** Options: documentation only (users patch the project back), or a setting to keep the
   old spec or to skip creating the project ([#15518](https://github.com/argoproj/argo-cd/issues/15518)).
5. **Anything to coordinate with the argo-helm chart?** The chart does not manage the `default` project today, so it
   should need no change, but chart users would benefit from a mention in its release notes.

## Summary

Argo CD creates a `default` AppProject that allows any source repository, any destination cluster and namespace, and
any resource kind, including cluster-scoped ones. Anyone who can create an Application in that project can deploy
anything anywhere, including into the `argocd` namespace itself.

This proposal changes the spec that Argo CD uses when it creates the `default` project. A newly created project
allows only the in-cluster cluster, only a dedicated `argocd-apps` namespace, and only the namespaced kinds that
common application charts use (`Deployment`, `StatefulSet`, `Service`, `ConfigMap`, `Secret`, `ServiceAccount` and a
few more), with no RBAC kinds. The only cluster-scoped resource it allows is the `argocd-apps` `Namespace` itself, so
that `CreateNamespace=true` works. That is enough for the guestbook example in the getting-started guide and for
common application charts. Existing installs are not affected, because Argo CD only creates the `default` project
when it does not exist.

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
  remote clusters, or any cluster-scoped resource other than its own `argocd-apps` namespace through the `default`
  project.
- The getting-started guide keeps working without changing project settings. Only its destination namespace
  changes, from `default` to `argocd-apps`.
- Existing installs keep their current `default` project on upgrade.

### Non-Goals

- Changing the `default` project of existing installs.
- Making the spec of the `default` project configurable (flag, `argocd-cm` key or Helm value).
- Letting users pick another project as the default, or skip creating it
  ([#15518](https://github.com/argoproj/argo-cd/issues/15518)).
- Isolating deployed workloads from their node. That is the job of pod security admission or another admission
  policy (see "Security Considerations").

## Proposal

### Use cases

#### Use case 1:
As an admin installing Argo CD, I want a user who can create Applications in the `default` project to be unable to
deploy into the `argocd` namespace or create cluster-scoped resources other than the namespace it deploys to,
without having to lock down the project myself after installing.

#### Use case 2:
As a new user following the getting-started guide, I want to deploy the guestbook example to the local cluster
without creating a namespace or changing any project settings.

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
    namespace: argocd-apps
  clusterResourceWhitelist:
  # only the destination namespace itself, so that CreateNamespace=true works
  - group: ''
    kind: Namespace
    name: argocd-apps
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
```

| Field | Value | Reason |
|---|---|---|
| `sourceRepos` | `*` | The risk comes from where things are deployed and which kinds, not from the repository. Restricting repositories would break the getting-started guide without a security gain. |
| `destinations` | in-cluster, namespace `argocd-apps` | Blocks deploying into `argocd`, `kube-system`, `default` and remote clusters. A dedicated namespace rather than `default` (see "Choice of namespace" below). |
| `namespaceResourceWhitelist` | the ten kinds above | The kinds that common application charts use (see "Choice of kinds" below), plus the `ReplicaSet` and `Pod` children Argo CD needs to show the resource tree and pod logs. No RBAC kinds. |
| `clusterResourceWhitelist` | the `Namespace` named `argocd-apps` | Lets `CreateNamespace=true` and `managedNamespaceMetadata` work for the destination. Every other cluster-scoped resource is denied, including any other `Namespace`, `ClusterRole`, `ClusterRoleBinding` and `CustomResourceDefinition`. Restricting a cluster resource by name is supported since v3.3.0. |

#### Choice of namespace

The project deploys to a dedicated `argocd-apps` namespace instead of `default`, for two reasons:

- **Argo CD can be installed into `default`.** With `default` as the destination, a `Deployment` in that namespace
  could then run as `argocd-application-controller`, the escalation this proposal closes.
- **Some distributions treat `default` as privileged.** OpenShift lists `default` among its highly privileged
  projects, reserved for core cluster components: it always uses the `privileged` pod security profile, and
  admission plugins such as security context constraints do not apply there
  ([OpenShift documentation](https://docs.redhat.com/en/documentation/openshift_container_platform/4.16/html/authentication_and_authorization/understanding-and-managing-pod-security-admission)).
  A restricted project should not send workloads there by default.

`argocd-apps` is generic on purpose: the `default` project is used for more than the guestbook example, and the name
says where the project deploys rather than what.

A dedicated namespace has to exist before anything can be deployed into it. The project allows the single
`Namespace` named `argocd-apps`, so an Application with `CreateNamespace=true` creates it on the first sync. Other
ways to provide the namespace are listed in "Alternatives".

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

The proposed list permits four of the five Bitnami charts tested; bitnami/wordpress also needs
`PersistentVolumeClaim` (see "Open Questions"). The four charts that need cluster-scoped RBAC install cluster-wide
components, which a restricted default project should not allow.

Constraints:

- **An absent `namespaceResourceWhitelist` allows every namespaced kind.** A non-nil empty list denies them all, but
  it does not survive Argo CD writing the project: the field is `omitempty`, so `initializeDefaultProject` cannot
  store it, and a project created with `namespaceResourceWhitelist: []` through `kubectl` silently becomes
  allow-all after any edit through the API, CLI or UI. "No namespaced kinds" can be expressed reliably with a
  `namespaceResourceBlacklist` of `group: '*'`, `kind: '*'`, which is applied even when the whitelist is absent and
  survives edits. This proposal lists the allowed kinds in the whitelist instead (see "Alternatives").
- **A missing `clusterResourceWhitelist` denies all cluster-scoped kinds.** The proposed whitelist has a single
  entry restricted by name, so every other cluster-scoped resource stays denied.
- **`CreateNamespace=true` and `managedNamespaceMetadata`** both work for `argocd-apps`. Creating the namespace
  needs a `Namespace` task, and so does updating the metadata of an existing namespace; both are permitted only
  because the whitelist names `argocd-apps`. If an admin adds another destination namespace, a sync into it that
  has to create the namespace or manage its metadata fails with `resource :Namespace is not permitted in project`.
  A sync into an existing namespace without `managedNamespaceMetadata` needs no `Namespace` task and succeeds.
- **Who owns the namespace decides when it is deleted.** A namespace created through `CreateNamespace=true` is not
  tracked by any Application, so deleting an Application with cascade leaves `argocd-apps` in place. An Application
  that lists `argocd-apps` as a `Namespace` manifest does track it, and deleting that Application with cascade
  deletes the namespace together with every resource in it, including those of other Applications. Because
  `argocd-apps` is shared by every Application in the `default` project, the documentation should recommend
  `CreateNamespace=true` over a `Namespace` manifest, and the `argocd.argoproj.io/sync-options: Delete=false`
  annotation on any `Namespace` manifest that is used.
- **The whitelist also filters the resource tree.** The application controller drops any child resource whose kind
  the project does not permit, so with only `Deployment` and `Service` allowed the guestbook tree shows no
  `ReplicaSet` or `Pod`, and `argocd app logs` returns no output without an error. `apps/ReplicaSet` and `/Pod` are
  therefore in the whitelist. `Endpoints` and `EndpointSlice` are not needed because the default
  `resource.exclusions` in `argocd-cm` already hide them. For a `StatefulSet`, the `ControllerRevision` and the
  `PersistentVolumeClaim`s it creates are not shown in the tree; this does not affect the sync.
- **A sync fails as a whole** when any resource is not permitted, and the error lists every denied kind, so a user
  sees in one message what the project would need to allow.
- **Core mode** has no API server, and the core manifests do not contain an AppProject. The `default` project is
  created, with the same spec, when the `argocd` CLI starts its local API server in Core mode. Until then,
  Applications that reference `default` cannot sync, as today.
- **e2e tests** are not affected: the test fixture overwrites the `default` project spec.

The code change is limited to `initializeDefaultProject` and its unit tests. No API, CRD or code generation changes
are needed. The documentation changes are:

- the "The Default Project" section of `docs/user-guide/projects.md`, and an upgrade note;
- the getting-started guide and other examples that deploy to the `default` namespace, which change to
  `argocd-apps` with `CreateNamespace=true`;
- the namespace-scoped installation documentation (see "Risks and Mitigations");
- a new page of recommended practices for AppProjects, with example projects to copy, for example one for a team
  namespace and one for cluster add-ons. The `default` project documentation and the upgrade note link to it, so
  that users who reach the limits of `default` find how to create a project instead of widening it.

### Detailed examples

An Application in the `default` project that deploys the guestbook example to the `argocd-apps` namespace with
`CreateNamespace=true` creates the namespace and syncs:

```bash
argocd app create guestbook --repo https://github.com/argoproj/argocd-example-apps.git --path guestbook \
  --dest-server https://kubernetes.default.svc --dest-namespace argocd-apps --sync-option CreateNamespace=true
argocd app sync guestbook
```

The same Application with `--dest-namespace default`, as in the current getting-started guide, is rejected with
`application destination server 'https://kubernetes.default.svc' and namespace 'default' do not match any of the
allowed destinations in project 'default'`. Today it syncs.

An Application in the `default` project that deploys a `Deployment` into the `argocd` namespace with
`serviceAccountName: argocd-application-controller` is rejected, because `argocd` is not a permitted destination.
Today the same Application syncs, and the Deployment runs with the application controller's permissions.

An Application in the `default` project that deploys a `RoleBinding` in the `argocd-apps` namespace is rejected with
`resource rbac.authorization.k8s.io:RoleBinding is not permitted in project default`. Today it syncs, whatever role
it binds.

### Security Considerations

This proposal reduces the default attack surface of a fresh install. The most important restriction is the
destination: restricting kinds alone is not enough. A project limited to `Deployment` and `Service` but with
`destinations: '*'` still allows the escalation in the example above, because a single `Deployment` in the `argocd`
namespace can run as the application controller's service account, which has broad permissions on every managed
cluster.

The destination is the dedicated `argocd-apps` namespace rather than `default`, so the restriction also holds when
Argo CD itself is installed into `default`. It does not hold if Argo CD is installed into `argocd-apps`, which the
installation documentation should advise against.

Within the `argocd-apps` namespace, the allowed kinds do not widen what an Application can already do with a
`Deployment` or a `Pod`. Either can run as any `ServiceAccount` in the namespace and mount its token, so allowing
`Secret` and `ServiceAccount` adds no new identity: a new `ServiceAccount` has no permissions until something binds a
role to it. At the Kubernetes API level, `ConfigMap`, `NetworkPolicy`, `PodDisruptionBudget` and `StatefulSet` only
affect workloads in the same namespace.

The kinds that would cross that API boundary are the RBAC kinds, and they are left out on purpose. A single
`RoleBinding` that references the `cluster-admin` `ClusterRole` gives full control of the namespace, and Argo CD
can create it because the application controller has the permissions to grant it.

The project limits what Argo CD applies, not what the applied workloads can do at runtime. A namespace boundary
does not isolate a workload from its node: a `Pod` admitted at the `privileged` pod security level can use host
namespaces and `hostPath` mounts, and through the node it can reach resources outside `argocd-apps`, for example
the service account tokens of other Pods on the same node. The control that limits this is pod security admission,
or another admission policy, not the project's destinations or kinds. Unless the cluster configures a different
pod security default, an unlabeled namespace gets the `privileged` level, so this is true of `argocd-apps` and
of `default` alike, and of the current unrestricted project. Clusters that need node isolation must enforce it
with pod security admission or a separate admission policy.

Allowing the `argocd-apps` `Namespace` also lets an Application set the namespace's labels, either in a manifest or
through `managedNamespaceMetadata`, including `pod-security.kubernetes.io/enforce: privileged`. Admins who enforce
pod security per namespace should therefore create and label `argocd-apps` themselves and remove the `Namespace`
entry from the project, so that Applications cannot change its labels. A cluster-wide pod security default does not
help here, because namespace labels override it; an admission policy that does not depend on namespace labels, such
as a `ValidatingAdmissionPolicy`, does.

Users who widen the `default` project again take on the same risk as today.

### Risks and Mitigations

- **Users of a fresh install hit permission errors** when they deploy a kind outside the list, for example a chart
  with `Role`/`RoleBinding`, a `PersistentVolumeClaim` or cluster-scoped resources. Mitigation: the error names the
  project and every denied kind, and the documentation explains how to create a dedicated project or widen
  `default`.
- **Tools or tutorials that assume an unrestricted `default` project** stop working on fresh installs. Mitigation:
  release notes and an upgrade note.
- **Applications that deploy to the `default` namespace** are rejected on fresh installs, and an Application that
  targets `argocd-apps` without `CreateNamespace=true` fails until the namespace exists. Mitigation: the destination
  error names the project, the getting-started guide and examples use `argocd-apps` with `CreateNamespace=true`, and
  the upgrade note explains both.
- **Namespace-scoped installs** (`namespace-install.yaml`) usually deploy with credentials limited to specific
  namespaces, added with `argocd cluster add --in-cluster --namespace <namespace>`. Those credentials normally cannot
  create `argocd-apps` or deploy into it, so the `default` project is not usable as created. Mitigation: the
  namespace-scoped installation documentation explains how to change the `default` project's destination to a
  namespace the credentials cover, or how to create a dedicated project.

### Upgrade / Downgrade Strategy

The change targets 4.0.0. Reviewers agreed that a major release is the right place for it, and that it is acceptable
for users who delete and recreate the `default` project to get the restricted spec.

| Situation | Behavior after the change |
|---|---|
| Existing install, upgraded | No change. The existing `default` project is kept as is. |
| Fresh install | Gets the restricted project. |
| `default` project deleted by a user | Recreated with the restricted spec the next time an API server starts (in Core mode, the next time the CLI starts its local API server). Until then, Applications that reference it cannot sync, as today. Today it is recreated unrestricted. |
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
| Keep `default` as the destination namespace | Unsafe when Argo CD is installed into `default`, and sends workloads into a namespace that OpenShift treats as highly privileged (see "Choice of namespace"). A code guard for the first case would be special-case logic and does not address the second. |
| Dedicated namespace that the user creates, with no cluster-scoped kinds | Stricter, but adds a `kubectl create namespace` step to the getting-started guide, and `CreateNamespace=true` and `managedNamespaceMetadata` fail with a permission error that is confusing for new users. A fallback if reviewers object to any cluster-scoped entry. |
| Dedicated namespace that the API server creates at startup | `argocd-server` cannot create namespaces today (its `ClusterRole` only allows `delete`, `get` and `patch`), so its RBAC would have to be widened. It would also create a namespace on every install, whether used or not, and cannot work for namespace-scoped installs. |
| Make the spec configurable (flag, `argocd-cm` key or Helm value) | Useful, but a larger change. Can follow if there is demand. |
| Only document the risk | That is the current state, and it has not changed defaults since 2022. |
