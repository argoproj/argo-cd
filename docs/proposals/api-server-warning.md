---
title: Expose API server warnings on Argo CD UI
authors:
  - "@toVersus"
sponsors:
  - "@nodari-dev"
reviewers:
  - "@keithchong"
  - "@ppapapetrou76"
  - "@ranakan19"
  - "@nitishfy"
  - "@nodari-dev"
approvers:
  - "@keithchong"
  - "@ppapapetrou76"

creation-date: 2026-07-26
last-updated: 2026-12-15
---

# Expose API server warnings on Argo CD UI

This is the proposal for exposing API server warnings (e.g., Validating Admission Webhook/Policy,
deprecated APIs) on Argo CD UI.

Related Issues:
* [Expose validation webhook warnings in Argo CD UI](https://github.com/argoproj/argo-cd/issues/9256)

## Open Questions

* **Is `SyncWarning` the right application condition type?** gitops-engine captures the warning
	during the sync operation, but the controller builds Application conditions later during
	reconciliation. Without adding a field to the Application CRD, the sync result message is the only
	place where that signal is preserved, so the controller looks for the `Warning:` prefix there.
	`KubeAPIWarning` was considered, but `SyncWarning` matches the sync result source and leaves room
	for other warning sources that may use the same path later.
* **How many resources should the condition list?** It lists up to 10 and folds the rest into a
  count. A condition message has no length limit of its own today, but it is not unbounded either,
  since the whole Application still has to fit within the etcd request size. The number is a
  readability call more than a hard constraint.
* **Are the changes to gitops-engine acceptable, especially how the warning handler is injected?**
  This proposal touches a fair amount of gitops-engine. It changes the `ResourceOperations` layer,
  `runResourceCommand`, and the per-operation client wiring. The most delicate part is how the
  per-operation `WarningHandler` reaches the kubectl command path. We wrap the shared
  `RESTClientGetter` so that only `ToRESTConfig` carries the handler, while the discovery client and
  REST mapper stay shared (see
  [Delivering the handler to the real requests](#delivering-the-handler-to-the-real-requests)). Is
  this wiring acceptable to gitops-engine maintainers, or is there a cleaner, more idiomatic injection
  point? And since gitops-engine is a shared library, could these changes affect consumers other than
  Argo CD?

## Summary

When the Kubernetes API server returns a warning while Argo CD applies a resource (for example from a
Validating Admission Webhook or Policy, or a deprecated API), that warning is currently only written
to the application-controller log, so users never see it in the UI. This proposal surfaces those
warnings per resource. As the application-controller applies, creates, or replaces a resource during
a sync, a per-operation client-go `WarningHandler` records any API server warning and folds it into
that resource's sync message. The application controller then reports a `SyncWarning` application condition listing the
resources that warned, so the UI can flag the Application. The sync stays `Succeeded` and the
Application stays `Synced`, because a warning does not block the change.

## Motivation

Kubernetes provides a mechanism for the API server to return warnings to clients. This lets users be
notified of settings that should be changed, or that are recommended to be changed. For details,
see [Warning: Helpful Warnings Ahead](https://kubernetes.io/blog/2020/09/03/warnings/).
Warnings are returned via the `Warning` HTTP response header and typically originate from:

- Deprecated APIs
- [Validating Admission Webhook](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/)
- [Validating Admission Policy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)

kubectl, a Kubernetes client, prints any warnings it receives to stderr. Unlike errors, warnings do not
block the resource modification, so the change itself completes successfully. In Argo CD, however,
these warnings are only recorded in the Argo CD application-controller logs and cannot be seen
by users from the Argo CD UI.

### Goals

- When Argo CD syncs an Application (through the UI, CLI, or automated sync) and the API server
  returns a warning, display that warning on a per-resource basis.

### Non-Goals

- Display warnings when showing a resource diff through the Argo CD UI or CLI.
- Display warnings from direct live resource patch or delete requests handled outside of an
  Application sync (e.g., live edits or deletions via the Argo CD API server).

## Proposal

When the Argo CD application-controller applies, creates, or replaces a resource during a sync, it
captures API server warnings using client-go's
[WarningHandler](https://pkg.go.dev/k8s.io/client-go/rest#WarningHandler). Each resource operation
gets its own dedicated `WarningHandler` (per-resource basis) that writes the warning into a
dedicated buffer, separate from kubectl's stderr. client-go folds the captured warning into the
message with a `Warning:` prefix, and it is preserved, together with the normal output, as that
resource's sync message.

The Argo CD UI already displays sync results on a per-resource basis, so the warning message is
surfaced there as part of the result. For application level visibility the application controller adds
a `SyncWarning` application condition listing the resources whose sync message carries a warning. Argo CD renders
any condition type ending in `Warning` as a warning, so the existing status bar picks it up without a
UI change. No sync status or operation phase changes, so a sync that warns still reports `Succeeded`
and the Application still reports `Synced`.

### Use cases

Cluster administrators and platform teams often delegate Argo CD permissions to developers, letting
them deploy applications in a self-service manner. This feature is primarily aimed at such cluster
administrators and platform teams.

#### Use case 1:

Ahead of a Kubernetes cluster version upgrade, there is no longer any need to individually notify
developers to update manifests that use deprecated APIs. Developers can notice the deprecated API
warning messages shown in the Argo CD UI on their own and update their manifests accordingly.

#### Use case 2:

Cluster administrators and platform teams use Validating Admission Webhooks/Policies to enforce
guardrails for cluster users. These guardrails also encode best practices for improving the security
and stability of applications.

In particular, when rolling out a security guardrail via a Validating Admission Webhook/Policy, it is
common to first run it in a warn-only mode (returning warnings without rejecting requests) so that
existing deployments are not broken. Once the administrator has confirmed, for example through the
Kubernetes API server's audit logs, that no new violations (warnings) are being emitted, they switch
the rule to reject resource creation/update.

With this feature, developers can see the warnings raised during this warn-only period directly in
the Argo CD UI and address them on their own, before the rule is switched to enforcement.

### Implementation Details/Notes/Constraints

#### Capturing API server warnings per resource

Argo CD never talks to the API server directly when it changes a resource. Every create, update, and
delete goes through gitops-engine's `ResourceOperations` interface, implemented by
`kubectlResourceOperations`.

```go
// ResourceOperations provides methods to manage k8s resources
type ResourceOperations interface {
	ApplyResource(ctx context.Context, obj *unstructured.Unstructured, dryRunStrategy cmdutil.DryRunStrategy, force, validate, serverSideApply bool, manager string) (string, error)
	ReplaceResource(ctx context.Context, obj *unstructured.Unstructured, dryRunStrategy cmdutil.DryRunStrategy, force bool) (string, error)
	CreateResource(ctx context.Context, obj *unstructured.Unstructured, dryRunStrategy cmdutil.DryRunStrategy, validate bool) (string, error)
	UpdateResource(ctx context.Context, obj *unstructured.Unstructured, dryRunStrategy cmdutil.DryRunStrategy) (*unstructured.Unstructured, error)
}
```

These operations fall into two distinct client paths:

- **Create / Apply / Replace** run kubectl's own command libraries
  (`k8s.io/kubectl/pkg/cmd/{apply,create,replace}`) in-process via `runResourceCommand`. Argo CD
  writes the target cluster's `rest.Config` to a temporary kubeconfig, builds a `cmdutil.Factory`
  from it (`kubeCmdFactory`), and runs the corresponding `*Options.Run(...)`. Both `ApplyOptions`
  and `ReplaceOptions` also receive a client-go dynamic client (`dynamic.NewForConfig`) for
  pruning and deletion during those operations.
- **Standalone Update / Delete** use the client-go dynamic client (`UpdateResource` and
  `KubectlCmd.DeleteResource`). Unlike `runResourceCommand`, these methods do not return a message
  string (`UpdateResource` returns the updated object and `DeleteResource` returns only an error),
  so capturing warnings from standalone updates and sync pruning deletions is out of scope for the
  initial implementation.

Admission warnings come back on write requests in the `Warning` HTTP response header. Within
`runResourceCommand`, both the kubectl command client and the dynamic client wired into apply and
replace send write requests, so the per-operation warning handler is attached to both.

##### Why each operation needs its own handler

client-go lets you register a `WarningHandler` that is called for every warning header a client
receives. The natural first idea is to register one handler on the shared `ResourceOperations` and
let it collect everything. It's worth seeing why that doesn't work, because the reason shapes the
rest of the design.

During a sync, Argo CD applies many resources at the same time. `processCreateTasks` starts one
goroutine per resource, and all of them share the same `ResourceOperations`. Several applies are
running together, so a shared handler would hear from all of them at once.

The catch is that a `WarningHandler` has no way of knowing which apply a given warning belongs to.
The callback only receives the warning text:

```go
HandleWarningHeader(code int, agent string, text string)
```

There is a context-aware variant, `HandleWarningHeaderWithContext`, that would in principle let us
pass a per-resource key along with the request. But kubectl's apply code issues its requests with an
empty `context.TODO()`, so nothing we attach ever reaches the handler. A single shared handler ends
up with one interleaved stream of warnings from many concurrent applies and no way to tell them
apart.

So instead of sharing, each operation gets its own handler that writes into a dedicated warning
buffer owned by that one call. Because the handler and its buffer belong to a single apply, its
warnings can never be confused with another resource's, no matter how many run in parallel:

```go
func (k *kubectlResourceOperations) runResourceCommand(...) (string, error) {
	// ...
	// One handler per operation, writing into this command's own warning buffer.
	warningBuf := &bytes.Buffer{}
	var warningHandler rest.WarningHandler
	if k.outputMode == outputModeLog { // server-side diff never surfaces warnings, so it gets none
		warningHandler = rest.NewWarningWriter(warningBuf, rest.WarningWriterOptions{Deduplicate: true})
	}
	// ...
}
```

##### Delivering the handler to the real requests

Creating a handler is only half the job. It still has to reach the client that actually sends the
request. client-go makes this simple. When you set `WarningHandler` on a `rest.Config` and build a
client from that config, the client copies the handler onto itself and applies it to every request it
sends. Putting the handler on the `rest.Config` a client is built from is therefore the supported way
to capture warnings. (It's also why a proposal to add a separate `WarningHandler` field to kubectl's
apply options was turned down, because the config already carries it, and a nil-defaulted field
would only risk erasing a handler that was already set. See
[kubernetes/kubernetes#126051](https://github.com/kubernetes/kubernetes/pull/126051#discussion_r1678696327).)

For the dynamic client used inside apply and replace this is direct. Copy the shared `rest.Config`,
set the handler on the copy, and build the dynamic client from the copy. Copying leaves the shared
config untouched so parallel operations don't interfere with one another.

The kubectl command path (Create, Apply, Replace) takes one more step, because it doesn't build
clients straight from a `rest.Config`. It goes through a `cmdutil.Factory`, and that factory also owns
expensive machinery we don't want to rebuild for every resource, namely the discovery client, the REST
mapper, and the parsed OpenAPI schema.

A `cmdutil.Factory` reaches the cluster through a `RESTClientGetter`. That small interface has a few
methods. `ToRESTConfig` returns the config clients are built from, while `ToRESTMapper` and
`ToDiscoveryClient` hand back the shared caches. We wrap the shared getter and override only
`ToRESTConfig`, so it returns a config copy that carries this operation's handler (and clears
`WarningHandlerWithContext`, which would otherwise take precedence in client-go). Every other method
falls through to the shared getter, so discovery and mapper caches are reused rather than rebuilt:

```go
// warningRESTClientGetter wraps the shared getter so the configs it hands out
// carry a per-operation warning handler, while discovery and mapper lookups
// still come from the shared caches.
type warningRESTClientGetter struct {
	genericclioptions.RESTClientGetter // the shared getter; caches live here
	warningHandler rest.WarningHandler
}

func (g *warningRESTClientGetter) ToRESTConfig() (*rest.Config, error) {
	config, err := g.RESTClientGetter.ToRESTConfig()
	if err != nil {
		return nil, err
	}
	if g.warningHandler == nil {
		return config, nil
	}
	config = rest.CopyConfig(config) // copy so the shared config is never mutated
	config.WarningHandler = g.warningHandler
	config.WarningHandlerWithContext = nil
	return config, nil
}
```

`warningClients` ties the two paths together:

```go
func (k *kubectlResourceOperations) warningClients(warningHandler rest.WarningHandler) (cmdutil.Factory, *rest.Config) {
	if warningHandler == nil {
		return k.fact, k.config // server-side diff: no handler, reuse everything as-is
	}
	// Create / Apply / Replace: a factory that reuses the shared discovery/mapper caches.
	getter := &warningRESTClientGetter{RESTClientGetter: k.fact, warningHandler: warningHandler}
	fact := cmdutil.NewFactory(getter)
	// Dynamic client inside apply / replace: a config copy carrying the warning handler.
	cfg := rest.CopyConfig(k.config)
	cfg.WarningHandler = warningHandler
	cfg.WarningHandlerWithContext = nil
	return fact, cfg
}
```

Note that in kubectl, the parsed OpenAPI schema cache lives on the `cmdutil.Factory` itself rather
than on the underlying `RESTClientGetter`. In `newApplyOptions`, `o.OpenAPIGetter`, `o.Validator`,
and `o.Mapper` therefore continue to use the shared `k.fact` directly, while only `o.Builder` uses
the wrapped `applyFact`. That keeps the discovery client, REST mapper, and OpenAPI schema shared, so
the only extra memory an operation allocates is a small warning buffer and a shallow config copy.
That holds even when a single Application syncs thousands of resources, or when many Applications
sync at the same time.

#### SyncWarning application condition

By the time an operation returns, client-go has folded any captured warnings into its message with a
`Warning:` prefix, and that message is stored on the resource under
`status.operationState.syncResult.resources`.

On every reconciliation the application controller scans those messages. When a successful sync has
any, it reports a `SyncWarning` condition.

```go
func syncWarningCondition(state *v1alpha1.OperationState, now metav1.Time) *v1alpha1.ApplicationCondition {
	if state == nil || state.SyncResult == nil || !state.Phase.Successful() {
		return nil
	}

	warned := make([]*v1alpha1.ResourceResult, 0, len(state.SyncResult.Resources))
	for _, res := range state.SyncResult.Resources {
		if res != nil && strings.Contains(res.Message, syncWarningPrefix) {
			warned = append(warned, res)
		}
	}
	// ... name up to maxSyncWarningResourcesShown of them, summarise the rest as a count
}
```

The condition message would look like this.

```text
The last sync completed successfully but reported warnings for 2 resources
apps/Deployment:default/guestbook-ui, Service:default/guestbook-ui.
See each resource's message in the sync result for details.
```

Because `SetConditions` evaluates this type on every reconciliation, the condition disappears after
a later successful sync completes without warnings.

The condition only stores the resource list. Warning text stays on each resource result, which keeps
the Application condition small even when many resources report warnings.

No UI change is needed. Argo CD already renders condition types ending in `Warning` as warnings, so
the UI and Argo CD CLI pick it up unchanged.

#### Excluding kubectl's own client-side warnings

Not every line that starts with `Warning:` comes from the API server. While applying a resource,
kubectl also emits its own **client-side** warnings, and those must be told apart from the API server
warnings this proposal is about. There are two distinct sources:

- **API server warnings** arrive over the wire, in the HTTP `Warning` response header, and are handed
  to the `WarningHandler` we install. These are the ones we want to surface (Validating Admission
  Webhooks/Policies, deprecated APIs).
- **kubectl client-side warnings** are printed by kubectl itself, straight to its stderr, and never
  reach the `WarningHandler`. The most common one shows up when Argo CD applies RBAC resources. It
  first runs `kubectl auth reconcile` (which creates the object without the
  `last-applied-configuration` annotation) and then `kubectl apply`, so apply prints
  `Warning: resource ... is missing the ... last-applied-configuration annotation ...`.

##### False warnings from kubectl's client-side output

Originally the resource operations layer folded kubectl's stdout **and** stderr into the per-resource
message, and the warning handler wrote into that same stderr buffer. API server warnings and
kubectl's client-side warnings therefore ended up mixed in one message. Because the check is a plain
`strings.Contains(message, "Warning: ")`, a client-side warning alone was enough to raise the
condition even though the API server never returned anything. The RBAC
create-then-apply above is exactly that case. The sync succeeds cleanly, yet the resource was reported
with a warning.

##### kubectl's stderr

On a successful operation, kubectl writes only warnings to its stderr. The real result
(`configured`, `created`, `unchanged`, the object JSON) is always written to stdout,
never stderr. Everything kubectl sends to stderr is a warning about its own client-side apply
mechanics:

- the missing `last-applied-configuration` annotation (create-then-apply),
- client-side-apply to server-side-apply migration notices,
- "error calculating patch from the OpenAPI spec" fallbacks,
- a notice when apply would prune/delete an object.

None of these is feedback from the API server. So leaving stderr out of the message can only ever drop
a client-side warning. It can never drop a result or other useful output.

##### Separating the warning buffer from kubectl's stderr

Give the warning handler its own buffer, kept separate from kubectl's stderr. The per-resource message
is then built from stdout plus the API server warnings only, and kubectl's client-side stderr is left
out:

```go
func (k *kubectlResourceOperations) runResourceCommand(_ context.Context, obj *unstructured.Unstructured, executor commandExecutor) (string, error) {
	// ...

	warningBuf := &bytes.Buffer{} // API server warnings (via the Warning response header)
	stderrBuf := &bytes.Buffer{}  // kubectl's own client-side output
	// ...
	warningHandler = rest.NewWarningWriter(warningBuf, rest.WarningWriterOptions{Deduplicate: true})
	// ...
	return k.handleLogOutput(stdout, warnings) // message = stdout + API server warnings only
}
```

With the streams separated, the `strings.Contains(message, "Warning:")` check now only ever sees
genuine API server warnings, so the condition is raised only when the API server actually returned
one. The RBAC create-then-apply no longer trips it.

##### Dropping client-side warnings

This is deliberately narrow. The only thing removed from the message is kubectl's client-side
warnings, and as of today none of them is something Argo CD needs to surface. They are all about
kubectl's internal apply behavior, not the state of the resource. If a client-side warning that users
should see is ever introduced, this can be revisited (for example by logging it separately).

The failure path already behaved this way. When an operation fails, the message comes from the
returned error (`err.Error()`), not from stderr, so these client-side warnings were never part of a
`SyncFailed` message. This change only makes the success path consistent with that.

#### Capturing warnings for RBAC resources under client-side apply

RBAC resources take a slightly different path, so it is worth confirming that their warnings are still
captured.

RBAC objects such as `RoleBinding` and `ClusterRoleBinding` have an immutable `roleRef` field that a
plain `kubectl apply` cannot change on its own. To handle that, when server-side apply is disabled and
the resource is an `rbac.authorization.k8s.io/v1` type, Argo CD runs two commands in order:

1. `kubectl auth reconcile` reconciles the RBAC object, creating it if it is missing or recreating
   it if the immutable `roleRef` has to change. This step deliberately runs **without** a warning
   handler.
2. `kubectl apply` performs the normal apply. This step runs **with** the per-operation warning
   handler that `runResourceCommand` installs.

Warnings returned during step 2 (e.g., `UPDATE` admission warnings or deprecated API
warnings) are captured as usual. One known limitation is that if an admission webhook or policy is
scoped only to `CREATE` and `auth reconcile` creates or recreates the RBAC object in step 1, that
create-time warning is not captured because `auth reconcile` runs without a warning handler. This is
intentional for now to avoid plumbing warning-aware clients through the reconcile path. Under
server-side apply, `auth reconcile` is skipped and all RBAC warnings (including `CREATE`) are
captured.

### Detailed examples

### Security Considerations

#### Warning message and sensitive data

Built-in Kubernetes warnings (API deprecations, PodSecurity, and server-side field validation) do
not include secret values or sensitive payload data. Custom admission webhooks and
`ValidatingAdmissionPolicy` rules can return arbitrary text, so a poorly written webhook could in
theory include sensitive or internal details in a warning.

This follows the same trust model as API server error messages (such as admission rejections), which
Argo CD already surfaces verbatim in `status.operationState.syncResult.resources[].message`. Because
warning text is unstructured, Argo CD cannot reliably sanitize arbitrary webhook output. Keeping
sensitive data out of admission responses, both errors and warnings, remains the responsibility of
the webhook or policy author.

#### Visibility and RBAC

In Kubernetes, API server warnings are generally tied to the resource being applied rather than to
specific users.

Even if a cluster runs a custom admission webhook or policy that checks `userInfo` to return a
warning only to specific users, Argo CD performs syncs using the cluster ServiceAccount (or the
`AppProject`'s `DestinationServiceAccount`), not individual Argo CD user identities. As a result,
warnings scoped to specific end users are not returned during an Argo CD sync in the first place.

Conversely, any warning that is returned to Argo CD's ServiceAccount is stored on
`Application.status` (`syncResult.resources[].message` and `conditions`). Argo CD cannot restrict
warnings to specific users within the same Application: every user with `applications, get` RBAC on
that Application sees the same warnings, which is the same access boundary that already applies to
sync errors. If a custom warning should not be surfaced through Argo CD at all, the webhook or
policy can suppress it for Argo CD's ServiceAccount.

### Risks and Mitigations

#### Warnings can disappear on repeated syncs (client-side apply)

Admission webhooks and policies only run when there is an actual create or update. With client-side
apply, `kubectl apply` sends nothing to the API server for a resource that is already up to date
(reported as `unchanged`), so there is nothing to admit and no warning comes back.

The practical effect is that warnings shown on the first sync (when the resources were actually
created or changed) do not reappear if you sync the same, already-Synced Application again. Argo CD
does not persist the warnings. They exist only at the moment a resource is written.

Server-side apply behaves differently. Unless `ApplyOutOfSyncOnly=true` skips unchanged resources,
it sends the desired state to the API server on every sync, so admission checks that run on updates
(such as `ValidatingAdmissionPolicy` rules, Pod Security Admission, and update-scoped webhooks)
report their warnings consistently. Note that `CREATE`-only admission webhooks or policies still
only warn when a resource is first created and do not rerun on subsequent syncs of an existing
resource. If you need update-time warnings to show on every sync, enable server-side apply (without
`ApplyOutOfSyncOnly=true`) for the Application.

#### Warnings share the resource sync result message

Because warnings are stored in `ResourceResult.Message` without adding a new field to the
Application CRD, there are two considerations to keep in mind:

- **Detection relies on the `Warning: ` prefix:** Because the controller detects warnings by
  scanning `ResourceResult.Message` for `Warning: `, a non-API-server message containing that
  substring (such as a custom health check message) can also trigger the `SyncWarning` condition.
  (Captured warnings are preserved across subsequent hook and healthy-resource status updates in
  `syncContext` so health messages do not overwrite them.)
- **Application object size:** Warning text is stored per resource in
  `status.operationState.syncResult.resources[].message` without a dedicated size cap, matching how
  Argo CD already stores sync error messages. If an Application with a very large number of
  resources emits long warnings on every resource, the combined `Application.status` could approach
  Kubernetes API request or etcd size limits; per-resource or aggregate truncation can be added in a
  follow-up if needed in practice.

If either becomes a problem in practice, warnings can be tracked in a dedicated field (and/or
bounded) on `ResourceResult` in a future change.

### Upgrade / Downgrade Strategy

This only adds a `SyncWarning` Application condition, so the upgrade does not
change the Application CRD schema, sync status, or operation phase.

Two behavioral changes apply after upgrading:

- Sync warnings are routed to each operation's warning handler instead of client-go's default
  warning logger, so they are no longer written to the `argocd-application-controller` logs.
- Sync results persisted before the upgrade may still contain `kubectl`'s client-side `stderr`
  (such as `missing the kubectl.kubernetes.io/last-applied-configuration annotation`). Those
  Applications may display a `SyncWarning` condition after upgrading until their next sync.

After downgrade, the older controller does not include `SyncWarning` in the condition types
evaluated by `SetConditions`. No new `SyncWarning` conditions are set, and any `SyncWarning`
condition that was already present on an Application before the downgrade is preserved rather than
automatically cleared. Because it is a non-error warning condition, it does not affect sync or
health status; it will be re-evaluated once upgraded again, or can be removed manually from
`Application.status.conditions` if needed.

## Drawbacks

## Alternatives

Earlier approaches, with the reason each was set aside.

### New sync status and operation phase

One option was to expose warnings as sync state. A `SyncedWithWarning` result code would mark each
warned resource, and a `Warning` operation phase would aggregate them at the Application level while
still treating the sync as successful.

It was set aside because it adds a new sync status and a new operation state for an outcome that is
already `Synced` and `Succeeded`. The phase also breaks compatibility. An older `argocd` CLI does not
include `Warning` in its `Successful()` check, so it reads a successful sync as a failure and exits
with a non zero status. Containing that would have meant gating the phase behind a controller setting
defaulting to off, and flipping the default only in a later major version.

### A single shared warning handler

The first attempt ([argoproj/gitops-engine#493](https://github.com/argoproj/gitops-engine/pull/493))
registered one warning handler on the shared `ResourceOperations` and collected everything through
it. As explained in
[Why each operation needs its own handler](#why-each-operation-needs-its-own-handler), it can't tell
which resource a warning came from. Operations run concurrently on shared state, the handler callback
carries no request or resource identity, and kubectl's apply path drops the request context.

The design could in theory be rescued by keeping the shared handler and sorting each warning by the
goroutine it runs on, using a `map[goroutineID]buffer` behind a lock. It would even be correct,
because the handler runs synchronously on the same goroutine that made the request. The problem is
that Go does not expose goroutine IDs on purpose. Reading them means parsing runtime stack traces,
and the whole scheme falls apart the moment client-go handles a warning on a different goroutine.
That is far too fragile for a shared library, so we did not pursue it.

### A fresh factory rebuilt from the kubeconfig per operation

An earlier version of this proposal already gave each operation its own handler, but attached it
differently. Instead of wrapping the shared getter, it built a brand-new `cmdutil.Factory` for every
operation out of the temporary kubeconfig file on disk, and injected the handler through the
factory's `WrapConfigFn` hook.

That `WrapConfigFn` step existed only because of the trip through the kubeconfig file. A
`WarningHandler` is a function value and can't be written to a file, so it had to be re-attached in
memory after the factory reloaded the config. The bigger cost was rebuilding the whole factory per
operation. Each one recreated its own discovery client and REST mapper instead of reusing the caches
the shared factory already held. In a large sync that applies many resources of the same kind at once
these per-operation factories add up quickly, and the `--kubectl-parallelism-limit` semaphore does
not help here, because it is only held around the API call itself, not around this setup.

Wrapping the shared `RESTClientGetter` keeps the per-operation handler, reuses the shared caches, and
removes the `WrapConfigFn` workaround entirely, so it replaced this approach.
