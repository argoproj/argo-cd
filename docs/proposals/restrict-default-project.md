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
last-updated: 2026-12-08
---

# Restrict the default AppProject

Create the `default` AppProject with a minimal, locked-down spec instead of an unrestricted one.

Tracking issue: [#11058](https://github.com/argoproj/argo-cd/issues/11058)

## Open Questions

1. **Do we agree on the spec?** Especially: destinations limited to the in-cluster cluster and the `default`
   namespace, and kinds limited to `Deployment` and `Service` plus the `ReplicaSet` and `Pod` children they create.
2. **Should the kind list be broader?** For example `ConfigMap`, `Secret`, `Ingress` or `ServiceAccount`. A wider
   list makes more examples work, but every extra kind needs its own security review: `Secret`, `ServiceAccount`
   and `RoleBinding` carry escalation risk.
3. **Which release?** Existing installs are not affected (see "Upgrade / Downgrade Strategy" below), but new users
   see different behavior. Should this ship in 4.0.0, or in a minor release?
4. **Should we do anything for existing installs** that still have the unrestricted project? For example a warning
   in the UI, or an Application condition when the `default` project is unrestricted.
5. **Do we need an opt-out?** Options: documentation only (users patch the project back), or a setting to keep the
   old spec or to skip creating the project ([#15518](https://github.com/argoproj/argo-cd/issues/15518)).
6. **Is it acceptable that deleting `default` recreates the restricted version?** This changes behavior for users
   who delete the project to reset it.
7. **Anything to coordinate with the argo-helm chart?** The chart does not manage the `default` project today, so it
   should need no change, but chart users would benefit from a mention in its release notes.

## Summary

Argo CD creates a `default` AppProject that allows any source repository, any destination cluster and namespace, and
any resource kind, including cluster-scoped ones. Anyone who can create an Application in that project can deploy
anything anywhere, including into the `argocd` namespace itself.

This proposal changes the spec that Argo CD uses when it creates the `default` project. A newly created project
allows only the in-cluster cluster, only the `default` namespace, and only `Deployment`, `Service`, `ReplicaSet` and
`Pod` resources. That is enough for the guestbook example in the getting-started guide. Existing installs are not
affected, because Argo CD only creates the `default` project when it does not exist.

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
  - group: apps
    kind: Deployment
  - group: ''
    kind: Service
  - group: apps
    kind: ReplicaSet
  - group: ''
    kind: Pod
  # clusterResourceWhitelist omitted: no cluster-scoped kinds are allowed
```

| Field | Value | Reason |
|---|---|---|
| `sourceRepos` | `*` | The risk comes from where things are deployed and which kinds, not from the repository. Restricting repositories would break the getting-started guide without a security gain. |
| `destinations` | in-cluster, namespace `default` | Blocks deploying into `argocd`, `kube-system` and remote clusters. The getting-started guide already uses this destination. |
| `namespaceResourceWhitelist` | `apps/Deployment`, `/Service`, `apps/ReplicaSet`, `/Pod` | What the guestbook example contains, plus the children Argo CD needs to show the resource tree and pod logs. |
| `clusterResourceWhitelist` | none | No cluster-scoped kinds: no `ClusterRole`, `ClusterRoleBinding`, `CustomResourceDefinition`, `Namespace`, and so on. |

Constraints:

- **"No namespaced kinds" cannot be expressed.** A `nil` `namespaceResourceWhitelist` allows every namespaced kind,
  and only a non-nil empty list denies them all. The field is `omitempty`, so an empty list is stored as absent and
  then allows everything. The project therefore has to list the allowed kinds explicitly.
- **A missing `clusterResourceWhitelist` denies all cluster-scoped kinds**, which is the intended behavior.
- **`CreateNamespace=true`** fails for a new namespace in a project without cluster-scoped kinds
  (`resource :Namespace is not permitted in project`). With this spec the only allowed destination is `default`,
  which always exists, and a sync with `CreateNamespace=true` into `default` succeeds.
- **The whitelist also filters the resource tree.** The application controller drops any child resource whose kind
  the project does not permit, so with only `Deployment` and `Service` allowed the guestbook tree shows no
  `ReplicaSet` or `Pod`, and `argocd app logs` returns no output without an error. `apps/ReplicaSet` and `/Pod` are
  therefore in the whitelist. `Endpoints` and `EndpointSlice` are not needed because the default
  `resource.exclusions` in `argocd-cm` already hide them.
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

### Security Considerations

This proposal reduces the default attack surface of a fresh install. The most important restriction is the
destination: restricting kinds alone is not enough. A project limited to `Deployment` and `Service` but with
`destinations: '*'` still allows the escalation in the example above, because a single `Deployment` in the `argocd`
namespace can run as the application controller's service account, which has broad permissions on every managed
cluster.

Users who widen the `default` project again take on the same risk as today.

### Risks and Mitigations

- **Users of a fresh install hit permission errors** when they deploy anything other than a `Deployment`,
  `Service`, `ReplicaSet` or `Pod` to the `default` namespace. Mitigation: the error names the project and the
  denied resource, and the documentation explains how to create a dedicated project or widen `default`.
- **Tools or tutorials that assume an unrestricted `default` project** stop working on fresh installs. Mitigation:
  release notes and an upgrade note.

### Upgrade / Downgrade Strategy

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
| Create the project without any permissions | The getting-started guide fails immediately, and "no namespaced kinds" cannot be stored (see "Implementation Details/Notes/Constraints"). |
| Make the spec configurable (flag, `argocd-cm` key or Helm value) | Useful, but a larger change. Can follow if there is demand. |
| Only document the risk | That is the current state, and it has not changed defaults since 2022. |
