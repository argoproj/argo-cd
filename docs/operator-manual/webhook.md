# Webhook Configuration

## Overview

Argo CD polls Git/OCI/Helm repositories every three minutes to detect changes to the manifests. To eliminate
this delay from polling, the API server can be configured to receive webhook events.

### Git Webhooks

Argo CD supports Git webhook notifications from GitHub, GitLab, Bitbucket, Bitbucket Server, Azure DevOps and Gogs. The following explains how to configure a Git webhook for GitHub, but the same process should be applicable to other providers.

### OCI Registry Webhooks

Argo CD also supports webhooks from OCI-compliant container registries to trigger application refreshes when new OCI artifacts are pushed. See [Webhook Configuration for OCI-Compliant Registries](#3-webhook-configuration-for-oci-compliant-registries) for details.

Application Sets use a separate webhook configuration for generating applications. See [Webhook support for the Git Generator](applicationset/Generators-Git.md#webhook-configuration), and [webhook support for the OCI Generator](applicationset/Generators-OCI.md#webhook-configuration).

> [!NOTE]
> The webhook handler does not differentiate between branch events and tag events where the branch and tag names are
> the same. A hook event for a push to branch `x` will trigger a refresh for an app pointing at the same repo with
> `targetRevision: refs/tags/x`.

## 1. Create The WebHook In The Git Provider

In your Git provider, navigate to the settings page where webhooks can be configured. The payload
URL configured in the Git provider should use the `/api/webhook` endpoint of your Argo CD instance
(e.g. `https://argocd.example.com/api/webhook`). Input an arbitrary value in the secret. This value
will be used when configuring the webhook in the next step. BitBucket Cloud has no secret field:
use the UUID it assigns to the webhook instead, see
[Special handling for BitBucket Cloud](#special-handling-for-bitbucket-cloud).

To prevent DDoS attacks with unauthenticated webhook events (the `/api/webhook` endpoint currently lacks rate limiting protection), it is recommended to limit the payload size. You can achieve this by configuring the `argocd-cm` ConfigMap with the `webhook.maxPayloadSizeMB` attribute. The default value is 50MB. The same setting also limits the payload size of the [ApplicationSet webhook](applicationset/Generators-Git.md#webhook-configuration).

### Github

![Add Webhook](../assets/webhook-config.png "Add Webhook")

> [!NOTE]
> When creating the webhook in GitHub, the "Content type" needs to be set to "application/json". The default value "application/x-www-form-urlencoded" is not supported by the library used to handle the hooks

### Azure DevOps

![Add Webhook](../assets/azure-devops-webhook-config.png "Add Webhook")

Azure DevOps secures the webhook using basic authentication. Specify the username and password in the webhook configuration and configure the same username/password in `argocd-secret` Kubernetes secret in
`webhook.azuredevops.username` and `webhook.azuredevops.password` keys.

## 2. Configure Argo CD With The WebHook Secret

Argo CD only accepts webhook events from a provider that has a webhook secret configured. Events
for a provider with no secret are rejected with `400 Bad Request`, so an event must pass the
provider's verification to trigger a refresh. BitBucket Cloud events are only checked against the
webhook UUID, not a signature, so treat that UUID as a secret.

> [!NOTE]
> To accept unauthenticated events from providers that have no secret configured, set the
> `ARGOCD_WEBHOOK_ALLOW_UNAUTHENTICATED=true` environment variable on `argocd-server`, and on
> `argocd-applicationset-controller` for the
> [ApplicationSet webhook](applicationset/Generators-Git.md#webhook-configuration). A provider that
> has a secret configured still verifies its events. This does not apply to the Harbor, Docker Hub and ACR
> webhooks, which always require a secret, or to a GitLab webhook that sends a secret token, which is
> rejected unless the same token is configured. If Argo CD is publicly accessible, anyone can then send
> forged events, so this is not recommended.

In the `argocd-secret` Kubernetes secret, configure one of the following keys with the Git
provider's webhook secret configured in step 1.

| Provider        | K8s Secret Key                   |
|-----------------|----------------------------------|
| GitHub          | `webhook.github.secret`          |
| GitLab          | `webhook.gitlab.secret`          |
| BitBucket       | `webhook.bitbucket.uuid`         |
| BitBucketServer | `webhook.bitbucketserver.secret` |
| Gogs            | `webhook.gogs.secret`            |
| Azure DevOps    | `webhook.azuredevops.username`   |
|                 | `webhook.azuredevops.password`   |
| Harbor          | `webhook.harbor.secret`          |
| ACR             | `webhook.acr.secret`             |

Edit the Argo CD Kubernetes secret:

```bash
kubectl edit secret argocd-secret -n argocd
```

TIP: for ease of entering secrets, Kubernetes supports inputting secrets in the `stringData` field,
which saves you the trouble of base64 encoding the values and copying it to the `data` field.
Simply copy the shared webhook secret created in step 1, to the corresponding
GitHub/GitLab/BitBucket key under the `stringData` field:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: argocd-secret
  namespace: argocd
type: Opaque
data:
...

stringData:
  # github webhook secret
  webhook.github.secret: shhhh! it's a GitHub secret

  # gitlab webhook secret
  webhook.gitlab.secret: shhhh! it's a GitLab secret

  # bitbucket webhook secret
  webhook.bitbucket.uuid: your-bitbucket-uuid

  # bitbucket server webhook secret
  webhook.bitbucketserver.secret: shhhh! it's a Bitbucket server secret

  # gogs server webhook secret
  webhook.gogs.secret: shhhh! it's a gogs server secret

  # azuredevops username and password
  webhook.azuredevops.username: admin
  webhook.azuredevops.password: secret-password
```

After saving, the changes should take effect automatically.

### Alternative

If you want to store webhook data in **another** Kubernetes `Secret`, instead of `argocd-secret`. ArgoCD knows to check the keys under `data` in your Kubernetes `Secret` starts with `$`, then your Kubernetes `Secret` name and `:` (colon).

Syntax: `$<k8s_secret_name>:<a_key_in_that_k8s_secret>`

> [!NOTE]
> Secret must have label `app.kubernetes.io/part-of: argocd`

For more information refer to the corresponding section in the [User Management Documentation](user-management/index.md#alternative).

### Special handling for BitBucket Cloud
BitBucket does not include the list of changed files in the webhook request body.
This prevents the [Manifest Paths Annotation](high_availability.md#manifest-paths-annotation) feature from working with repositories hosted on BitBucket Cloud.
BitBucket provides the `diffstat` API to determine the list of changed files between two commits.
To address the missing changed files list in the webhook, the Argo CD webhook handler makes an API callback to the originating server.
To prevent Server-side request forgery (SSRF) attacks, Argo CD server supports the callback mechanism only for encrypted webhook requests.
The incoming webhook must include `X-Hook-UUID` request header. The corresponding UUID must be provided as `webhook.bitbucket.uuid` in `argocd-secret` for verification.
The callback mechanism supports both public and private repositories on BitBucket Cloud.
For public repositories, the Argo CD webhook handler uses a no-auth client for the API callback.
For private repositories, the Argo CD webhook handler searches for a valid repository OAuth token for the HTTP/HTTPS URL.
The webhook handler uses this OAuth token to make the API request to the originating server.
If the Argo CD webhook handler cannot find a matching repository credential, the list of changed files would remain empty.
If errors occur during the callback, the list of changed files will be empty.

### Special handling for BitBucket Server (Data Center)

BitBucket Server (Data Center) does not include the list of changed files in the webhook payload.
This prevents the [Manifest Paths Annotation](high_availability.md#manifest-paths-annotation) feature from working correctly for monorepos hosted on BitBucket Server.

To enable changed-file detection, set the webhook secret in `argocd-secret`:

```bash
kubectl patch secret argocd-secret -n argocd \
  --type=merge \
  -p '{"stringData": {"webhook.bitbucketserver.secret": "<your-secret>"}}'
```

**Requirements:**

- The webhook **must be authenticated**: `webhook.bitbucketserver.secret` must be set in `argocd-secret`. Argo CD will only fetch changed files when the incoming webhook has been verified against the shared secret (required to prevent SSRF).
- The repository **must have credentials** stored in Argo CD (basic auth or bearer token). If no matching credential is found, all apps pointing to the repository will be refreshed (safe fallback).

> [!NOTE]
> If changed-file detection fails for any reason, Argo CD falls back to refreshing all apps pointing to the repository.


## 3. Webhook Configuration for OCI-Compliant Registries

In addition to Git webhooks, Argo CD supports webhooks from OCI-compliant container registries. This enables instant application refresh when
new artifacts are pushed, eliminating the delay from polling.

> [!NOTE]
> A registry webhook only **refreshes** matching Applications; the artifact is still resolved by the normal sync. The source must therefore point at a *deployable* OCI artifact like a Helm chart (pushed with `helm push`) or a bundle of Kubernetes manifests and not an arbitrary container image. Pointing a source at a plain image is a common mistake: the webhook fires and the refresh succeeds, but the subsequent sync fails to render manifests.

> [!WARNING]
> Argo CD rejects OCI artifacts with more than **10 layers**. A normal Helm chart or manifest bundle has one or two layers, but a typical container image has many, so pointing a source at an image fails manifest generation with:
> ```
> Failed to load target state: failed to generate manifest for source ... : rpc error: code = Unknown desc = expected no more than 10 oci layers, got 13
> ```
> If you hit this, the source is pointing at an image rather than a chart/manifest artifact. Push a Helm chart (e.g. `helm push mychart-1.0.0.tgz oci://docker.io/<namespace>`) or a manifest bundle to that repository and point the Application's `targetRevision` at the chart/bundle tag. When a repository holds both image tags and chart tags, pin `targetRevision` to an exact chart tag. A semver constraint such as `>=1.0.0` can otherwise resolve to a higher-numbered image tag and re-trigger this error.

### GitHub Container Registry (GHCR)

Webhooks cannot be registered directly on a GHCR image repository. Instead, `package` events are delivered from the associated GitHub repository.

> [!NOTE]
> If your GHCR image repository is not yet linked to a GitHub repository, see [Connecting a repository to a package](https://docs.github.com/en/packages/learn-github-packages/connecting-a-repository-to-a-package).

#### Configure the Webhook

1. Go to your GitHub repository **Settings** → **Webhooks** → **Add webhook**
2. Set **Payload URL** to `https://<argocd-server>/api/webhook`
3. Set **Content type** to `application/json`
4. Set **Secret** to a secure value
5. Under **Events**, select **Let me select individual events** and enable **Packages**

> [!NOTE]
> Only `published` events for `container` package types trigger a refresh. Other package types (npm, maven, etc.) and actions are ignored.

> [!WARNING]
> GitHub does not send `package` webhook events for artifacts with unknown media types. If your OCI artifact uses a custom or non-standard media type, the webhook will not be triggered. See [GitHub documentation on supported package types](https://docs.github.com/en/packages/learn-github-packages/about-permissions-for-github-packages).

#### Configure the Webhook Secret

GHCR webhooks use the same secret as GitHub Git webhooks (`webhook.github.secret`):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: argocd-secret
  namespace: argocd
type: Opaque
stringData:
  webhook.github.secret: <your-webhook-secret>
```

#### Example Application

When a OCI artifact with a known media type is pushed to GHCR, Argo CD refreshes Applications with a matching `repoURL` and `targetRevision`. The source can be expressed in two ways.

A full-path OCI source, where `repoURL` points directly at the artifact:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  source:
    repoURL: oci://ghcr.io/myorg/mychart
    targetRevision: v1.0.0
    path: "." # either path or chart is required
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

A Helm-OCI source, where `repoURL` is the registry namespace and the chart name is given separately in `chart` (note: no `oci://` scheme on `repoURL` for this form):

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  source:
    repoURL: ghcr.io/myorg
    chart: mychart
    targetRevision: v1.0.0
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

> [!NOTE]
> When a `chart` is set, Argo CD matches the webhook event against `repoURL` on its own as well as against `repoURL` with the chart appended (so `ghcr.io/myorg` + `chart: mychart` matches a push to `ghcr.io/myorg/mychart`). Either form matching is enough, so both examples above match the same push.

The `targetRevision` field supports exact tags and [semver constraints](https://github.com/Masterminds/semver#checking-version-constraints):

| Constraint | Webhook triggers on push of                     |
|------------|-------------------------------------------------|
| `1.0.0`    | Only `1.0.0`                                    |
| `^1.2.0`   | `>=1.2.0` and `<2.0.0` (e.g., `1.2.1`, `1.9.0`) |
| `~1.2.0`   | `>=1.2.0` and `<1.3.0` (e.g., `1.2.1`, `1.2.9`) |
| `>=1.0.0`  | Any version `>=1.0.0`                           |

#### URL Matching

Argo CD normalizes OCI repository URLs before comparison to ensure consistent matching:

For example, these `repoURL` values all match a webhook event for `ghcr.io/myorg/myimage`:

- `oci://ghcr.io/myorg/myimage`
- `oci://GHCR.IO/MyOrg/MyImage`
- `oci://ghcr.io/myorg/myimage/`

### Harbor

[Harbor](https://goharbor.io/) is a CNCF open-source OCI-compliant registry that supports sending webhook events when artifacts are pushed. Argo CD can be configured to receive these events and instantly refresh applications backed by OCI artifacts stored in Harbor.

> [!NOTE]
> Harbor does not send a distinctive request header to identify webhook events, unlike GitHub which sends `X-GitHub-Event`.
> Authentication is performed via a configurable **Authorization** header value that you set in both Harbor's webhook
> configuration and in the ArgoCD secret. Configuring the secret (`webhook.harbor.secret`) is **required** for Harbor webhook support.

> [!WARNING]
> Harbor's Authorization header is a static bearer token, which is weaker than HMAC-based signing used by GitHub/GitLab.
> Unlike HMAC, a captured token can be replayed indefinitely and does not provide payload integrity guarantees.
> To reduce risk:
>
> - **Always use HTTPS** between Harbor and Argo CD so the token cannot be intercepted in transit.
> - **Use a strong, randomly generated secret** (e.g. `openssl rand -hex 32`).
> - **Rotate the secret periodically** by updating both `webhook.harbor.secret` in `argocd-secret` and the Auth Header in Harbor's webhook configuration.
> - **Restrict network access** to the `/api/webhook` endpoint at the network/firewall level so only your Harbor instance can reach it.

#### Configure the Webhook Secret

In `argocd-secret`, set the Harbor webhook secret. This value must match the **Auth Header** you configure in Harbor's webhook settings:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: argocd-secret
  namespace: argocd
type: Opaque
stringData:
  webhook.harbor.secret: <your-harbor-auth-header-value>
```

#### Configure the Webhook in Harbor

1. Log in to the Harbor portal with project administrator privileges.
2. Navigate to your **Project** → **Webhooks** → **Add Webhook**.
3. Select notify type **HTTP**.
4. Select payload format **Default**.
5. Enable the **Artifact pushed** event type.
6. Set **Endpoint URL** to `https://<argocd-server>/api/webhook`.
7. Set **Auth Header** to the same value you configured in `webhook.harbor.secret`.
8. Click **Add** to save the webhook.

> [!NOTE]
> Argo CD only acts on `PUSH_ARTIFACT` events (artifact push). Other events such as `PULL_ARTIFACT`,
> `DELETE_ARTIFACT`, and scan events are ignored. Push events for resources that have no tag
> (digest-only pushes) are also ignored.

#### Example Application

When an OCI artifact is pushed to Harbor, Argo CD refreshes Applications with a matching `repoURL`:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  source:
    repoURL: oci://harbor.example.com/myproject
    targetRevision: v1.0.0
    chart: mychart
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

The `targetRevision` field supports exact tags as well as semver constraints (e.g. `^1.0.0`, `>=1.2.0`). See the [GHCR semver constraint table](#example-application) for details and examples.

### Docker Hub

Docker Hub webhooks are configured per repository and notify Argo CD when a new image tag is pushed.

> [!NOTE]
> Unlike GitHub, DockerHub neither signs webhook payloads nor sends a provider-specific header. Argo CD therefore identifies DockerHub requests by a `type=dockerhub` query parameter on the webhook URL, and authenticates them with a shared secret. The secret is read from the `Authorization` header if present, and otherwise from a `secret` query parameter. Configuring the secret (`webhook.dockerhub.secret`) is **required** for Docker Hub webhook support.

#### Configure the Webhook

Go through the [DockerHub Webhooks](https://docs.docker.com/docker-hub/repos/manage/webhooks/) docs to create a webhook for your repository, and set the url to `https://<argocd-server>/api/webhook?type=dockerhub&secret=<your-webhook-secret>`

> [!NOTE]
> Docker Hub webhooks are scoped to a single repository, so add a webhook on every repository whose pushes should refresh an Application. Docker Hub also requires a publicly reachable HTTPS URL, so a cluster-internal or `localhost` address will not work, so expose `argocd-server` (e.g. via a tunnel) when testing locally.

> [!WARNING]
> Because Docker Hub cannot sign payloads, the shared secret is carried in the webhook URL rather than in a signature header. A captured secret can be replayed, and it does not provide payload integrity guarantees. To reduce risk:
>
> - **Always use HTTPS** so the secret cannot be intercepted in transit, and be aware that a secret in the URL may be recorded by intermediate proxies or access logs. Moving it to a header (see below) avoids this.
> - **Use a strong, randomly generated secret** (e.g. `openssl rand -hex 32`).
> - **Rotate the secret periodically** by updating both `webhook.dockerhub.secret` in `argocd-secret` and the webhook URL in Docker Hub.
> - **Restrict network access** to the `/api/webhook` endpoint at the network/firewall level so only Docker Hub can reach it.

#### Passing the Secret in a Header Instead

Docker Hub only lets you configure a URL, so it cannot set request headers itself. If you front `argocd-server` with a proxy, ingress, or API gateway, you can have it strip the `secret` query parameter and forward the value in an `Authorization` header instead, keeping the secret out of URLs and access logs:

```
Authorization: <your-webhook-secret>
```

Argo CD prefers this header over the query parameter when both are present, and the header value is compared in constant time exactly like the query parameter. This matches how the [Harbor](#harbor) webhook authenticates. Note that a request carrying an `Authorization` header is validated against that header alone — a wrong header value is rejected even if the query parameter is correct.

#### Configure the Webhook Secret

Configure the secret in the `argocd-secret` Kubernetes secret under `webhook.dockerhub.secret`. It must match the value used in the `secret` query parameter (or `Authorization` header) above:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: argocd-secret
  namespace: argocd
type: Opaque
stringData:
  webhook.dockerhub.secret: <your-webhook-secret>
```

If no secret is configured, Docker Hub webhook support is disabled entirely and incoming Docker Hub events are rejected as an unknown webhook event, so the endpoint is never reachable without authentication. As with all webhooks, payloads are treated as untrusted and only ever result in a refresh of the matching application.

#### Example Application

When an image is pushed to Docker Hub, Argo CD refreshes Applications with a matching `repoURL` and `targetRevision`. As with GHCR, the source can be a full-path OCI source:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  source:
    repoURL: oci://docker.io/myorg/mychart
    targetRevision: v1.0.0
    path: "." # either path or chart is required
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

or a Helm-OCI source, where the chart name is given separately in `chart` (no `oci://` scheme on `repoURL`):

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  source:
    repoURL: docker.io/myorg
    chart: mychart
    targetRevision: v1.0.0
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

As with GHCR, `targetRevision` supports exact tags and [semver constraints](https://github.com/Masterminds/semver#checking-version-constraints), and a `chart` field is appended to `repoURL` before matching.

> [!NOTE]
> The `repoURL` host must be `docker.io`. Official images (pushed without a namespace) are matched under the implicit `library/` namespace, e.g. a push to `nginx` matches `oci://docker.io/library/nginx`.

### Azure Container Registry (ACR)

[Azure Container Registry](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-webhook) is Azure's managed OCI-compliant registry and supports sending webhook events when artifacts are pushed. Argo CD can be configured to receive these events and instantly refresh applications backed by OCI artifacts stored in ACR.

> [!NOTE]
> Unlike GitHub, ACR neither signs webhook payloads nor sends a provider-specific header. Argo CD therefore identifies ACR requests by a `type=acr` query parameter on the webhook URL, and authenticates them with the **Authorization** custom header that you set in both the ACR webhook configuration and in the ArgoCD secret. Configuring the secret (`webhook.acr.secret`) is **required** for ACR webhook support.

> [!WARNING]
> ACR's Authorization header is a static bearer token, which is weaker than HMAC-based signing used by GitHub/GitLab.
> Unlike HMAC, a captured token can be replayed indefinitely and does not provide payload integrity guarantees.
> To reduce risk:
>
> - **Always use HTTPS** between ACR and Argo CD so the token cannot be intercepted in transit.
> - **Use a strong, randomly generated secret** (e.g. `openssl rand -hex 32`).
> - **Rotate the secret periodically** by updating both `webhook.acr.secret` in `argocd-secret` and the Authorization custom header in the ACR webhook configuration.
> - **Restrict network access** to the `/api/webhook` endpoint at the network/firewall level so only your registry can reach it.

#### Configure the Webhook Secret

In `argocd-secret`, set the ACR webhook secret. This value must match the **Authorization** custom header you configure in the ACR webhook:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: argocd-secret
  namespace: argocd
type: Opaque
stringData:
  webhook.acr.secret: <your-acr-authorization-header-value>
```

#### Configure the Webhook in ACR

1. In the Azure portal, navigate to your container registry.
2. Under **Services**, select **Webhooks**, then select **Add**.
3. Set **Service URI** to `https://<argocd-server>/api/webhook?type=acr`.
4. Set **Custom headers** to `Authorization: <your-acr-authorization-header-value>`, using the same value you configured in `webhook.acr.secret`.
5. Select the **image push** trigger action.
6. Optionally, set **Scope** to `<repository>:*` to only send events for one repository.
7. Create the webhook.

The same webhook can be created with the Azure CLI:

```bash
az acr webhook create \
  --registry myregistry \
  --name argocd \
  --actions push \
  --uri "https://<argocd-server>/api/webhook?type=acr" \
  --headers "Authorization=<your-acr-authorization-header-value>"
```

> [!NOTE]
> Argo CD only acts on `push` events. Other actions such as `delete`, `quarantine`, `chart_push`, and `chart_delete`
> are ignored, and a **Ping** from the portal is acknowledged with `200 OK`. Push events that have no tag
> (digest-only pushes) are also ignored.

If no secret is configured, ACR webhook support is disabled entirely and incoming ACR events are rejected as an unknown webhook event, so the endpoint is never reachable without authentication. As with all webhooks, payloads are treated as untrusted and only ever result in a refresh of the matching application.

#### Example Application

When an artifact is pushed to ACR, Argo CD refreshes Applications with a matching `repoURL` and `targetRevision`. As with GHCR, the source can be a full-path OCI source:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  project: default
  source:
    repoURL: oci://myregistry.azurecr.io/charts/mychart
    targetRevision: 1.2.0
    path: "." # either path or chart is required
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

or a Helm-OCI source, where the chart name is given separately in `chart` (no `oci://` scheme on `repoURL`):

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  project: default
  source:
    repoURL: myregistry.azurecr.io/charts
    chart: mychart
    targetRevision: 1.2.0
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

As with GHCR, `targetRevision` supports exact tags and [semver constraints](https://github.com/Masterminds/semver#checking-version-constraints), and a `chart` field is appended to `repoURL` before matching.

> [!NOTE]
> The `repoURL` host must be the registry login server, e.g. `myregistry.azurecr.io`. Argo CD reads it from the `request.host` field of the ACR event.

## Application Annotations Used by Webhooks

A webhook event triggers a refresh by setting the `argocd.argoproj.io/refresh` annotation on each matching
Application (and, for Applications using the [source hydrator](../user-guide/source-hydrator.md), the
`argocd.argoproj.io/hydrate` annotation as well). The application controller removes these annotations once it
has finished processing the refresh. See [Annotations and Labels](../user-guide/annotations-and-labels.md) for
the full list of values these annotations can take.

Each refresh request also sets a companion `argocd.argoproj.io/refresh-timestamp` (and, for hydration,
`argocd.argoproj.io/hydrate-timestamp`) annotation to a unique timestamp. Before removing the `refresh`/`hydrate`
annotation, the controller checks that this timestamp still matches the value it observed when the refresh
started. If another webhook event (or any other refresh trigger) arrived for the same Application while the
first refresh was still being processed, the timestamp will have changed, so the controller leaves the
annotations in place and processes the new request instead of dropping it. Without this check, a refresh
request that arrives while a previous one for the same Application is still being reconciled could otherwise be
silently lost until the next periodic poll or a manual refresh.
