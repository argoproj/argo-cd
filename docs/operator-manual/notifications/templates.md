The notification template is used to generate the notification content and is configured in the `argocd-notifications-cm` ConfigMap. The template is leveraging
the [html/template](https://golang.org/pkg/html/template/) golang package and allows customization of the notification message.
Templates are meant to be reusable and can be referenced by multiple triggers.

The following template is used to notify the user about application sync status.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  template.my-custom-template-slack-template: |
    message: |
      Application {{.app.metadata.name}} sync is {{.app.status.sync.status}}.
      Application details: {{.context.argocdUrl}}/applications/{{.app.metadata.name}}.
```

Each template has access to the following variables:

- `app` holds the Application resource. See [The `app` variable](#the-app-variable) for the fields you can use.
- `appProject` holds the AppProject that the Application belongs to. It gives access to project-level details like roles, policies, source repositories, and destinations. If Argo CD cannot read the project, the variable is an empty map.
- `context` is a map of strings that you define in the `argocd-notifications-cm` ConfigMap. See [Defining user-defined `context`](#defining-user-defined-context). Argo CD also adds the key `notificationType`, which holds the service type of the destination.
- `secrets` provides access to the data in `argocd-notifications-secret`. If you enable self-service notifications, this variable is not available.
- `serviceType` holds the notification service type name, such as `slack` or `email`. Use it to render service-specific fields.
- `recipient` holds the recipient name.
- `repo`, `time`, and `strings` hold helper functions. See [Functions](#functions).

## The `app` variable

The `app` variable is the Application resource as it is stored in the cluster. The field names are the same as in the Application YAML, so you can read any field with dot notation. For the complete schema, including `status`, see the [Application CRD](https://github.com/argoproj/argo-cd/blob/master/manifests/crds/application-crd.yaml). For an annotated example of the spec, see [application.yaml](../application.yaml).

The notifications controller reads the Application from the cluster. For this reason, the template sees the live `status` that Argo CD wrote, not the manifest in Git.

The tables below list the fields that notifications use most.

**Metadata**

| Expression | Description |
|------------|-------------|
| `.app.metadata.name` | Application name |
| `.app.metadata.namespace` | Application namespace |
| `.app.metadata.labels` | Application labels, as a map |
| `.app.metadata.annotations` | Application annotations, as a map |

**Spec (desired state)**

| Expression | Description |
|------------|-------------|
| `.app.spec.project` | Name of the AppProject. If it is empty, the Application belongs to the `default` project. |
| `.app.spec.source.repoURL` | Git or Helm repository URL. Not set for multi-source applications. |
| `.app.spec.source.path` | Path in the repository |
| `.app.spec.source.targetRevision` | Branch, tag, or commit to track |
| `.app.spec.source.chart` | Helm chart name, for Helm repository sources |
| `.app.spec.sources` | List of sources, for multi-source applications |
| `.app.spec.destination.server` | Destination cluster URL. Not set if the destination uses `name`. |
| `.app.spec.destination.name` | Destination cluster name. Not set if the destination uses `server`. |
| `.app.spec.destination.namespace` | Destination namespace |
| `.app.spec.syncPolicy.automated` | Automated sync settings. If `enabled` is `false`, automated sync is off. |

**Status (observed state)**

| Expression | Description |
|------------|-------------|
| `.app.status.sync.status` | `Synced`, `OutOfSync`, or `Unknown` |
| `.app.status.sync.revision` | Revision that Argo CD compared the live state to |
| `.app.status.health.status` | `Healthy`, `Progressing`, `Degraded`, `Suspended`, `Missing`, or `Unknown` |
| `.app.status.health.message` | Message from the health check |
| `.app.status.health.lastTransitionTime` | Time when the health status last changed |
| `.app.status.reconciledAt` | Time of the last comparison |
| `.app.status.summary.images` | List of container images that the application uses |
| `.app.status.summary.externalURLs` | List of external URLs, for example from Ingress resources |
| `.app.status.conditions` | List of conditions. Each has `type`, `message`, and `lastTransitionTime`. |
| `.app.status.history` | List of past syncs. Each has `id`, `revision`, `deployedAt`, and `initiatedBy`. |

**Sync operation (`status.operationState`)**

The `operationState` field is not set until the first sync starts.

| Expression | Description |
|------------|-------------|
| `.app.status.operationState.phase` | `Running`, `Terminating`, `Succeeded`, `Failed`, or `Error` |
| `.app.status.operationState.message` | Result message of the operation |
| `.app.status.operationState.startedAt` | Time when the operation started |
| `.app.status.operationState.finishedAt` | Time when the operation or the last attempt ended. If Argo CD will retry a failed attempt, the phase is `Running` and this field is set. |
| `.app.status.operationState.retryCount` | Number of retries |
| `.app.status.operationState.operation.initiatedBy.username` | User who started the sync |
| `.app.status.operationState.operation.initiatedBy.automated` | `true` if automated sync started the operation |
| `.app.status.operationState.syncResult.revision` | Revision that the operation synced |
| `.app.status.operationState.syncResult.resources` | List of results per resource |

Each item in `syncResult.resources` has the fields `group`, `version`, `kind`, `namespace`, `name`, `status`, `message`, `hookType`, `hookPhase`, `syncPhase`, and `images`. The `status` field is `Synced`, `SyncFailed`, `Pruned`, or `PruneSkipped`. For a hook, `status` is the result of the apply, and `hookPhase` is the result of the hook. For example, a hook Job that fails has the status `Synced` and the hook phase `Failed`. If Argo CD cannot get the state of a hook, the hook phase is `Error`.

The following configuration uses these fields to report a failed sync. The message gives the reason, each resource or hook that failed, and the user who started the sync. The `argocdUrl` key comes from `context`.

The trigger reports the final failure of a sync. If the sync has retries left, Argo CD keeps the phase `Running` after a failed attempt. The trigger does not send a message for that attempt. The trigger uses `finishedAt` in `oncePer`, so each final failure sends one message. The time has a precision of one second, so two failures that end in the same second send only one message.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  context: |
    argocdUrl: https://argocd.example.com

  trigger.on-sync-failed-detail: |
    - description: Sync operation failed or errored
      when: app.status?.operationState?.phase in ['Error', 'Failed']
      oncePer: app.status?.operationState?.finishedAt
      send: [app-sync-failed-detail]

  template.app-sync-failed-detail: |
    message: |
      :x: Sync of *{{.app.metadata.name}}* (project `{{.app.spec.project | default "default"}}`) failed on `{{.app.spec.destination.name | default .app.spec.destination.server}}`.
      Reason: {{.app.status.operationState.message}}
      {{- with .app.status.operationState.syncResult}}
      {{- range .resources}}
      {{- if or (eq .status "SyncFailed") (eq .hookPhase "Failed") (eq .hookPhase "Error")}}
      • {{.kind}}/{{.name}}: {{.message}}
      {{- end}}
      {{- end}}
      {{- end}}
      {{- with .app.status.operationState.operation.initiatedBy}}
      Started by: {{if .automated}}auto-sync{{else}}{{.username}}{{end}}
      {{- end}}
      Details: {{.context.argocdUrl}}/applications/{{.app.metadata.namespace}}/{{.app.metadata.name}}
```

For an Application where an admission webhook rejected a Deployment, the message is:

```text
:x: Sync of *payments* (project `payments`) failed on `prod-eu`.
Reason: one or more objects failed to apply
• Deployment/payments: admission webhook denied the request
Started by: jdoe
Details: https://argocd.example.com/applications/argocd/payments
```

### Missing fields

If a field is not set, the template renders `<no value>`. To show a fallback, use the Sprig `default` function. To skip a block, use `with`:

```yaml
template.app-health: |
  message: |
    Health message: {{.app.status.health.message | default "none"}}
    {{- with .app.status.operationState.operation.initiatedBy}}
    Started by: {{.username}}
    {{- end}}
```

The `index` function is an exception. If the map is not set, `index` fails and the notification is not sent. To read a map key that can be missing, use the Sprig `dig` function. See [Using AppProject information in templates](#using-appproject-information-in-templates) for an example.

A trigger condition is different. In a condition, reading a field below a field that is not set is an error, unless you use the `?.` operator. See [Accessing Optional Manifest Sections and Fields](triggers.md#accessing-optional-manifest-sections-and-fields).

> [!NOTE]
> Since Argo CD 3.0, the health of each resource is not stored in the Application by default, so
> `.app.status.resources[].health` is empty in templates and renders as `<no value>`. The health of the Application itself,
> `.app.status.health`, is still available. To use resource health in templates, individual resource health persistence must be enabled
> on the application controller. See [Health status in the Application CR](../upgrading/2.14-3.0.md#health-status-in-the-application-cr).

## Defining user-defined `context`

It is possible to define some shared context between all notification templates by setting a top-level
YAML document of key-value pairs, which can then be used within templates, like so:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  context: |
    region: east
    environmentName: staging

  template.a-slack-template-with-context: |
    message: "Something happened in {{ .context.environmentName }} in the {{ .context.region }} data center!"
```

## Using AppProject information in templates

Templates can access the AppProject associated with an Application using the `appProject` variable. This is useful for including project-level information such as RBAC policies, source repositories, and destination clusters in notifications.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  template.app-project-info: |
    message: |
      Application {{.app.metadata.name}} belongs to project {{.appProject.metadata.name}}.
      Project description: {{.appProject.spec.description}}
      Allowed source repositories: {{range .appProject.spec.sourceRepos}}{{.}} {{end}}
  
  template.app-rbac-policies: |
    message: |
      Application: {{.app.metadata.name}}
      Project: {{.appProject.metadata.name}}
      RBAC Roles:
      {{range .appProject.spec.roles}}
      - Role: {{.name}}
        Policies: {{range .policies}}{{.}} {{end}}
      {{end}}
```

Project annotations can hold data that applies to all Applications in the project. In the following example, the AppProject names the team that owns it:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: payments
  annotations:
    example.com/owner: team-payments
```

The template reads the annotation with the Sprig `dig` function. If the project has no such annotation, or if Argo CD cannot read the project, `dig` returns `unassigned`. If you change the annotation, all later messages for the project show the new owner.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  template.app-sync-failed-owner: |
    message: |
      Sync of {{.app.metadata.name}} failed. Owner: {{dig "metadata" "annotations" "example.com/owner" "unassigned" .appProject}}.
```

## Defining and using secrets within notification templates

Some notification service use cases will require the use of secrets within templates. This can be achieved with the use of
the `secrets` data variable available within the templates.

Given that we have the following `argocd-notifications-secret`:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: argocd-notifications-secret
stringData:
  sampleWebhookToken: secret-token
type: Opaque
```

We can use the defined `sampleWebhookToken` in a template as such:

The values in `secrets` are bytes. To render a value as text, use the `toString` function.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  template.trigger-webhook: |
      webhook:
        sample-webhook:
          method: POST
          path: 'webhook/endpoint/with/auth'
          body: 'token={{ .secrets.sampleWebhookToken | toString | urlquery }}&variables[APP_SOURCE_PATH]={{ .app.spec.source.path | urlquery }}'
```

## Notification Service Specific Fields

The `message` field of the template definition allows creating a basic notification for any notification service. You can leverage notification service-specific
fields to create complex notifications. For example, using service-specific fields you can add blocks and attachments for Slack, subject for Email or URL path, and body for Webhook.
See corresponding service [documentation](services/overview.md) for more information.

## Change the timezone

To change the timezone used when formatting time values in notifications, see
[Configuring the local timezone](functions.md#configuring-the-local-timezone).

## Functions

Templates have access to the set of built-in functions such as the functions of the [Sprig](https://masterminds.github.io/sprig/) package

The `env` and `expandenv` Sprig functions are not available.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-notifications-cm
data:
  template.my-custom-template-slack-template: |
    message: "Author: {{(call .repo.GetCommitMetadata .app.status.sync.revision).Author}}"
```

{!docs/operator-manual/notifications/functions.md!}
