# Security

Argo CD has undergone rigorous internal security reviews and penetration testing to satisfy [PCI
compliance](https://www.pcisecuritystandards.org) requirements. The following are some security
topics and implementation details of Argo CD.

## Authentication

Authentication to Argo CD API server is performed exclusively using [JSON Web Tokens](https://jwt.io)
(JWTs). Username/password bearer tokens are not used for authentication. The JWT is obtained/managed
in one of the following ways:

1. For the local `admin` user, a username/password is exchanged for a JWT using the `/api/v1/session`
   endpoint. This token is signed & issued by the Argo CD API server itself and it expires after 24 hours 
   (this token used not to expire, see [CVE-2021-26921](https://github.com/argoproj/argo-cd/security/advisories/GHSA-9h6w-j7w4-jr52)).
   When the admin password is updated, all existing admin JWT tokens are immediately revoked.
   The password is stored as a hash in the [`argocd-secret`](https://github.com/argoproj/argo-cd/blob/master/manifests/base/config/argocd-secret.yaml) Secret. Argo CD uses bcrypt when FIPS 140 mode is disabled and PBKDF2-SHA256 when FIPS 140 mode is enabled. Existing bcrypt hashes can still be verified in FIPS mode, but administrators should update them using `argocd account update-password` to migrate to PBKDF2-SHA256.

2. For Single Sign-On users, the user completes an OAuth2 login flow to the configured OIDC identity
   provider (either delegated through the bundled Dex provider, or directly to a self-managed OIDC
   provider). This JWT is signed & issued by the IDP, and expiration and revocation is handled by
   the provider. Dex tokens expire after 24 hours.

3. Automation tokens are generated for a project using the `/api/v1/projects/{project}/roles/{role}/token`
   endpoint, and are signed & issued by Argo CD. These tokens are limited in scope and privilege,
   and can only be used to manage application resources in the project which it belongs to. Project
   JWTs have a configurable expiration and can be immediately revoked by deleting the JWT reference
   ID from the project role.

## Authorization

Authorization is performed by iterating the list of group membership in a user's JWT groups claims,
and comparing each group against the roles/rules in the [RBAC](./rbac.md) policy. Any matched rule
permits access to the API request.

## TLS

All network communication is performed over TLS including service-to-service communication between
the three components (argocd-server, argocd-repo-server, argocd-application-controller). The Argo CD
API server can enforce the use of TLS 1.2 using the flag: `--tlsminversion 1.2`.
Communication with Redis is performed over plain HTTP by default. TLS can be setup with command line arguments.

## Swagger UI / OpenAPI Documentation

Argo CD's API server exposes its OpenAPI specification and an interactive Swagger UI at
`/swagger-ui`. This endpoint is unauthenticated by design: the documentation is static and
identical across Argo CD instances, so it does not expose any instance-specific or sensitive
information. However, some organizations still prefer to reduce their unauthenticated attack
surface, or run in environments (e.g. OpenShift Routes) where blocking specific paths at the
network/ingress layer isn't straightforward.

To disable the `/swagger-ui` endpoint, set the `server.disable.swagger.ui` config option in
[argocd-cmd-params-cm](argocd-cmd-params-cm.yaml):

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cmd-params-cm
data:
  server.disable.swagger.ui: "true"
```

This can also be set via the `--disable-swagger-ui` flag or `ARGOCD_SERVER_DISABLE_SWAGGER_UI`
environment variable on `argocd-server`. It defaults to `false`, preserving existing behavior.

## Git & Helm Repositories

Git and helm repositories are managed by a stand-alone service, called the repo-server. The
repo-server does not carry any Kubernetes privileges and does not store credentials to any services
(including git). The repo-server is responsible for cloning repositories which have been permitted
and trusted by Argo CD operators, and generating Kubernetes manifests at a given path in the
repository. For performance and bandwidth efficiency, the repo-server maintains local clones of
these repositories so that subsequent commits to the repository are efficiently downloaded.

There are security considerations when configuring git repositories that Argo CD is permitted to
deploy from. In short, gaining unauthorized write access to a git repository trusted by Argo CD
will have serious security implications outlined below.

### Unauthorized Deployments

Since Argo CD deploys the Kubernetes resources defined in git, an attacker with access to a trusted
git repo would be able to affect the Kubernetes resources which are deployed. For example, an
attacker could update the deployment manifest deploy malicious container images to the environment,
or delete resources in git causing them to be pruned in the live environment.

### Tool command invocation

In addition to raw YAML, Argo CD natively supports two popular Kubernetes config management tools,
helm and kustomize. When rendering manifests, Argo CD executes these config management tools
(i.e. `helm template`, `kustomize build`) to generate the manifests. It is possible that an attacker
with write access to a trusted git repository may construct malicious helm charts or kustomizations
that attempt to read files out-of-tree. This includes adjacent git repos, as well as files on the
repo-server itself. Whether or not this is a risk to your organization depends on if the contents
in the git repos are sensitive in nature. By default, the repo-server itself does not contain
sensitive information, but might be configured with Config Management Plugins which do
(e.g. decryption keys). If such plugins are used, extreme care must be taken to ensure the
repository contents can be trusted at all times.

Optionally the built-in config management tools might be individually disabled.
If you know that your users will not need a certain config management tool, it's advisable
to disable that tool.
See [Tool Detection](../user-guide/tool_detection.md) for more information.

### Remote bases and helm chart dependencies

Argo CD's repository allow-list only restricts the initial repository which is cloned. However, both
kustomize and helm contain features to reference and follow *additional* repositories
(e.g. kustomize remote bases, helm chart dependencies), of which might not be in the repository
allow-list. Argo CD operators must understand that users with write access to trusted git
repositories could reference other remote git repositories containing Kubernetes resources not
easily searchable or auditable in the configured git repositories.

## Sensitive Information

### Secrets

Argo CD never returns sensitive data from its API, and redacts all sensitive data in API payloads
and logs. This includes:

* cluster credentials
* Git credentials
* OAuth2 client secrets
* Kubernetes Secret values

### External Cluster Credentials

To manage external clusters, Argo CD stores the credentials of the external cluster as a Kubernetes
Secret in the argocd namespace. This secret contains the K8s API bearer token associated with the
`argocd-manager` ServiceAccount created during `argocd cluster add`, along with connection options
to that API server (TLS configuration/certs, AWS role-arn, etc...).
The information is used to reconstruct a REST config and kubeconfig to the cluster used by Argo CD
services.

Clusters whose secret does not set `tlsClientConfig.caData` are verified against the default CA bundle in
the `argocd-default-cluster-ca-cm` ConfigMap if one is configured, and against the system trust store otherwise. The
`tlsClientConfig.caTrust` field of the cluster secret can change this to the system trust store only, or to both.
See the [declarative setup documentation](declarative-setup.md#default-ca-bundle-for-cluster-connections) for how
the bundle is used.

This bundle decides which API server certificates Argo CD accepts for all of those clusters. A user
who can edit the ConfigMap, and who can also intercept traffic to a cluster API server, could add
their own CA and receive the cluster credentials that Argo CD sends. Only allow the same people who
can manage cluster secrets to edit `argocd-default-cluster-ca-cm`. Clusters that set their own `caData` do
not use the bundle.

To rotate the bearer token used by Argo CD, the token can be deleted (e.g. using kubectl) which
causes Kubernetes to generate a new secret with a new bearer token. The new token can be re-inputted
to Argo CD by re-running `argocd cluster add`. Run the following commands against the *_managed_*
cluster:

```bash
# run using a kubeconfig for the externally managed cluster
kubectl delete secret argocd-manager-token-XXXXXX -n kube-system
argocd cluster add CONTEXTNAME
```

> [!NOTE]
> Kubernetes 1.24 [stopped automatically creating tokens for Service Accounts](https://github.com/kubernetes/kubernetes/blob/master/CHANGELOG/CHANGELOG-1.24.md#no-really-you-must-read-this-before-you-upgrade).
> [Starting in Argo CD 2.4](https://github.com/argoproj/argo-cd/pull/9546), `argocd cluster add` creates a 
> ServiceAccount _and_ a non-expiring Service Account token Secret when adding 1.24 clusters. In the future, Argo CD 
> will [add support for the Kubernetes TokenRequest API](https://github.com/argoproj/argo-cd/issues/9610) to avoid 
> using long-lived tokens.

To revoke Argo CD's access to a managed cluster, delete the RBAC artifacts against the *_managed_*
cluster, and remove the cluster entry from Argo CD:

```bash
# run using a kubeconfig for the externally managed cluster
kubectl delete sa argocd-manager -n kube-system
kubectl delete clusterrole argocd-manager-role
kubectl delete clusterrolebinding argocd-manager-role-binding
argocd cluster rm https://your-kubernetes-cluster-addr
```

> [!NOTE]
> For AWS EKS clusters, the [get-token](https://docs.aws.amazon.com/cli/latest/reference/eks/get-token.html) command is used to authenticate to the external cluster, which uses IAM roles in lieu of locally stored tokens, so token rotation is not needed, and revocation is handled through IAM.

## Cluster RBAC

By default, Argo CD uses a [clusteradmin level role](https://github.com/argoproj/argo-cd/blob/master/manifests/base/application-controller-roles/argocd-application-controller-role.yaml)
in order to:

1. watch & operate on cluster state
2. deploy resources to the cluster

Although Argo CD requires cluster-wide **_read_** privileges to resources in the managed cluster to
function properly, it does not necessarily need full **_write_** privileges to the cluster. The
ClusterRole used by argocd-server and argocd-application-controller can be modified such
that write privileges are limited to only the namespaces and resources that you wish Argo CD to
manage.

To fine-tune privileges of externally managed clusters, edit the ClusterRole of the `argocd-manager-role`

```bash
# run using a kubeconfig for the externally managed cluster
kubectl edit clusterrole argocd-manager-role
```

To fine-tune privileges which Argo CD has against its own cluster (i.e. `https://kubernetes.default.svc`),
edit the following cluster roles where Argo CD is running in:

```bash
# run using a kubeconfig to the cluster Argo CD is running in
kubectl edit clusterrole argocd-server
kubectl edit clusterrole argocd-application-controller
```

> [!TIP]
> If you want to deny Argo CD access to a kind of resource then add it as an [excluded resource](declarative-setup.md#resource-exclusioninclusion).

## Auditing

As a GitOps deployment tool, the Git commit history provides a natural audit log of what changes
were made to application configuration, when they were made, and by whom. However, this audit log
only applies to what happened in Git and does not necessarily correlate one-to-one with events
that happen in a cluster. For example, User A could have made multiple commits to application
manifests, but User B could have just only synced those changes to the cluster sometime later.

To complement the Git revision history, Argo CD emits Kubernetes Events of application activity,
indicating the responsible actor when applicable. For example:

```bash
$ kubectl get events
LAST SEEN   FIRST SEEN   COUNT   NAME                         KIND          SUBOBJECT   TYPE      REASON               SOURCE                          MESSAGE
1m          1m           1       guestbook.157f7c5edd33aeac   Application               Normal    ResourceCreated      argocd-server                   admin created application
1m          1m           1       guestbook.157f7c5f0f747acf   Application               Normal    ResourceUpdated      argocd-application-controller   Updated sync status:  -> OutOfSync
1m          1m           1       guestbook.157f7c5f0fbebbff   Application               Normal    ResourceUpdated      argocd-application-controller   Updated health status:  -> Missing
1m          1m           1       guestbook.157f7c6069e14f4d   Application               Normal    OperationStarted     argocd-server                   admin initiated sync to HEAD (8a1cb4a02d3538e54907c827352f66f20c3d7b0d)
1m          1m           1       guestbook.157f7c60a55a81a8   Application               Normal    OperationCompleted   argocd-application-controller   Sync operation to 8a1cb4a02d3538e54907c827352f66f20c3d7b0d succeeded
1m          1m           1       guestbook.157f7c60af1ccae2   Application               Normal    ResourceUpdated      argocd-application-controller   Updated sync status: OutOfSync -> Synced
1m          1m           1       guestbook.157f7c60af5bc4f0   Application               Normal    ResourceUpdated      argocd-application-controller   Updated health status: Missing -> Progressing
1m          1m           1       guestbook.157f7c651990e848   Application               Normal    ResourceUpdated      argocd-application-controller   Updated health status: Progressing -> Healthy
```

### Resource action audit events

When a user runs a [resource action](resource_actions.md) against a managed workload, Argo CD records
the activity twice with reason `ResourceActionRan`:

1. **Application event** — emitted on the Application CR in the Application's namespace, consistent
   with other application audit events above. The message identifies the user, action name, and target
   resource (for example, `admin ran action restart on resource apps/Deployment/guestbook-ui`).

2. **Resource event** — emitted on the **destination cluster** where the workload lives, with the
   workload as the involved object. The event is stored in the resource's namespace (for
   cluster-scoped objects such as `ClusterRole`, in the `default` namespace per Kubernetes
   convention). The message identifies the user and action name (for example,
   `admin ran action restart`).

Resource events use the credentials Argo CD uses to reach the application's destination cluster,
including impersonated service accounts when [impersonation](app-sync-using-impersonation.md) is
configured. Those credentials must have permission to `create` `events` (core/v1) in the relevant
namespace. If event creation is denied, the resource action still succeeds and Argo CD logs an
error describing the missing permission. For the in-cluster destination, the credentials are the
`argocd-server` service account, whose ClusterRole in the cluster-wide install manifests grants
`create` on `events`.

Both events are created only when `argocd-server`'s
[`--enable-k8s-event`](server-commands/argocd-server.md) flag is `all` (the default) or a list that
includes `ResourceActionRan`.

To inspect resource-level events on the destination cluster:

```bash
$ kubectl get events -n <workload-namespace>
LAST SEEN   FIRST SEEN   COUNT   NAME                              KIND         SUBOBJECT   TYPE     REASON              SOURCE         MESSAGE
1m          1m           1       guestbook-ui.157f7c651990e848     Deployment               Normal   ResourceActionRan   argocd-server  admin ran action restart
```

Application-level `ResourceActionRan` events appear alongside the other Application events when
listing events in the Application's namespace.

These events can be then be persisted for longer periods of time using other tools as
[Event Exporter](https://github.com/GoogleCloudPlatform/k8s-stackdriver/tree/master/event-exporter) or
[Event Router](https://github.com/heptiolabs/eventrouter).

## WebHook Payloads

Payloads from webhook events are considered untrusted. Argo CD only examines the payload to infer
the involved applications of the webhook event (e.g. which repo was modified), then refreshes
the related application for reconciliation. This refresh is the same refresh which occurs regularly
at three minute intervals, just fast-tracked by the webhook event.

## Logging

### Security field

Security-related logs are tagged with a `security` field to make them easier to find, analyze, and report on.

| Level | Friendly Level | Description                                                                                       | Example                                     |
|-------|----------------|---------------------------------------------------------------------------------------------------|---------------------------------------------|
| 1     | Low            | Unexceptional, non-malicious events                                                               | Successful access                           |
| 2     | Medium         | Could indicate malicious events, but has a high likelihood of being user/system error             | Access denied                               |
| 3     | High           | Likely malicious events but one that had no side effects or was blocked                           | Out of bounds symlinks in repo              |
| 4     | Critical       | Any malicious or exploitable event that had a side effect                                         | Secrets being left behind on the filesystem |
| 5     | Emergency      | Unmistakably malicious events that should NEVER occur accidentally and indicates an active attack | Brute forcing of accounts                   |

Where applicable, a `CWE` field is also added specifying the [Common Weakness Enumeration](https://cwe.mitre.org/index.html) number.

> [!WARNING]
> Please be aware that not all security logs are comprehensively tagged yet and these examples are not necessarily implemented.

### API Logs

Argo CD logs payloads of most API requests except request that are considered sensitive, such as
`/cluster.ClusterService/Create`, `/session.SessionService/Create` etc. The full list of method
can be found in [server/server.go](https://github.com/argoproj/argo-cd/blob/abba8dddce8cd897ba23320e3715690f465b4a95/server/server.go#L516).

### Source IP logging

Every API call line already carries the address of the gRPC peer as `peer.address`, whatever this setting is. For
`argocd` CLI traffic that connects directly, that is the client's own address, but for the UI and the REST API it is
only grpc-gateway's connection to the API server's listener, so the client's address appears nowhere. Enabling source
IP logging records the client's address for all traffic, and repeats it on the line that carries the authenticated
user's claims. Behind a proxy, that address is the proxy's unless you configure [trusted proxies](#trusted-proxies).

It is off by default, on the grounds that the API server is typically behind a proxy that can log the same thing.
To turn it on, set the `server.enable.source.ip.logging` config option in `argocd-cmd-params-cm`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cmd-params-cm
data:
  server.enable.source.ip.logging: "true"
```

This can also be set via the `--enable-source-ip-logging` flag or the `ARGOCD_SERVER_ENABLE_SOURCE_IP_LOGGING`
environment variable. Once enabled, the `started call` and `finished call` log lines, and the payload log lines that
carry `grpc.request.claims`, gain up to two extra fields:

* *source.ip*: the address of the client, as far as the API server can establish it. Without trusted proxies
  (see below) this is the address the request arrived from, which clients cannot choose.
* *forwarded.for*: the `X-Forwarded-For` chain the request arrived with, if any. Behind a proxy that sets the
  header, the leftmost entry is the original client.

UI and REST requests are relayed to the gRPC services by grpc-gateway, which dials the API server's own listener on
`localhost`, so for those the gRPC peer address is never the client's. The gateway identifies itself to the
interceptors with a secret generated at startup and passes on the address it resolved at the HTTP layer. Requests that
do not carry that secret are attributed to their socket peer, whatever metadata they supply, unless that peer is a
trusted proxy.

#### Trusted proxies

If Argo CD sits behind an ingress controller, a load balancer or a service mesh sidecar, the address a request
arrives from is that proxy's. To log the client instead, list the proxies in `server.trusted.proxies`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cmd-params-cm
data:
  server.enable.source.ip.logging: "true"
  # The addresses of your ingress controller or load balancer, not the whole pod network.
  server.trusted.proxies: "10.0.12.34,10.0.12.35"
  # Only if every trusted proxy sets or overwrites this header.
  server.client.ip.header: "CF-Connecting-IP"
```

The same settings are available as the `--trusted-proxies` and `--client-ip-header` flags, or the
`ARGOCD_SERVER_TRUSTED_PROXIES` and `ARGOCD_SERVER_CLIENT_IP_HEADER` environment variables. When a request arrives
from a trusted proxy, `source.ip` is the value of the client IP header if the request carries a valid address in it.
Otherwise it is the rightmost `X-Forwarded-For` entry that is not a trusted proxy: every entry to the right of it was
added by a proxy you trust, so the client cannot have chosen it. Requests from any other address are attributed to
that address, so clients that bypass your proxies cannot use either header to pick their own `source.ip`.

> [!WARNING]
> Only name a client IP header that every trusted proxy sets or overwrites. A proxy that passes it through from
> the client lets the client choose `source.ip`. The same applies to a trusted proxy that forwards `X-Forwarded-For`
> without appending the address it saw, such as an Istio sidecar receiving traffic from inside the mesh.

> [!WARNING]
> Every address you trust can choose the `source.ip` of the requests it sends. Trusting a broad range such as the
> pod network (often `10.0.0.0/8`) lets any pod that calls `argocd-server` directly set its own `source.ip` through
> `X-Forwarded-For` or the client IP header.

> [!NOTE]
> Trusting `127.0.0.0/8` is how you cover a proxy sidecar in the `argocd-server` pod (Istio delivers inbound traffic
> from `127.0.0.6`), but it also trusts every other container in the pod and `kubectl port-forward` sessions.

`forwarded.for` is logged as received either way and is not validated against the trusted proxy list. For UI and
REST requests, grpc-gateway forwards only the first `X-Forwarded-For` header line, so if a request carries several
lines, `forwarded.for` can omit entries that `source.ip` was resolved from. Proxies that merge the lines into one,
such as Traefik, are not affected.

The web terminal (`/terminal`) is not served through grpc-gateway, but its session logs carry both fields, resolved
from the HTTP request in the same way. The other endpoints that are not served through grpc-gateway (`/api/webhook`,
`/api/badge`, `/auth/callback`) do not carry these fields.

> [!NOTE]
> IP addresses are personal data under several privacy regimes, which is why this is opt-in. Check your retention
> obligations before enabling it, bearing in mind that `peer.address` is logged either way.

### Standard Application log fields

For logs related to an Application, Argo CD will log the following standard fields :

* *application*: the Application name, without the namespace
* *app-namespace*: the Application's namespace
* *project*: the Application's project

## ApplicationSets

Argo CD's ApplicationSets feature has its own [security considerations](./applicationset/Security.md). Be aware of those
issues before using ApplicationSets.

## Limiting Directory App Memory Usage

> >2.2.10, 2.1.16, >2.3.5

Directory-type Applications (those whose source is raw JSON or YAML files) can consume significant
[repo-server](architecture.md#repository-server) memory, depending on the size and structure of the YAML files.

To avoid over-using memory in the repo-server (potentially causing a crash and denial of service), set the
`reposerver.max.combined.directory.manifests.size` config option in [argocd-cmd-params-cm](argocd-cmd-params-cm.yaml).

This option limits the combined size of all JSON or YAML files in an individual app. Note that the in-memory
representation of a manifest may be as much as 300x the size of the manifest on disk. Also note that the limit is per
Application. If manifests are generated for multiple applications at once, memory usage will be higher.

**Example:**

Suppose your repo-server has a 10G memory limit, and you have ten Applications which use raw JSON or YAML files. To
calculate the max safe combined file size per Application, divide 10G by 300 * 10 Apps (300 being the worst-case memory
growth factor for the manifests).

```
10G / 300 * 10 = 3M
```

So a reasonably safe configuration for this setup would be a 3M limit per app.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cmd-params-cm
data:
  reposerver.max.combined.directory.manifests.size: '3M'
```

The 300x ratio assumes a maliciously-crafted manifest file. If you only want to protect against accidental excessive
memory use, it is probably safe to use a smaller ratio.

Keep in mind that if a malicious user can create additional Applications, they can increase the total memory usage.
Grant [App creation privileges](rbac.md) carefully.
