#!/bin/bash

# Generates the UI's API types from the OpenAPI definitions of the Go types.

set -o errexit
set -o nounset
set -o pipefail

PROJECT_ROOT=$(
  cd "$(dirname "$0")/.."
  pwd
)

cd "${PROJECT_ROOT}"
document="$(go run ./hack/ui-models)"
cd ui
pnpm --silent run generate:models <<<"${document}"
