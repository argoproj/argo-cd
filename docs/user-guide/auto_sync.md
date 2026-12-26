# Automated Sync Policy

Argo CD has the ability to automatically sync an application when it detects differences between
the desired manifests in Git, and the live state in the cluster. A benefit of automatic sync is that
CI/CD pipelines no longer need direct access to the Argo CD API server to perform the deployment.
Instead, the pipeline makes a commit and push to the Git repository with the changes to the
manifests in the tracking Git repo.

To configure automated sync run:
```bash
argocd app set <APPNAME> --sync-policy automated
```

Alternatively, if creating the application an application manifest, specify a syncPolicy with an
`automated` policy.
```yaml
spec:
  syncPolicy:
    automated: {}
```
Application CRD now also support explicitly setting automated sync to be turned on or off by using `spec.syncPolicy.automated.enabled` flag to true or false. When `enable` field is set to true, Automated Sync is active and when set to false controller will skip automated sync even if `prune`, `self-heal` and `allowEmpty` are set.
```yaml
spec:
  syncPolicy:
    automated:
      enabled: true
```

> [!NOTE]
> Setting the `spec.syncPolicy.automated.enabled` flag to null will be treated as if automated sync is enabled. When the `enabled` field is set to false, fields like `prune`, `selfHeal` and `allowEmpty` can be set without enabling them.

## Temporarily toggling auto-sync for applications managed by ApplicationSets

For a standalone application, toggling auto-sync is performed by changing the application's `spec.syncPolicy.automated` field. For an ApplicationSet managed application, changing the application's `spec.syncPolicy.automated` field will, however, have no effect.
[Controlling Resource Modification](../operator-manual/applicationset/Controlling-Resource-Modification.md) has more details about how to perform the toggling for applications managed by ApplicationSets.

