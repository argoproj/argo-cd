# Sync Phases and Waves

Sync phases and hooks define when resources are applied such as before or after the main sync operation. This makes it possible to define jobs, or any other resource to run or be applied in any specific order.

Argo CD has the following hook types:

| Hook         | Description                                                                                                                                                                |
|--------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `PreSync`    | Executes prior to the application of the manifests.                                                                                                                        |
| `Sync`       | Executes after all `PreSync` hooks completed and were successful, at the same time as the application of the manifests.                                                    |
| `Skip`       | Indicates to Argo CD to skip the application of the manifest.                                                                                                              |
| `PostSync`   | Executes after all `Sync` hooks completed and were successful, a successful application, and all resources in a `Healthy` state.                                           |
| `SyncFail`   | Executes when the sync operation fails.                                                                                                                                    |
| `PreDelete`  | Executes before Application resources are deleted. Only runs when the entire Application is being deleted, not during normal sync operations (even with pruning enabled. ) |
| `PostDelete` | Executes after all Application resources are deleted. _Available starting in v2.10._                                                                                       |

Adding the argocd.argoproj.io/hook annotation to a resource will assign it to a specific phase. During a Sync operation, Argo CD will apply the resource during the appropriate phase of the deployment. Hooks can be any type of Kubernetes resource kind, but tend to be Pod, Job, or Argo Workflows. Multiple hooks can be specified as a comma separated list.

## How phases work?

Argo CD will respect resources assigned to different phases, during a sync operation Argo CD will do the following:

1. Apply all the resources marked as PreSync hooks. If any of them fails the whole sync process will stop and will be marked as failed
2. Apply all the resources marked as Sync hooks. If any of them fails the whole sync process will be marked as failed. Hooks marked with SyncFail will also run
3. Apply all the resources marked as PostSync hooks. If any of them fails the whole sync process will be marked as failed.

Hooks marked with Skip will not be applied.

Here is a graphical overview of the sync process:

![phases](how_phases_work.png)

You can use this simple lifecycle method in various scenarios. For example you can run an essential check as a PreSync hook. If it fails then the whole sync operation will stop preventing the deployment from taking place. In a similar manner you can run smoke tests as PostSync hooks. If they succeed you know that your application has passed the validation. If they fail then the whole deployment will be marked as failed and Argo CD can then notify you in order to take further actions.

Hooks do not run during a selective sync operation. During the SyncFail phase, hooks can be used for cleanup and other housekeeping tasks. If a SyncFail hook itself fails, Argo CD does not take any additional action beyond marking the overall operation as failed.

During pruning, the wave order is reversed from the creation order. Resources in higher waves are pruned first.
If pruning any resource in a wave fails, the operation is marked as failed, and resources in lower waves are not processed.
This ensures that dependent resources are deleted in the correct order.

