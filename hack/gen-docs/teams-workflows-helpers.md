### Adaptive Card Template Helpers

Argo CD provides Teams-specific template helpers for building Adaptive Cards.

<hr>

**`teams.StatusCard(argocdURL string) string`**

Returns a complete Adaptive Card 1.4 JSON payload for the current Application.

The card contains a state-aware header, Application summary, and an Argo CD Application link when `argocdURL` is provided.

```text
{{ call .teams.StatusCard .context.argocdUrl }}
```

<hr>

**`teams.HeaderPanel() string`**

Returns the Adaptive Card `TextBlock` used by `StatusCard` for the state-aware header.

The header reflects common Application states such as sync failure, degraded health, progressing, successful deployment, out-of-sync, and unknown sync status.

The last failed sync takes precedence over current health and sync status. A failed operation remains recorded until the next operation replaces it.

<hr>

**`teams.SummaryPanel() string`**

Returns an Adaptive Card `FactSet` containing the Application name, destination namespace, sync status, health status, and revision information when available.

For running and failed operations, the card prefers the revision being synced over the revision from the last Application refresh.

<hr>

**`teams.ApplicationLink(argocdURL string) string`**

Returns an Adaptive Card `Action.OpenUrl` linking to the current Application in Argo CD.

If `argocdURL` is empty or not configured, the card still renders without an Application link.

The smaller helpers can be combined with custom Adaptive Card elements:

```text
{
  "type": "AdaptiveCard",
  "version": "1.4",
  "body": [
    {{ call .teams.HeaderPanel }},
    {{ call .teams.SummaryPanel }}
  ],
  "actions": [
    {{ call .teams.ApplicationLink .context.argocdUrl }}
  ]
}
```

#### Example

> [!NOTE]
> The Teams Workflows notification service must be configured before using this example. `context.argocdUrl` is optional. If your Power Automate flow posts the webhook body directly as an Adaptive Card, configure `rawCardPayload: true` in the `service.teams-workflows` settings.

The same template can be reused for different sync events. The example below covers running, succeeded, and failed sync operations. Remove any conditions you do not want to receive notifications for. The subscription value must match a key in `recipientUrls`. The subscription example below uses `ArgoCD` as a placeholder key:

```yaml
template.app-status-card: |
  teams-workflows:
    adaptiveCard: |
      {{ call .teams.StatusCard .context.argocdUrl }}

trigger.on-status-card: |
  - description: Application sync is running
    send:
      - app-status-card
    when: >
      app.status.operationState != nil
      and app.status.operationState.phase == 'Running'
      and app.status.operationState.startedAt != nil
    oncePer: app.status.operationState.startedAt

  - description: Application synced and healthy
    send:
      - app-status-card
    when: >
      app.status.operationState != nil
      and app.status.operationState.syncResult != nil
      and app.status.operationState.phase == 'Succeeded'
      and app.status.sync.status == 'Synced'
      and app.status.health.status == 'Healthy'
    oncePer: app.status.operationState?.syncResult?.revisions ?? app.status.operationState?.syncResult?.revision

  - description: Application sync failed
    send:
      - app-status-card
    when: >
      app.status.operationState != nil
      and app.status.operationState.phase in ['Error', 'Failed']
      and app.status.operationState.startedAt != nil
    oncePer: app.status.operationState.startedAt
```

An Application can subscribe to the trigger defined above using the standard notification subscription annotation:

```yaml
metadata:
  annotations:
    notifications.argoproj.io/subscribe.on-status-card.teams-workflows: ArgoCD
```