If you only need to disable auto-sync so that you can roll back an application, consider using
[rollback-aware automated sync](#rollback-aware-automated-sync) instead. It lets you roll back while auto-sync
stays enabled, so you don't need to change the ApplicationSet at all.


## Automatic Pruning

By default (and as a safety mechanism), automated sync will not delete resources when Argo CD detects
the resource is no longer defined in Git. To prune the resources, a manual sync can always be
performed (with pruning checked), or you can opt in to [default prune for manual sync](#default-manual-sync-options)
via `syncPolicy.manualDefaults.prune`. Pruning can also be enabled to happen automatically as part of the
automated sync by running:

```bash
argocd app set <APPNAME> --auto-prune
```

Or by setting the prune option to true in the automated sync policy:

```yaml
spec:
  syncPolicy:
    automated:
      prune: true
```

## Default Manual Sync Options

You can configure defaults for **manual** syncs (UI, CLI, or API) without enabling automated
sync by setting `spec.syncPolicy.manualDefaults`.

> [!IMPORTANT]
> When `manualDefaults` is **not** set, API, CLI, and UI manual-sync behavior is unchanged from
> previous Argo CD releases (for example, `argocd app sync` without `--prune` does not prune).
> Behavior changes only after you populate this field.

When `manualDefaults` is set and a sync request omits a value, Argo CD uses these defaults:

| Field | Default (when field set) | Meaning |
|-------|---------|---------|
| `prune` | `true` | Delete resources missing from Git |
| `dryRun` | `false` | Preview-only sync |
| `applyOnly` | `false` | Use apply strategy instead of hooks |
| `force` | `false` | Pass `--force` to kubectl |

> [!WARNING]
> The `prune: true` default applies whenever the `manualDefaults` object is present — including
> when you only set another field (for example `manualDefaults: {force: true}` or
> `{dryRun: true}`). Manual syncs then prune unless you set `prune: false` explicitly.
> The CLI (`argocd app create` / `app set` with `--sync-dry-run` / `--sync-force` /
> `--sync-apply-only`) and UI write `prune: false` in those cases so enabling force, dry-run,
> or apply-only alone does not opt into pruning. Declarative Git manifests must set
> `prune: false` themselves if that is the intended behavior.

An explicit value on the sync request always takes precedence. These settings are independent of
`syncPolicy.automated.*`.

In the **bulk sync** panel (syncing multiple Applications at once), each checkbox applies only
when you toggle it. Untouched flags fall back per Application to that app's `manualDefaults`
(same as the single-app sync panel), then to legacy defaults (`false`, except `prune` defaults
to `true` when `manualDefaults` is set and `prune` is omitted). Toggling a checkbox on or off
forces that value for every selected app.

```bash
argocd app set <APPNAME> --sync-prune --sync-dry-run=false --sync-apply-only=false --sync-force=false
```

Or declaratively:

```yaml
spec:
  syncPolicy:
    manualDefaults:
      prune: true
      dryRun: false
      applyOnly: false
      force: false
```

> [!NOTE]
> When `manualDefaults` is set, manual syncs use it for omitted request fields (`prune`,
> `dryRun`, `applyOnly`, and `force`). ApplicationSet RollingSync applies `prune`, `applyOnly`,
> and `force` from `manualDefaults`, but **ignores `dryRun`**: a dry-run sync never leaves the
> Application Synced/Healthy, which would stall the rollout. Automated sync behavior is
> controlled only by `syncPolicy.automated`.
> For RollingSync prune specifically: if automated sync is still enabled on the generated
> Application, `automated.prune` is used; otherwise RollingSync falls back to
> `manualDefaults.prune`. RollingSync apps without `manualDefaults` keep the previous behavior
> (use `automated.prune` only when automated sync is enabled).
>
> **Rollback does not use `manualDefaults`.** A rollback builds its sync operation from the
> rollback request (`prune` / `dryRun` as provided) and does not fall back to
> `syncPolicy.manualDefaults` for omitted fields.

## Automatic Pruning with Allow-Empty (v1.8)

By default (and as a safety mechanism), automated sync with prune have a protection from any automation/human errors 
when there are no target resources. It prevents application from having empty resources. To allow applications have empty resources, run:

```bash
argocd app set <APPNAME> --allow-empty
```

Or by setting the allow empty option to true in the automated sync policy:

```yaml
spec:
  syncPolicy:
    automated:
      prune: true
      allowEmpty: true
```

## Automatic Self-Healing
By default, changes that are made to the live cluster will not trigger automated sync. To enable automatic sync 
when the live cluster's state deviates from the state defined in Git, run:

```bash
argocd app set <APPNAME> --self-heal
```

Or by setting the self-heal option to true in the automated sync policy:

```yaml
spec:
  syncPolicy:
    automated:
      selfHeal: true
```

By default, self-heal creates a resource-scoped sync operation (similar to selective sync), so hooks are not run.

To opt in to full-sync semantics for self-heal (which allows hooks to run), set this sync option:

```yaml
spec:
  syncPolicy:
    syncOptions:
      - SelfHealFullSync=true
```

> [!WARNING]
> `SelfHealFullSync=true` makes each self-heal attempt sync the full application instead of only out-of-sync resources.
> This can increase sync time and Kubernetes API load for large applications.

> [!NOTE]
> Disabling self-heal does not guarantee that live cluster changes in multi-source applications will persist. Although one of the resource's sources remains unchanged, changes in another can trigger `autosync`. To handle such cases, consider disabling `autosync`.

## Automatic Retry with a limit

Argo CD can automatically retry a failed sync operation using exponential backoff. To enable, configure the `retry` field in the sync policy:

```yaml
spec:
  syncPolicy:
    retry:
      limit: 5 # number of retries (-1 for unlimited retries)
      backoff:
        duration: 5s # base duration between retries
        factor: 2 # exponential backoff factor
        maxDuration: 3m # maximum duration between retries
```

- `limit`: number of retry attempts. Set to `-1` for unlimited retries.
- `backoff.duration`: base wait time before the first retry.
- `backoff.factor`: multiplier applied after each failed attempt.
- `backoff.maxDuration`: maximum wait time between retries, regardless of the number of attempts.

An automated sync of an Application without a `retry` field is retried 5 times. To change that default for all such
Applications, set `application.sync.retry.limit` in the `argocd-cm` ConfigMap. The same limit applies to the syncs
that an ApplicationSet with the RollingSync strategy triggers:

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
  application.sync.retry.limit: "10"
```

## Automatic Retry Refresh on new revisions

This feature allows users to configure their applications to refresh on new revisions when the current sync is retrying. To enable automatic refresh during sync retries, run:

```bash
argocd app set <APPNAME> --sync-retry-refresh
```

Or by setting the `retry.refresh` option to `true` in the sync policy:

```yaml
spec:
  syncPolicy:
    retry:
      refresh: true
```

## Automated Sync Semantics

* An automated sync will only be performed if the application is OutOfSync. Applications in a
  Synced or error state will not attempt automated sync.
* Automated sync will only attempt one synchronization per unique combination of commit SHA1 and
  application parameters. If the most recent successful sync in the history was already performed
  against the same commit-SHA and parameters, a second sync will not be attempted, unless `selfHeal` flag is set to true.
* If the `selfHeal` flag is set to true, then the sync will be attempted again after self-heal timeout (5 seconds by default)
which is controlled by `--self-heal-timeout-seconds` flag of `argocd-application-controller` deployment.
* Automatic sync will not reattempt a sync if the previous sync attempt against the same commit-SHA
  and parameters had failed.

* Rollback cannot be performed against an application with automated sync enabled, unless
  [rollback-aware automated sync](#rollback-aware-automated-sync) is enabled for the application.
* The automatic sync interval is determined by [the `timeout.reconciliation` value in the `argocd-cm` ConfigMap](../faq.md#how-often-does-argo-cd-check-for-changes-to-my-git-or-helm-repository), which defaults to `120s` with added jitter of `60s` for a maximum period of 3 minutes.

## Rollback-Aware Automated Sync

By default, a rollback is rejected while automated sync is enabled, because the next automated sync would immediately
re-deploy the revision you just rolled back from. The usual workaround is to disable automated sync, roll back, fix the
offending commit, and re-enable automated sync.

Rollback-aware automated sync removes those manual steps. When it is enabled, a rollback is accepted while automated
sync stays on, and Argo CD remembers the revision it rolled back from. Automated sync then skips that revision and
resumes when a commit that carries the resume trailer generated by the rollback reaches the application source.

> [!NOTE]
> The resume trailer needs a commit message to carry it, so it applies to Git sources. An application whose sources are all Helm chart repositories or OCI artifacts resumes on any new revision instead, and an application that uses the source hydrator resumes when a new revision changes the files under its sync path. Read [Semantics and edge cases](#semantics-and-edge-cases) before relying on the pause.

The feature is off by default. Enable it instance-wide in the `argocd-cm` ConfigMap:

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
  application.rollbackAwareAutoSyncEnabled: "true"
```

Or enable it for a single application, which overrides the instance-wide default in either direction:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: guestbook
  namespace: argocd
spec:
  syncPolicy:
    automated:
      rollbackAware: true
```

The same field is available from the CLI:

```bash
argocd app set guestbook --sync-policy automated --rollback-aware
```

In the UI, use the **PAUSE AFTER ROLLBACK** checkbox next to the other automated sync options in the application details
summary. When the application does not set the field, the checkbox shows the instance-wide default.

Applications generated by an ApplicationSet inherit the value from `spec.template.spec.syncPolicy.automated.rollbackAware`.

### How it works

1. You roll back the application to an earlier entry in its history. Automated sync stays enabled.
2. Once the rollback succeeds, Argo CD records the revision the application was rolled back from in
   `status.rolledBackRevision` (`status.rolledBackRevisions` for multi-source applications), together with a
   generated resume code in `status.autoSyncResumeCode`.
3. The application is now OutOfSync, because the source still points at the rolled-back revision. Automated sync
   skips it and sets an `AutoSyncPausedWarning` condition on the application explaining why. The condition, the UI
   and the CLI show the trailer that resumes automated sync, for example `Argocd-Resume: k3v9x2m7q4t8w1zp`.
4. You push a fix and add the trailer to the message of one of its commits.
5. Argo CD finds the trailer in a commit made after the rolled-back revision, clears the record and automated sync
   deploys the fix as usual. Commits without the trailer leave the pause in place, so an unrelated commit in a
   monorepo does not deploy the revision you rolled back from.

For an application that uses the source hydrator, Argo CD records no resume code. The condition, the UI and the CLI
name the application's sync path instead of a trailer, and automated sync resumes once a new revision changes the
files under that path. A new revision that only changes other paths on the sync branch keeps the pause.

Because the record lives in the application status, it is not affected by an ApplicationSet re-applying the
application spec.

### The resume trailer

The trailer is a [Git trailer](https://git-scm.com/docs/git-interpret-trailers): a `Key: value` line in the last
paragraph of the commit message.

```text
fix: restore the readiness probe

Argocd-Resume: k3v9x2m7q4t8w1zp
```

You can add it when you commit:

```bash
git commit -m "fix: restore the readiness probe" --trailer "Argocd-Resume: k3v9x2m7q4t8w1zp"
```

* The code has to match exactly. The same text anywhere else in the commit message is not a trailer and is ignored.
* Any commit after the rolled-back revision, up to the revision the application source resolves to, can carry the
  trailer. It does not have to be the latest one, and it does not have to touch the application path.
* If you squash commits when merging, check that the trailer ends up in the last paragraph of the squashed commit
  message.
* Each rollback has one code. Rolling back again while a revision is still recorded keeps the same code.
* Anyone who can read the application can read the code. It tells Argo CD which commit you consider the fix, and it
  is not a secret.

### Checking whether automated sync is paused

While automated sync is skipping a rolled-back revision, the application has an `AutoSyncPausedWarning` condition.
In the UI, the condition is shown on the application details page, and the sync status panel shows which revision is
being skipped and the trailer that resumes automated sync, with a button to copy it. From the CLI, `argocd app rollback`
prints the trailer once the rollback is done, and the condition, the skipped revision and the trailer are listed in
the output of:

```bash
argocd app get guestbook
```

The condition is removed when automated sync resumes.

When the feature is enabled for an application, the rollback dialog in the UI no longer asks you to disable automated
sync before rolling back.

If you want to be alerted when an application stays paused for too long, you can expose the `AutoSyncPausedWarning`
condition as a Prometheus metric. See
[Exposing Application conditions as Prometheus metrics](../operator-manual/metrics.md#exposing-application-conditions-as-prometheus-metrics).

### Semantics and edge cases

* Only the most recent rollback is remembered. Rolling back again replaces the record.
* Any successful sync of a different revision clears the record, including a manual sync. A manual sync to the
  rolled-back revision itself is treated as a deliberate override and also clears the record. A manual sync does
  not need the trailer.
* The record is also cleared when the application becomes Synced without a sync running. This happens when you
  revert the offending commit, because the new revision renders the same manifests as the one you rolled back to.
  The revert does not need the trailer either.
* Self-heal is paused as well. Self-heal syncs the application to the revision in Git, which is the one you rolled
  back from, so changes made directly in the cluster are not reverted while automated sync is paused. Self-heal
  starts working again once automated sync resumes.
* If the rollback operation fails, nothing is recorded and automated sync continues as before.
* Rolling back to the revision that is currently deployed is not a rollback away from anything, so there is nothing
  new to record. An existing record is kept rather than cleared, so repeating a rollback does not give up the pause.
  The revision that gets recorded is always the deployed one, which is not necessarily the revision the
  application source resolves to. If a Git source has already moved to a newer commit that has never been deployed,
  that commit was made before the rollback and carries no trailer, so automated sync does not deploy it either:
  push a commit with the trailer or sync manually. A Helm chart repository or an OCI source that has moved to a
  newer revision is deployed, because any revision other than the recorded one resumes automated sync.
* Only the revision is remembered, not the rest of the application source. If a rollback targets a history entry with
  the same revision but different source settings, such as different Helm values, nothing is recorded and the next
  automated sync will re-apply the current settings. Disable automated sync for that rollback instead.
* A Helm chart repository or an OCI artifact has no commit message, so an application whose sources are all of
  these kinds gets no resume code and resumes when the source resolves to any new revision.
* An application that uses the source hydrator gets no resume code either. Its sync branch also moves when other
  applications hydrate to it, so it resumes only when a new revision changes the files under its sync path. A new
  revision that leaves the path as it was at the rolled back revision keeps the pause.
* For a multi-source application there is one code, and a commit that carries it in any one of the Git sources ends
  the pause. If the fix needs changes in more than one source, put the trailer on the change that lands last. A new
  revision of a Helm chart repository or OCI source in the same application ends the pause without the trailer.
* If the number of sources in the application changes, automated sync resumes.
* The trailer is searched in the commits that the new revision contains and the rolled-back revision does not. If
  you point `targetRevision` at an older commit of the same history there are no such commits, so automated sync
  stays paused. Sync manually in that case.
* If the repository is configured with a clone depth, commits beyond that depth are not searched. See
  [Shallow clones](#shallow-clones).
* Automated sync also stays paused while Argo CD cannot resolve the application source at all, or cannot search its
  commits, for example during a repository outage. The record is kept until a successful comparison shows which
  revision the source points at, and the search is repeated on the next reconciliation.
* If the rolled-back revision itself can no longer be fetched, for example because a force-push removed it and the Git
  server no longer serves it, the trailer search, or the path comparison for a source hydrator application, fails on
  every reconciliation, and automated sync stays paused unless another source of the same application ends the pause.
  The condition still names what automated sync is waiting for, and the cause shows only as a warning in the
  application controller logs. Sync manually to clear the record.
* The record is written whenever rollback-aware automated sync is enabled for the application, even if automated sync
  is disabled at the time of the rollback. Re-enabling automated sync later will therefore not re-deploy the
  rolled-back revision.
* If you disable the feature while a revision is recorded, automated sync stops consulting the record immediately. The
  record stays in the status until the next successful sync clears it.
* `revisionHistoryLimit` has no effect on the record.

### Shallow clones

The search for the resume trailer reads only the commits that the repository's [shallow clone](../operator-manual/high_availability.md#shallow-clone)
`depth` makes available. If `depth` is set too low for how often the repository receives commits, the commit that
carries the trailer may fall outside the fetched history, and automated sync stays paused even though the trailer is
there.

If you use shallow clones together with rollback-aware automated sync, set `depth` to a value large enough to cover the
commits that land between a rollback and the fix. For example, a repository that was set to `depth: "1"` because a
full clone timed out can use `depth: "1000"` instead. Set it in the repository secret, or with the `--depth` flag
of `argocd repo add`.
