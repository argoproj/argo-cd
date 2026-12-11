# Build Environment

[Custom tools](../operator-manual/config-management-plugins.md), [Helm](helm.md), [Jsonnet](jsonnet.md), and [Kustomize](kustomize.md) support the following build env vars:

| Variable                            | Description                                                             |
| ----------------------------------- | ----------------------------------------------------------------------- |
| `ARGOCD_APP_NAME`                   | The name of the application.                                            |
| `ARGOCD_APP_NAMESPACE`              | The destination namespace of the application.                           |
| `ARGOCD_APP_PROJECT_NAME`           | The name of the project the application belongs to.                     |
| `ARGOCD_APP_REVISION`               | The resolved revision, e.g. `f913b6cbf58aa5ae5ca1f8a2b149477aebcbd9d8`. |
| `ARGOCD_APP_REVISION_SHORT`         | The resolved short revision, e.g. `f913b6c`.                            |
| `ARGOCD_APP_REVISION_SHORT_8`       | The resolved short revision with length 8, e.g. `f913b6cb`.             |
| `ARGOCD_APP_SOURCE_PATH`            | The path of the app within the source repo.                             |
| `ARGOCD_APP_SOURCE_REPO_URL`        | The source repo URL.                                                    |
| `ARGOCD_APP_SOURCE_TARGET_REVISION` | The target revision from the spec, e.g. `master`.                       |
| `KUBE_VERSION`                      | The semantic version of Kubernetes without trailing metadata.           |
| `KUBE_API_VERSIONS`                 | The version of the Kubernetes API.                                      |

Git-backed Helm Applications also support `ARGOCD_APP_GIT_TAG`. See [Use a selected Git tag in Helm](#use-a-selected-git-tag-in-helm).

## Use a selected Git tag in Helm

For a Git-backed Helm Application, `ARGOCD_APP_GIT_TAG` is the exact tag selected by a SemVer
`targetRevision` constraint. It includes the original spelling, including a leading `v` or a
configured `tagPrefix`. With a branch, explicit tag, or commit pin, the variable expands to an
empty string.

This Application passes the selected tag to a chart that uses `image.tag`.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: example
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://git.example.com/team/app.git
    path: charts/app
    targetRevision: ">=0.1.0-0 <0.2.0"
    helm:
      parameters:
        - name: image.tag
          value: "$ARGOCD_APP_GIT_TAG"
          forceString: true
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```

> [!NOTE]
> The `-0` suffix opts into prereleases such as `v0.1.902-dev`. Matching stable tags also qualify,
> and Argo CD selects the highest version in the range.

If a newer tag wins on the same commit, Argo CD renders the new value during reconciliation. An ApplicationSet
RollingSync step syncs with the tag that was selected when the step's revision was recorded.

> [!WARNING]
> Reference `$ARGOCD_APP_GIT_TAG` inline in the Application's `spec.source.helm` (or `spec.sources[*].helm`)
> parameters, file parameters, or value files. References that only appear in
> [`.argocd-source.yaml` or `.argocd-source-<appname>.yaml`](parameters.md#store-overrides-in-git) are not
> detected, so no tag is selected and the variable expands to an empty string.

## Escape a variable

In case you don't want a variable to be interpolated, `$` can be escaped via `$$`.

```
command:
  - sh
  - -c
  - |
    echo $$FOO
```
