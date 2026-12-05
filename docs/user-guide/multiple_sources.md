# Multiple Sources for an Application

By default an Argo CD application is a link between a single source and a cluster. Sometimes however, you want to combine
files from multiple locations to form a single Application.

Argo CD has the ability to specify multiple sources for a single Application. Argo CD compiles all the sources
and reconciles the combined resources.

You can provide multiple sources using the `sources` field. When you specify the `sources` field, Argo CD will ignore 
the `source` (singular) field.

See the below example for specifying multiple sources:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-billing-app
  namespace: argocd
spec:
  project: default
  destination:
    server: https://kubernetes.default.svc
    namespace: default
  sources:
    - repoURL: https://github.com/mycompany/billing-app.git
      path: manifests
      targetRevision: 8.5.1
    - repoURL: https://github.com/mycompany/common-settings.git
      path: configmaps-billing
      targetRevision: HEAD
```

The above example has two sources specified that need to be combined in order to create the "billing" application. Argo CD will generate the manifests for each source separately and combine 
the resulting manifests.

> [!WARNING]
> **Do not abuse multiple sources**
>
> Note this feature is **NOT** destined as a generic way to group different/unrelated applications. Take a look at [applicationsets](../user-guide/application-set.md) and the [app-of-apps](../operator-manual/cluster-bootstrapping.md) pattern if you want to have a single entity for multiple applications. If you find yourself using more than 2-3 items in the `sources` array then you are almost certainly abusing this feature and you need to rethink your application grouping strategy.

If multiple sources produce the same resource (same `group`, `kind`, `name`, and `namespace`), the last source to 
produce the resource will take precedence. Argo CD will produce a `RepeatedResourceWarning` in this case, but it will 
sync the resources. This provides a convenient way to override a resource from a chart with a resource from a Git repo.

If the duplication is known and intentional (for example, CRDs from Helm subchart dependencies), you can suppress the 
`RepeatedResourceWarning` for specific resources using `ignoreDuplicateResources`:

```yaml
spec:
  ignoreDuplicateResources:
    - group: apiextensions.k8s.io
      kind: CustomResourceDefinition
      name: dnsendpoints.externaldns.k8s.io
```

Each entry requires `kind`. The `group`, `name`, and `namespace` fields are optional and act as wildcards when omitted.
For example, to suppress warnings for **all** duplicate CRDs regardless of name:

```yaml
spec:
  ignoreDuplicateResources:
    - group: apiextensions.k8s.io
      kind: CustomResourceDefinition
```

> [!WARNING]
> Omitting `name` and `namespace` matches **all** resources of the given kind and group across the entire application.
> Be as specific as possible to avoid accidentally suppressing warnings for unintentional duplicates.

## Helm value files from external Git or OCI repository

One of the most common scenarios for using multiple sources is the following

1. Your organization wants to use an external/public Helm chart
1. You want to override the Helm values with your own local values
1. You don't want to clone the Helm chart locally as well because that would lead to duplication and you would need to monitor it manually for upstream changes.

In this scenario you can use the multiple sources features to combine the external chart with your own local values.

Helm sources can reference value files from Git sources or OCI repositories. This allows you to use a third-party Helm chart with custom,
git-hosted or OCI-hosted values.

### Using Git repository for value files

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
spec:
  sources:
  - repoURL: 'https://prometheus-community.github.io/helm-charts'
    chart: prometheus
    targetRevision: 15.7.1
    helm:
      valueFiles:
      - $values/charts/prometheus/values.yaml
  - repoURL: 'https://git.example.com/org/value-files.git'
    targetRevision: dev
    ref: values
```

### Using OCI repository for value files

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: prometheus
  namespace: argocd
spec:
  project: default
  destination:
    server: https://kubernetes.default.svc
    namespace: monitoring
  sources:
  - repoURL: 'https://prometheus-community.github.io/helm-charts'
    chart: prometheus
    targetRevision: 15.7.1
    helm:
      valueFiles:
      - $values/production/values.yaml
  - repoURL: 'oci://registry.example.com/config/app-values'
    targetRevision: v1.0.0
    ref: values
```

In the above examples, the `prometheus` chart will use the value file from either the Git repository or the OCI repository.
For Argo CD to reference the external repository containing the value files, you must set the `ref` parameter on
the repository. In the examples, the parameter `ref: values` maps to the variable `$values`, which resolves
to the root of the referenced repository.
Note that the `$values` variable can only be used at the beginning of the value file path and that its path is always relative to the root of the referenced source.

If the `path` field is set in the `$values` source, Argo CD will attempt to generate resources from the repository
at that URL. If the `path` field is not set, Argo CD will use the repository solely as a source of value files.

> [!NOTE]
> Both Git and OCI repositories are supported as `ref` sources for value files. Sources with the `ref` field set cannot include the `chart` field: ref resolution keys off the repository URL and does not incorporate `chart`. For an OCI artifact, point `repoURL` directly at the full path of the artifact holding the value files.

> [!NOTE]
> A repository can only be referenced at one revision per Application. Two `ref` sources pointing at the same repository must resolve to the same commit (or OCI digest): `main` and the SHA `main` points to are fine, `main` and `dev` are rejected unless they point to the same commit. This applies both to manifest generation and to reading the Application's parameters (for example in the UI or with `argocd app get`).

> [!NOTE]
> Even when the `ref` field is configured with the `path` field, `$values` still represents the root of sources with the `ref` field. Consequently, `valueFiles` must be specified as relative paths from the root of sources.

## Creating with the CLI

Multi-source applications cannot be created using individual flags like `--repo` and `--path` (those apply to a single source). Instead, provide a full Application manifest via `--file`:

```bash
argocd app create my-billing-app --file app.yaml
```

For parameterized pipelines, pipe a rendered manifest on stdin. The application name is taken from `metadata.name` in the manifest:

```bash
envsubst < app-template.yaml | argocd app create my-billing-app --file -
```

> [!NOTE]
> When using `--file` with a multi-source manifest, source-related flags (`--repo`, `--path`, `--helm-set`, etc.) are ignored.
