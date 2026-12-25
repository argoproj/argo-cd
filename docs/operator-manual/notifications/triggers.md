The trigger defines the condition when the notification should be sent. The definition includes name, condition
and notification templates reference. The condition is a predicate expression that returns true if the notification
should be sent. The trigger condition evaluation is powered by [antonmedv/expr](https://github.com/antonmedv/expr).
The condition language syntax is described at [language-definition.md](https://github.com/antonmedv/expr/blob/master/docs/language-definition.md).

The trigger is configured in the `argocd-notifications-cm` ConfigMap. For example the following trigger sends a notification
when application sync status changes to `Unknown` using the `app-sync-status` template:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  trigger.on-sync-status-unknown: |
    - when: app.status.sync.status == 'Unknown'     # trigger condition
      send: [app-sync-status, github-commit-status] # template names
```

Each condition might use several templates. Typically, each template is responsible for generating a service-specific notification part.
In the example above, the `app-sync-status` template "knows" how to create email and Slack notification, and `github-commit-status` knows how to
generate the payload for GitHub webhook.

## Conditions Bundles

Triggers are typically managed by administrators and encapsulate information about when and which notification should be sent.
The end users just need to subscribe to the trigger and specify the notification destination. In order to improve user experience
triggers might include multiple conditions with a different set of templates for each condition. For example, the following trigger
covers all stages of sync status operation and uses a different template for different cases:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  trigger.sync-operation-change: |
    - when: app.status?.operationState?.phase in ['Succeeded']
      send: [github-commit-status]
    - when: app.status?.operationState?.phase in ['Running']
      send: [github-commit-status]
    - when: app.status?.operationState?.phase in ['Error', 'Failed']
      send: [app-sync-failed, github-commit-status]
```


## Accessing Optional Manifest Sections and Fields

Many fields of an Application are optional. For example, `status.operationState` is not set until the first sync starts.

If a condition reads a field below a field that is not set, the evaluation fails. The condition counts as `false`, and the controller writes `failed to execute when condition` to its log at error level. For example, `app.status.operationState.phase` fails for an Application that never synced.

To prevent this, use the `?.` (optional chaining) operator on every optional level of the path. In the next example, both `operationState` and `phase` are read with `?.`:

```yaml
when: app.status?.operationState?.phase in ['Error', 'Failed']
```

If `operationState` is not set, the expression returns `nil` and the condition is `false`, without an error. If you write `app.status?.operationState.phase`, the operator only protects `status`. The condition still fails when `operationState` is missing.

## How Triggers Are Evaluated

The notifications controller evaluates the conditions of a trigger in these cases:

- An Application changes.
- The controller resyncs its Application cache, which happens every 60 seconds.

For this reason, a time-based condition such as `time.Now().Sub(...) >= 5` is checked at least once per minute, even if the Application does not change.

If a sync operation finished but Argo CD did not yet reconcile the Application afterward, the controller skips the Application. This rule prevents a notification that reports the old sync status. The controller evaluates the Application again after the next reconciliation.

The controller evaluates a trigger only for destinations that subscribed to it. See [Subscriptions](subscriptions.md).

The controller stores the delivery state in the `notified.notifications.argoproj.io` annotation of the Application. The state has one entry for each trigger condition and destination. If the annotation has more than 100 entries, the controller removes the oldest ones.

If a condition has no `oncePer` field, the controller removes the entry when the condition becomes `false`. For this reason, the next time the condition is `true`, the controller sends a new notification.

If a condition has a `oncePer` field, the controller keeps the entry. The entry key includes the value of the `oncePer` expression. The controller sends a new notification only when this value changes.

If sending fails and the condition has no `oncePer` field, the controller removes the entry. The same applies if the `oncePer` expression returns an empty string. It tries again at the next evaluation. The only exception is the GitHub error for too many commit statuses.

If sending fails and the `oncePer` expression returns a value that is not empty, the controller keeps the entry. It does not try again for the same `oncePer` value, even after you fix the cause of the failure.

To send such a notification again, remove the annotation from the Application. The controller then sends a notification for each subscribed condition that is `true` at that time:

```bash
kubectl annotate application <application-name> -n <application-namespace> notified.notifications.argoproj.io-
```

A trigger has these fields:

| Field | Description |
|-------|-------------|
| `when` | Condition. The notification is sent if it returns `true`. |
| `send` | List of template names to render and send. |
| `oncePer` | Optional expression. The controller sends one notification for each value of this expression. |
| `description` | Optional text that describes the condition. It does not change the behavior. |

A trigger is always a list of conditions. Start each condition with `-`, even if the trigger has only one condition. If you write a single object, the controller cannot load the configuration.

## Avoid Sending Same Notification Too Often

In some cases, the trigger condition might be "flapping". The example below illustrates the problem.
The trigger is supposed to generate a notification once when Argo CD application is successfully synchronized and healthy.
However, the application health status might intermittently switch to `Progressing` and then back to `Healthy` so the trigger might unnecessarily generate
multiple notifications. The `oncePer` field configures triggers to generate the notification only when the corresponding application field changes.
The `on-deployed` trigger from the example below sends the notification once for each revision that a sync deploys. The `oncePer` expression reads `status.operationState.syncResult`, which holds the result of the last sync. For a multi-source Application, `syncResult.revision` is empty, so the expression reads the list in `syncResult.revisions` first.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  # Optional 'oncePer' property ensures that notification is sent only once per specified field value
  # E.g. following is triggered once per sync revision
  trigger.on-deployed: |
    - when: app.status?.operationState?.phase in ['Succeeded'] and app.status?.health?.status == 'Healthy'
      oncePer: app.status.operationState?.syncResult?.revisions ?? app.status.operationState?.syncResult?.revision
      send: [app-sync-succeeded]
```

**Mono Repo Usage**

Do not use `app.status.sync.revision` in `oncePer` for this trigger. That field holds the revision that Argo CD compared, and it changes when Argo CD detects a new commit. At that time, the last sync is still `Succeeded` and the Application can be `Healthy`. The trigger then sends a notification about the old deployment with the new key. When the sync of the new commit ends, the controller suppresses its notification, because the key already exists.

In a mono repo, a commit for one Application also changes `status.sync.revision` of the other Applications that track the same branch. The `syncResult` key changes only when a sync of that Application ends.

### oncePer

The `oncePer` field is supported like as follows.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  annotations:
    example.com/version: v0.1
```

```yaml
oncePer: app.metadata.annotations["example.com/version"]
```

## Default Triggers

You can use `defaultTriggers` field instead of specifying individual triggers to the annotations.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  # Holds list of triggers that are used by default if trigger is not specified explicitly in the subscription
  defaultTriggers: |
    - on-sync-status-unknown

  defaultTriggers.mattermost: |
    - on-sync-running
    - on-sync-succeeded
```

Specify the annotations as follows to use `defaultTriggers`. In this example, `slack` sends when `on-sync-status-unknown`, and `mattermost` sends when `on-sync-running` and `on-sync-succeeded`.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  annotations:
    notifications.argoproj.io/subscribe.slack: my-channel
    notifications.argoproj.io/subscribe.mattermost: my-mattermost-channel
```

## Functions

Triggers have access to the set of built-in functions.

The `time` functions let a condition wait before it sends a notification. The controller checks conditions at least every 60 seconds, so the delay is accurate to about one minute.

The following trigger sends a notification if an Application stays `Degraded` for 5 minutes. A short `Degraded` state during a rollout does not send a notification. The `oncePer` field uses the time of the health change, so each new `Degraded` period sends one notification.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  context: |
    argocdUrl: https://argocd.example.com

  trigger.on-degraded-5m: |
    - description: Application has been Degraded for at least 5 minutes
      when: >-
        app.status?.health?.status == 'Degraded'
        and app.status.health?.lastTransitionTime != nil
        and time.Now().Sub(time.Parse(app.status.health.lastTransitionTime)).Minutes() >= 5
      oncePer: app.status.health.lastTransitionTime
      send: [app-degraded]

  template.app-degraded: |
    message: |
      :rotating_light: *{{.app.metadata.name}}* has been Degraded since {{.app.status.health.lastTransitionTime}}.
      Health message: {{.app.status.health.message | default "none"}}
      Namespace: `{{.app.spec.destination.namespace}}`
      Details: {{.context.argocdUrl}}/applications/{{.app.metadata.namespace}}/{{.app.metadata.name}}
```

If an Application is already `Degraded` and has no `status.health.lastTransitionTime`, this condition stays `false`. The application controller sets this field only when the health status changes. After the next change, the condition works.

The following trigger sends a notification if a sync runs for more than 10 minutes. For example, a `PreSync` hook job that never ends keeps the operation in the `Running` phase. The `oncePer` field uses `startedAt`, so each sync operation sends one notification.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  context: |
    argocdUrl: https://argocd.example.com

  trigger.on-sync-stuck: |
    - description: Sync has been running for more than 10 minutes
      when: >-
        app.status?.operationState?.phase == 'Running'
        and time.Now().Sub(time.Parse(app.status.operationState.startedAt)).Minutes() > 10
      oncePer: app.status.operationState.startedAt
      send: [app-sync-stuck]

  template.app-sync-stuck: |
    message: |
      :hourglass: Sync of *{{.app.metadata.name}}* started at {{.app.status.operationState.startedAt}} and is still running.
      Last message: {{.app.status.operationState.message}}
      Check hooks and slow resources: {{.context.argocdUrl}}/applications/{{.app.metadata.namespace}}/{{.app.metadata.name}}
```

{!docs/operator-manual/notifications/functions.md!}
