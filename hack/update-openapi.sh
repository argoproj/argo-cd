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

VERSION="v1alpha1"

# Status enum types live in gitops-engine; openapi-gen only reads +enum
# constants from its input packages, so pass these in too.
ENUM_PACKAGES=(
  "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
  "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
)

openapi-gen \
  --go-header-file "${PROJECT_ROOT}/hack/custom-boilerplate.go.txt" \
  --output-pkg "github.com/argoproj/argo-cd/v3/pkg/apis/application/${VERSION}" \
  --output-dir "${PROJECT_ROOT}/pkg/apis/application/${VERSION}" \
  --output-file openapi_generated.go \
  --report-filename "${PROJECT_ROOT}/pkg/apis/api-rules/violation_exceptions.list" \
  "github.com/argoproj/argo-cd/v3/pkg/apis/application/${VERSION}" \
  "${ENUM_PACKAGES[@]}"

# openapi-gen prints default values with %#v, which spells the empty interface
# as interface{}. Rewrite it to any to match the rest of the codebase.
gofmt -r 'interface{} -> any' -w "${PROJECT_ROOT}/pkg/apis/application/${VERSION}/openapi_generated.go"

go build -o ./dist/gen-crd-spec "${PROJECT_ROOT}/hack/gen-crd-spec"
./dist/gen-crd-spec
