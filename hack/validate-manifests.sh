#!/bin/bash
# Validates the generated install manifests against the schemas of the given Kubernetes versions.
#
# The schemas are extracted once per version from the version's OpenAPI spec and kept in SCHEMA_DIR, so later runs
# work offline. The spec is downloaded through the GitHub API, authenticated with GITHUB_TOKEN when it is set,
# because anonymous downloads from raw.githubusercontent.com are throttled on CI runners.
set -euo pipefail

SCHEMA_DIR=${SCHEMA_DIR:?SCHEMA_DIR must be set}

if [ $# -eq 0 ]; then
  echo "Usage: $0 <kubernetes version>..." >&2
  exit 1
fi

flux-schema version

for version in "$@"; do
  dir="${SCHEMA_DIR}/${version}"
  if [ ! -d "${dir}" ]; then
    # Concurrent runs (for example several agents running make lint-local in one checkout) each extract into their
    # own directory and publish it with a symlink, which fails if another run published the version first.
    mkdir -p "${SCHEMA_DIR}"
    tmp=$(mktemp -d "${dir}.XXXXXX")
    trap 'rm -rf "${tmp}"' EXIT
    auth=()
    if [ -n "${GITHUB_TOKEN:-}" ]; then
      auth=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
    fi
    echo "Downloading the OpenAPI spec of Kubernetes ${version}"
    curl -fsSL --retry 5 --retry-all-errors ${auth[@]+"${auth[@]}"} \
      -H "Accept: application/vnd.github.raw" \
      -o "${tmp}/swagger.json" \
      "https://api.github.com/repos/kubernetes/kubernetes/contents/api/openapi-spec/swagger.json?ref=v${version}"
    flux-schema extract k8s --strip-description -d "${tmp}" "${tmp}/swagger.json" > /dev/null
    rm "${tmp}/swagger.json"
    ln -sn "$(basename "${tmp}")" "${dir}" 2> /dev/null || rm -rf "${tmp}"
    trap - EXIT
  fi
  echo "Validating against Kubernetes ${version}"
  flux-schema validate --schema-location "${dir}" manifests/*.yaml manifests/ha/*.yaml
done