Cascading deletion of an Application also uses the reverse wave order. See [Deletion Order](app_deletion.md#deletion-order).

## Hook lifecycle and cleanup

Argo CD offers several methods to clean up hooks and decide how much history will be kept for previous runs.
In the most basic case you can use the argocd.argoproj.io/hook-delete-policy to decide when a hook will be deleted.
This can take the following values:

| Policy               | Description                                                                                                                                       |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------- |
| `HookSucceeded`      | The hook resource is deleted when the sync succeeds. For completion-based hooks such as `Job` or `Workflow`, this typically happens after the hook completes successfully. |
| `HookFailed`         | The hook resource is deleted after the hook failed.                                                                                                |
| `BeforeHookCreation` | Any existing hook resource is deleted before the new one is created (since v1.3). It is meant to be used with `/metadata/name`.                  |

Note that if no deletion policy is specified, Argo CD will automatically assume `BeforeHookCreation` rules.

> [!WARNING]
> Stick to the hook-delete-policy annotation for cleaning up hooks and avoid `ttlSecondsAfterFinished`
> on hook Jobs. Argo CD needs to read the Job to find out how the phase went, and if Kubernetes deletes
> it first, the sync can end up waiting for a hook that is not there any more.

## Read the revision of a sync from a hook

*Current Status: Alpha (Since v3.7)*

A hook can ask Argo CD to stamp information about its sync operation onto it with
`argocd.argoproj.io/inject-sync-info`, a comma-separated list of fields. The only field currently
supported is `revision`, the revision resolved for this sync operation. It stays fixed for the
operation even if the source branch advances while the hook runs, and each retry or later sync
stamps its own revision onto the hook it creates.

| Application   | Annotations written                                                                                                         |
|---------------|-----------------------------------------------------------------------------------------------------------------------------|
| Single-source | `argocd.argoproj.io/sync-revision`                                                                                          |
| Multi-source  | `argocd.argoproj.io/sync-revision-<position>` for each source, where `<position>` starts at `1` (as in `--source-position`) |
|               | `argocd.argoproj.io/sync-revision-<name>` for each source with a [`name`](multiple_sources.md)                              |

The annotations are written on the hook itself and, for a `batch/v1` Job, also on its Pod template so
that containers can read them through the Kubernetes Downward API:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  generateName: verify-release-
  annotations:
    argocd.argoproj.io/hook: PostSync
    argocd.argoproj.io/inject-sync-info: revision
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: verify
          image: busybox:1.37
          command: ["sh", "-c", 'echo "Synced revision: $SYNC_REVISION"']
          env:
            - name: SYNC_REVISION
              valueFrom:
                fieldRef:
                  fieldPath: metadata.annotations['argocd.argoproj.io/sync-revision']
```

An Application that uses `spec.sources` gets the multi-source annotations even if it lists only one source.
For multi-source Applications, prefer the name-keyed annotation: positions change when `spec.sources` is
reordered, names do not. A name-keyed annotation is skipped when the name is shared by another source, is
an integer, or does not form a valid annotation key: only letters, digits, `-`, `_` and `.`, ending in a letter or
digit, at most 49 characters. Names are never truncated or rewritten, so distinct names never share a key.
For a Helm repository source the revision is the chart version; for an OCI source it is the digest.

Kubernetes does not allow a Job's Pod template to change. A Job hook with a fixed `metadata.name` must
therefore be deleted before each sync, or the next sync cannot update it with the new revision and fails.
Use `generateName`, or keep `BeforeHookCreation` in `argocd.argoproj.io/hook-delete-policy` (the default when
no policy is set). For example, `HookSucceeded` alone keeps a failed Job, which then blocks the next sync.

Other kinds, such as an Argo Workflow or a Deployment used as a hook, get the annotation only on their own
metadata; Pods they create do not inherit it, so pass it on explicitly (for example as a Workflow parameter).

For an Application using the Source Hydrator, the revision is the hydrated commit that was synced. The value
differs from the Application's configured target revision and from the current head of its branch.

The value is the revision the operation is syncing, not proof that it was deployed or verified: a `PreSync`
hook runs before anything is applied, and a `SyncFail` hook can run after a partial sync. Treat a result as
evidence for that revision only from a hook that tests the deployment, such as a `PostSync` hook. If an
expected annotation is missing (for example a skipped source name), the Downward API supplies an empty
value; fail rather than falling back to resolving a branch.

The sync fails with an error if an opted-in hook lists an unknown field or if the operation has no
resolved revision, for example when syncing local manifests. The annotations are only added to the
hook applied for the operation; they do not change the desired manifest used for comparison.
`PreDelete` and `PostDelete` hooks do not run as part of a sync operation and are not supported.

When Helm hook annotations are mapped onto Argo CD hooks, delete-policy evaluation still follows Argo CD sync phases and sync result semantics rather than Helm's per-hook-event lifecycle. For example, a `PreSync` resource mapped from Helm may remain available until later phases finish, and passive resources such as `ServiceAccount` do not have a completion state like `Job` or `Workflow`.

## PreDelete and PostDelete Hooks

### PreDelete Hooks

PreDelete hooks execute before an Application and its resources are deleted. They run only during Application deletion (e.g., `kubectl delete application` or `argocd app delete`), not during normal sync operations, even when pruning is enabled.
**Behavior:**

1. When an Application is deleted, Argo CD checks for PreDelete hooks defined in the Application's manifests
2. If PreDelete hooks exist, they are created and executed before any Application resources are deleted
3. Argo CD waits for all PreDelete hooks to reach a Healthy state before proceeding with deletion
4. Once all PreDelete hooks complete successfully, they are cleaned up and the Application resources are deleted

**Failure Handling:**

If a PreDelete hook fails (e.g., a Job fails or a Pod crashes), the Application deletion is blocked:

- The Application will remain in a deleting state with a `DeletionError` condition
- Application resources will not be deleted until the hook succeeds
- The user can fix the failing hook by updating its manifest in the git repository
- After fixing the hook, Argo CD will automatically retry the deletion on the next reconciliation
- Alternatively, the user can manually delete the failing hook resource to allow deletion to proceed


### PostDelete Hooks

PostDelete hooks execute after all Application resources have been deleted. They are useful for cleanup operations, notifications, or removing external resources.

**Behavior:**

1. Application resources are deleted first
2. Once all Application resources are fully removed, PostDelete hooks are created and executed
3. Argo CD waits for all PostDelete hooks to reach a Healthy state
4. Once all PostDelete hooks complete successfully, they are cleaned up and the Application is fully removed

**Failure Handling:**

If a PostDelete hook fails:

- The Application is already deleted from the cluster, but the Application CR remains with a `DeletionError` condition
- The user can fix the failing hook by updating its manifest in the git repository
- After fixing the hook, Argo CD will automatically retry on the next reconciliation
- Alternatively, the user can manually delete the failing hook resource to complete the Application deletion

## How sync waves work?

Argo CD also offers an alternative method of changing the sync order of resources. These are sync waves. They are defined by the argocd.argoproj.io/sync-wave annotation. The value is an integer that defines the ordering (ArgoCD will start deploying from the lowest number and finish with the highest number).

Hooks and resources are assigned to wave 0 by default. The wave can be negative, so you can create a wave that runs before all other resources.

When a sync operation takes place, Argo CD will:

1. Order all resources according to their wave (lowest to highest)
2. Apply the resources according to the resulting sequence

There is currently a delay between each sync wave in order to give other controllers a chance to react to the spec change that was just applied. This also prevents Argo CD from assessing resource health too quickly (against the stale object), causing hooks to fire prematurely. The current delay between each sync wave is 2 seconds and can be configured via the environment variable ARGOCD_SYNC_WAVE_DELAY.



## Combining Sync waves and hooks

While you can use sync waves on their own, for maximum flexibility you can combine them with hooks. This way you can use sync phases for coarse grained ordering and sync waves for defining the exact order of a resource within an individual phase.

![waves](how_waves_work.png)

When Argo CD starts a sync, it orders the resources in the following precedence:

1. The phase
2. The wave they are in (lower values first)
3. By kind (e.g. namespaces first and then other Kubernetes resources, followed by custom resources)
4. By name

Once the order is defined:

1. First Argo CD determines the number of the first wave to apply. This is the first number where any resource is out-of-sync or unhealthy.
2. It applies resources in that wave.
3. It repeats this process until all phases and waves are in-sync and healthy.

Because an application can have resources that are unhealthy in the first wave, it may be that the app can never get to healthy.
A resource annotated with `argocd.argoproj.io/sync-options: SkipHealthCheck=true` is considered synced as soon as it has been
applied, so later waves do not wait for it to become healthy. See [Skip Health Check During Sync](sync-options.md#skip-health-check-during-sync).

## How Do I Configure Phases?

Pre-sync and post-sync can only contain hooks. Apply the hook annotation:

```yaml
metadata:
  annotations:
    argocd.argoproj.io/hook: PreSync
```

[Read more about hooks](resource_hooks.md).

## How Do I Configure Waves?

Specify the wave using the following annotation:

```yaml
metadata:
  annotations:
    argocd.argoproj.io/sync-wave: "5"
```

Hooks and resources are assigned to wave zero by default. The wave can be negative, so you can create a wave that runs before all other resources.

## Examples

### Send message to Slack when sync completes

The following example uses the Slack API to send a Slack message when sync completes:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  generateName: app-slack-notification-
  annotations:
    argocd.argoproj.io/hook: PostSync
    argocd.argoproj.io/hook-delete-policy: HookSucceeded
spec:
  template:
    spec:
      containers:
        - name: slack-notification
          image: curlimages/curl
          command:
            - curl
            - '-X'
            - POST
            - '--data-urlencode'
            - >-
              payload={"channel": "#somechannel", "username": "hello", "text":
              "App Sync succeeded", "icon_emoji": ":ghost:"}
            - 'https://hooks.slack.com/services/...'
      restartPolicy: Never
  backoffLimit: 2
```

### Initialize or migrate a database
The following example runs a db initialization/migration command before the main sync operation (also in wave -1):
```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: db-migrate
  annotations:
    argocd.argoproj.io/hook: PreSync
    argocd.argoproj.io/hook-delete-policy: HookSucceeded
    argocd.argoproj.io/sync-wave: '-1'
spec:
  template:
    spec:
      containers:
        - name: postgresql-client
          image: 'my-postgres-data:11.5'
          imagePullPolicy: Always
          env:
            - name: PGPASSWORD
              valueFrom:
                secretKeyRef:
                  name: db-migrate-credentials
                  key: password
            - name: POSTGRES_HOST
              value: my_postgresql_db
          command:
            - psql
            - '-h=my_postgresql_db'
            - '-U postgres'
            - '-f preload.sql'
      restartPolicy: Never
  backoffLimit: 1
```

#### Things to keep in mind

Hooks that talk to something outside the cluster, like a database, come with a few drawbacks.

A PreSync hook is applied before everything in the Sync phase, and that includes any Secret, ConfigMap, or ServiceAccount that belongs to the same Application. 
So a hook that reads its password from a Secret in that same Application gets the old value or fails outright if the Secret is not there yet. 
You will usually notice this the first time you rotate the password, so you should either keep the credentials for your hooks outside the Application, 
or make the Secret a hook as well and give it a lower sync-wave so it lands first.

Hooks also run on every sync, not only when something they care about has changed. 
A self-heal, a manual sync from the UI, or a change to a completely unrelated part of the Application will all run them again, so whatever the hook does has to be safe to run twice. 
Most migration tools keep track of what they have already applied and are fine here, so make sure that your manual scripts do the same.

Keep in mind that Argo CD only looks at the hook resource to decide whether the phase worked. 
A Job that exits with 0 marks the phase as successful, and the next waves go ahead, even if the database ended up in a different state than your application expects. 
If you want Argo CD to track that state, you need a custom resource with a controller behind it and a [custom health check](../operator-manual/health.md#custom-health-checks), 
so that the next wave waits for `Healthy` instead of waiting for a process to exit.

Finally, the sync operation stays open for as long as the hook runs, and the Application's status is `Progressing` the whole time. 
If the migration task takes more time, the operation can hit its timeout while the hook is still going, and terminating the operation does not stop whatever the hook already started. 
Long or multi-step jobs are usually better handled by a controller or a workflow engine that can report progress on its own.

### Work around ArgoCD sync failure

Upgrading ingress-nginx controller (managed by helm) with ArgoCD 2.x sometimes fails to work resulting in:

| .         | .                                                                       |
|-----------|-------------------------------------------------------------------------|
| OPERATION | Sync                                                                    |
| PHASE     | Running                                                                 |
| MESSAGE   | waiting for completion of hook batch/Job/ingress-nginx-admission-create |

| .         | .                              |
|-----------|--------------------------------|
| KIND      | batch/v1/Job                   |
| NAMESPACE | ingress-nginx                  |
| NAME      | ingress-nginx-admission-create |
| STATUS    | Running                        |
| HOOK      | PreSync                        |
| MESSAGE   | Pending deletion               |

To work around this, a helm user can add:

```yaml
ingress-nginx:
  controller:
    admissionWebhooks:
      annotations:
        argocd.argoproj.io/hook: Skip
```

Which results in a successful sync.
