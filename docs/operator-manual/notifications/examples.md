Here you can find some examples of what you can do with the notifications service in Argo CD.

## Getting notified when a sync occurs and understanding how your resources changed

With Argo CD you can build a notification system that tells you when a sync occurred and what it changed. 
To get notified via webhook when a sync occurs you can add the following trigger:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  service.webhook.on-deployed-webhook: |
    url: <your-webhook-url>
    headers:
    - name: "Content-Type"
      value: "application/json"

  template.on-deployed-template: |
    webhook:
      on-deployed-webhook:
        method: POST
        body: |
              {{toJson .app.status.operationState.syncResult}}


  trigger.on-deployed-trigger: |
    - when: app.status?.operationState?.phase in ['Succeeded'] and app.status?.health?.status == 'Healthy'
      oncePer: app.status.operationState?.syncResult?.revisions ?? app.status.operationState?.syncResult?.revision
      send: [on-deployed-template]
```

This, as explained in the [triggers section](triggers.md#avoid-sending-same-notification-too-often), will generate a notification when the app is synced and healthy. We then need to create a subscription for the webhook integration:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  annotations:
    notifications.argoproj.io/subscribe.on-deployed-trigger.on-deployed-webhook: ""
```

You can test that this works and see how the response looks by adding any webhook site and syncing our application. Here you can see that we receive a list of resources, with a message and some properties of them. For example:

```json
{
  "resources": [
    {
      "group": "apps",
      "hookPhase": "Running",
      # The images array follows the same order as in the resource yaml
      "images": [
        "nginx:1.27.1"
      ],
      "kind": "Deployment",
      "message": "deployment.apps/test configured",
      "name": "test",
      "namespace": "argocd",
      "status": "Synced",
      "syncPhase": "Sync",
      "version": "v1"
    },
    {
      "group": "autoscaling",
      "hookPhase": "Running",
      "kind": "HorizontalPodAutoscaler",
      "message": "horizontalpodautoscaler.autoscaling/test-hpa unchanged",
      "name": "test-hpa",
      "namespace": "argocd",
      "status": "Synced",
      "syncPhase": "Sync",
      "version": "v2"
    }
  ],
  "revision": "f3937462080c6946ff5ec4b5fa393e7c22388e4c",
  ...
}
```

We can leverage this information to know:

1. What resources have changed (not valid for Server Side Apply)
2. How they changed

To understand what resources changed we can check the message associated with each resource. Those that say that are unchanged were not affected during the sync operation. With the list of changed resources, we can understand how they changed by looking into the images array.

With this information you can, for example:

1. Monitor the version of your image being deployed
2. Rollback deployments with images that are known to be faulty within your organisation
3. Detect unexpected image changes: by monitoring the images array in the webhook payload, you can verify that only expected container images are being deployed

This helps you build a notification system that allows you to understand the status of your deployments in a more advanced manner.

## Send the list of images to Slack

Here we can use a similar setup as the one above, but change the receiver to be Slack:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  service.slack: |
    token: <your-slack-bot-token>

  template.on-deployed-template: |
    message: |
      *Deployment Notification*
      *Application:* `{{.app.metadata.name}}`
      *Namespace:* `{{.app.spec.destination.namespace}}`
      *Revision:* `{{.app.status.operationState.syncResult.revision | default (join ", " .app.status.operationState.syncResult.revisions)}}`
      *Deployed Images:*
      {{- range $resource := .app.status.operationState.syncResult.resources }}
      {{- range $image := $resource.images }}
      - "{{$image}}"
      {{- end }}
      {{- end }}
  trigger.on-deployed-trigger: |
    - when: app.status?.operationState?.phase in ['Succeeded'] and app.status?.health?.status == 'Healthy'
      oncePer: app.status.operationState?.syncResult?.revisions ?? app.status.operationState?.syncResult?.revision
      send: [on-deployed-template]
```

Now, with the setup above, a sync will send the list of images to your Slack application. For more information about integration with Slack, see the [Slack integration guide](services/slack.md).

### Deduplicating images

Although the field in `syncResult.resources` contains only resources declared by the user in the GitOps repository you might end up with duplicated images depending on your setup. To avoid having duplicated images, you need to create an external webhook receiver that deduplicates the images, and then send the message to Slack. 


## Sending a deployment record to an audit service

An audit or change management service needs to know what changed, who changed it, and when. The following configuration sends a JSON record to a webhook after each successful and healthy sync.

The template combines several variables:

- `.app.status.operationState.syncResult.revision` is the revision that the sync applied.
- `repo.GetCommitMetadata` returns the author and the message of that commit.
- `.app.status.summary.images` lists the container images of the application.
- The `toJson` function escapes quotes, so the body stays valid JSON. If the Application has no destination namespace, `namespace` is `null`.

The condition skips dry-run syncs, because a dry run does not change the cluster. The `oncePer` field uses the start time of the operation. As a result, each sync operation creates one record. The time has a precision of one second, so two operations that start in the same second create only one record. A rollback to an earlier revision also creates a record.

This example requires an Application with one Git source. For a multi-source Application, `syncResult.revision` is empty. For a Helm chart source, the revision is a chart version and not a commit. In both cases, `repo.GetCommitMetadata` fails and the controller does not send the record.

Store the token for the audit API in `argocd-notifications-secret` with the key `deploy-audit-token`.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  service.webhook.deploy-audit: |
    url: https://audit.example.com/api/deployments
    headers:
    - name: Content-Type
      value: application/json
    - name: Authorization
      value: Bearer $deploy-audit-token

  trigger.on-deployed-audit: |
    - description: Sync succeeded and the application is Healthy
      when: >-
        app.status?.operationState?.phase == 'Succeeded'
        and app.status?.operationState?.operation?.sync?.dryRun != true
        and app.status?.health?.status == 'Healthy'
      oncePer: app.status?.operationState?.startedAt
      send: [deploy-audit]

  template.deploy-audit: |
    webhook:
      deploy-audit:
        method: POST
        body: |
          {
            "application": "{{.app.metadata.name}}",
            "project": "{{.app.spec.project | default "default"}}",
            "cluster": {{.app.spec.destination.name | default .app.spec.destination.server | toJson}},
            "namespace": {{.app.spec.destination.namespace | toJson}},
            "revision": "{{.app.status.operationState.syncResult.revision}}",
            {{- $commit := call .repo.GetCommitMetadata .app.status.operationState.syncResult.revision}}
            "commitAuthor": {{$commit.Author | toJson}},
            "commitMessage": {{$commit.Message | toJson}},
            "images": {{.app.status.summary.images | toJson}},
            "finishedAt": "{{.app.status.operationState.finishedAt}}"
          }
```

Subscribe the Application to the trigger and the webhook:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  annotations:
    notifications.argoproj.io/subscribe.on-deployed-audit.deploy-audit: ""
```

The audit service receives a body like this:

```json
{
  "application": "web",
  "project": "default",
  "cluster": "https://kubernetes.default.svc",
  "namespace": "web",
  "revision": "def456",
  "commitAuthor": "Jane Doe \u003cjane@acme.io\u003e",
  "commitMessage": "bump \"web\" to 2.0.0",
  "images": ["acme/web:2.0.0","nginx:1.27"],
  "finishedAt": "2020-01-01T00:01:00Z"
}
```

> [!NOTE]
> The `repo.GetCommitMetadata` function reads the commit through the repo server. If the call fails, the controller does not send the record. Because the trigger has a `oncePer` field, the controller does not try again. See [How Triggers Are Evaluated](triggers.md#how-triggers-are-evaluated).
