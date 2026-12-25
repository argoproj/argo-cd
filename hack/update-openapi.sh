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
REPORT_TMP_DIR=$(mktemp -d)
trap 'rm -rf "${REPORT_TMP_DIR}"' EXIT

# Both served API versions get OpenAPI definitions. v1alpha1 is generated first so
# that v1beta1 (which embeds/references v1alpha1 types) can $ref its definitions.
VERSIONS="v1alpha1 v1beta1"

# Status enum types live in gitops-engine; openapi-gen only reads +enum
# constants from its input packages, so pass these in too.
ENUM_PACKAGES=(
  "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
  "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
)

# kube-openapi's api linter truncates its report file on every invocation
# (os.Create), so pointing both versions at the same --report-filename would
# leave only the last version's violations in the list. Each version reports
# to its own temporary file; they are merged into the single committed list
# afterwards.
for VERSION in ${VERSIONS}; do
  openapi-gen \
    --go-header-file "${PROJECT_ROOT}/hack/custom-boilerplate.go.txt" \
    --output-pkg "github.com/argoproj/argo-cd/v3/pkg/apis/application/${VERSION}" \
    --output-dir "${PROJECT_ROOT}/pkg/apis/application/${VERSION}" \
    --output-file openapi_generated.go \
    --report-filename "${REPORT_TMP_DIR}/${VERSION}.list" \
    "github.com/argoproj/argo-cd/v3/pkg/apis/application/${VERSION}" \
    "${ENUM_PACKAGES[@]}"

  # openapi-gen prints default values with %#v, which spells the empty interface
  # as interface{}. Rewrite it to any to match the rest of the codebase.
  gofmt -r 'interface{} -> any' -w "${PROJECT_ROOT}/pkg/apis/application/${VERSION}/openapi_generated.go"
done

: > "${PROJECT_ROOT}/pkg/apis/api-rules/violation_exceptions.list"
for VERSION in ${VERSIONS}; do
  cat "${REPORT_TMP_DIR}/${VERSION}.list" >> "${PROJECT_ROOT}/pkg/apis/api-rules/violation_exceptions.list"
done

go build -o ./dist/gen-crd-spec "${PROJECT_ROOT}/hack/gen-crd-spec"
./dist/gen-crd-spec
