# Helm rendering check

Argo CD bundles Helm and renders Helm charts with `helm template`. When a Helm upgrade changes how a chart renders,
applications that use the chart can become OutOfSync after users upgrade Argo CD, even though nothing changed in Git.

This directory catches these rendering changes before a release. `generate.sh` renders seven popular charts with the
Helm version that is bundled in Argo CD (`HELM_VERSION` in [`hack/tool-versions.sh`](../tool-versions.sh)), and the
output is committed in `<chart>/rendered.yaml`:

| Directory | Chart |
|---|---|
| `argo-cd/` | `oci://ghcr.io/argoproj/argo-helm/argo-cd` |
| `kube-prometheus-stack/` | `oci://ghcr.io/prometheus-community/charts/kube-prometheus-stack` |
| `cert-manager/` | `oci://quay.io/jetstack/charts/cert-manager` |
| `grafana/` | `oci://ghcr.io/grafana-community/helm-charts/grafana` |
| `loki/` | `oci://ghcr.io/grafana-community/helm-charts/loki` (see [`loki/values.yaml`](loki/values.yaml)) |
| `jenkins/` | `oci://ghcr.io/jenkinsci/helm-charts/jenkins` |
| `cilium/` | `oci://quay.io/cilium/charts/cilium` |

Each `<chart>/values.yaml` sets values that exercise areas of Helm rendering known to be sensitive to Helm upgrades:

- values set to `null` to remove chart defaults, including on PodDisruptionBudgets
- `null` chart defaults and `null` values, in maps rendered with `toYaml` and in keys checked with `hasKey`
  ([`jenkins/values.yaml`](jenkins/values.yaml), [`cilium/values.yaml`](cilium/values.yaml))
- empty strings, maps and lists
- large integers, floats, scientific notation, strings that look like numbers, octal numbers or YAML 1.1 booleans
- multi-line strings with and without a trailing newline, document separators and non-ASCII text
- global values propagated to subcharts, and subcharts enabled or disabled through their condition
- objects passed through `tpl`, as maps and as strings
- `.Capabilities.KubeVersion` and `.Capabilities.APIVersions`
- CRDs rendered from templates, and Helm hooks
- long names truncated to 63 characters

The Kubernetes version and the API versions passed to Helm are pinned in `generate.sh`, so that the output only changes
when Helm or a chart changes.

## Running it

`make codegen` runs it. To run it alone:

```shell
make helm-rendering        # in the test-tools image, with the bundled Helm version
make helm-rendering-local  # with the helm binary on your PATH
```

The script fails if the `helm` binary is not the bundled version, so that the committed output always matches what
Argo CD renders.

The rendering must be deterministic. When a chart generates random data (for example a password or a certificate)
for a value that is not set, set that value in `values.yaml`. Otherwise the rendered output changes on every run and
the CI codegen job fails.

The charts are pulled from their OCI registries, so the script needs network access.

## When a Helm upgrade changes the rendering

The CI codegen job fails on the Helm bump PR, prints the diff in the job log and explains what to do in the job
summary. Renovate does not regenerate the
files in this directory for Helm bumps, on purpose. To resolve it:

1. Check out the branch and run `make codegen`.
2. Review the diff in `hack/helm-rendering/*/rendered.yaml`.
3. Add a section to the upgrade notes of the next release in
   [`docs/operator-manual/upgrading/`](../../docs/operator-manual/upgrading/), describing each rendering change, with
   before and after examples, whether it makes applications OutOfSync, and what users should do.
4. Commit the regenerated files and the upgrade notes to the Helm bump PR.

## When a chart is bumped

The chart versions are pinned in `generate.sh` and are not updated automatically. To bump a chart:

1. Change its version in `generate.sh`, in a PR of its own. Never bump a chart together with Helm, so that a diff in
   a Helm bump PR is caused by Helm alone.
2. Run `make helm-rendering` and commit the regenerated `rendered.yaml`. A chart bump does not affect users and needs
   no upgrade notes.
3. When the new chart version renames or removes a value used in `values.yaml`, update `values.yaml` so that it keeps
   exercising the same area of Helm rendering.
