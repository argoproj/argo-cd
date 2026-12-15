#!/bin/bash

set -x
set -o errexit
set -o nounset
set -o pipefail

PROJECT_ROOT=$(
  cd "$(dirname "$0")/.."
  pwd
)
PATH="${PROJECT_ROOT}/dist:${PATH}"
# openapi-gen writes into --output-dir itself. Use a temp dir so nothing is written into GOPATH.
# No input package is passed, so nothing generated here is kept: openapi_generated.go is not regenerated.
GEN_TMP=$(mktemp -d)
trap 'rm -rf "${GEN_TMP}"' EXIT

VERSION="v1alpha1"

[ -e ./v3 ] || ln -s . v3

openapi-gen \
  --go-header-file "${PROJECT_ROOT}/hack/custom-boilerplate.go.txt" \
  --output-pkg github.com/argoproj/argo-cd/v3/pkg/apis/application/${VERSION} \
  --report-filename pkg/apis/api-rules/violation_exceptions.list \
  --output-dir "${GEN_TMP}" \
  "$@"

[ -L ./v3 ] && rm -rf v3

export GO111MODULE=on
go build -o ./dist/gen-crd-spec "${PROJECT_ROOT}/hack/gen-crd-spec"
./dist/gen-crd-spec
