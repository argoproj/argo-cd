#!/usr/bin/env bash
# Renders a small set of pinned, popular Helm charts with the Helm version that is bundled in Argo CD
# (HELM_VERSION in hack/tool-versions.sh) and writes the output to hack/helm-rendering/<chart>/rendered.yaml.
#
# The rendered files are committed. When a Helm upgrade changes how these charts render, `make codegen`
# produces a diff and the CI codegen job fails, so that the rendering change is reviewed and documented
# in the upgrade notes before it reaches users as unexpected OutOfSync applications.
#
# Chart versions are pinned below and bumped manually in their own PRs, never together with a Helm bump,
# so any diff in a Helm bump PR is caused by Helm alone.
#
# See hack/helm-rendering/README.md.
set -o errexit
set -o nounset
set -o pipefail

SRCROOT="$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd -P)"
RENDER_DIR="${SRCROOT}/hack/helm-rendering"
AUTOGENMSG="# This is an auto-generated file. DO NOT EDIT"

# shellcheck source=hack/tool-versions.sh
. "${SRCROOT}/hack/tool-versions.sh"

HELM="${HELM:-helm}"

# Kubernetes version and API versions exposed to the charts through .Capabilities. They are pinned so that the
# rendered output only changes when Helm or a chart changes, not when the default kube version compiled into Helm
# changes.
KUBE_VERSION=1.35.0
API_VERSIONS=(
  monitoring.coreos.com/v1
)

# Reference chart versions. Bump them in a PR of their own and regenerate with 'make helm-rendering'.
ARGO_CD_CHART_VERSION=10.20.2
KUBE_PROMETHEUS_STACK_CHART_VERSION=94.4.0
CERT_MANAGER_CHART_VERSION=1.21.3
GRAFANA_CHART_VERSION=14.7.0
# Versions before 18.11.6 render the memcached PDBs differently with Helm 3 and Helm 4. See loki/values.yaml.
# 18.3.0 renders unexpected explicit nulls and maxUnavailable 1 with Helm 4, differently from Helm 3.
# 18.3.0 render result: https://github.com/argoproj/argo-cd/pull/31432/changes/d25dba227b58ef7420170cd7cad8ca7dd4dee0d2 
LOKI_CHART_VERSION=21.6.5
# Jenkins and Cilium render null values differently with Helm 3 and Helm 4. See their values.yaml.
JENKINS_CHART_VERSION=5.14.10
CILIUM_CHART_VERSION=1.20.5

actual_helm_version="$("${HELM}" version --template '{{.Version}}')"
echo "Helm: $(command -v "${HELM}") ${actual_helm_version} (bundled: v${HELM_VERSION})"
if [[ "${actual_helm_version}" != "v${HELM_VERSION}" ]]; then
  echo "ERROR: ${HELM} is ${actual_helm_version}, but Argo CD bundles Helm v${HELM_VERSION} (hack/tool-versions.sh)." >&2
  echo "Run 'make codegen' (uses the test-tools image), or install the bundled version with './hack/install.sh helm'." >&2
  exit 1
fi

# Use a throwaway Helm home, so that the user's repositories, registry credentials and plugins cannot influence
# the result.
HELM_HOME_DIR="$(mktemp -d "${TMPDIR:-/tmp}/helm-rendering.XXXXXX")"
trap 'rm -rf "${HELM_HOME_DIR}"' EXIT
export HELM_CACHE_HOME="${HELM_HOME_DIR}/cache"
export HELM_CONFIG_HOME="${HELM_HOME_DIR}/config"
export HELM_DATA_HOME="${HELM_HOME_DIR}/data"

# render <dir> <release name> <namespace> <chart reference> <chart version> [<extra helm template args>...]
render() {
  local dir="$1" release="$2" namespace="$3" chart="$4" version="$5"
  shift 5
  local out="${RENDER_DIR}/${dir}/rendered.yaml"

  echo "Rendering ${chart}:${version} into ${out#"${SRCROOT}/"}"

  # Pull the chart first and render the local copy, like the Argo CD repo-server does. Rendering the OCI reference
  # directly would let Helm's pull messages (Pulled:, Digest:) end up in the output, which some Helm versions print
  # to stdout.
  local pull_dir="${HELM_HOME_DIR}/charts/${dir}"
  mkdir -p "${pull_dir}"
  "${HELM}" pull "${chart}" --version "${version}" --untar --untardir "${pull_dir}" > /dev/null
  local chart_path
  chart_path="$(find "${pull_dir}" -mindepth 1 -maxdepth 1 -type d)"

  local args=(
    template "${release}" "${chart_path}"
    --namespace "${namespace}"
    --values "${RENDER_DIR}/${dir}/values.yaml"
    --kube-version "${KUBE_VERSION}"
    --include-crds
    "$@"
  )
  local api_version
  for api_version in "${API_VERSIONS[@]}"; do
    args+=(--api-versions "${api_version}")
  done

  {
    echo "${AUTOGENMSG}"
    echo "# Chart: ${chart}:${version}"
    "${HELM}" "${args[@]}"
  } > "${out}"
}

render argo-cd argocd argocd oci://ghcr.io/argoproj/argo-helm/argo-cd "${ARGO_CD_CHART_VERSION}"
render kube-prometheus-stack monitoring monitoring oci://ghcr.io/prometheus-community/charts/kube-prometheus-stack "${KUBE_PROMETHEUS_STACK_CHART_VERSION}"
render cert-manager cert-manager cert-manager oci://quay.io/jetstack/charts/cert-manager "${CERT_MANAGER_CHART_VERSION}"
render grafana grafana monitoring oci://ghcr.io/grafana-community/helm-charts/grafana "${GRAFANA_CHART_VERSION}"
render loki release-name loki oci://ghcr.io/grafana-community/helm-charts/loki "${LOKI_CHART_VERSION}"
# The chart's test Pod has a random name.
render jenkins jenkins jenkins oci://ghcr.io/jenkinsci/helm-charts/jenkins "${JENKINS_CHART_VERSION}" --skip-tests
render cilium cilium kube-system oci://quay.io/cilium/charts/cilium "${CILIUM_CHART_VERSION}"
