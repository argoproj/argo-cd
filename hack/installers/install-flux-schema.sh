#!/bin/bash
set -eux -o pipefail

# renovate: datasource=go packageName=github.com/fluxcd/flux-schema
FLUX_SCHEMA_VERSION=0.18.1

GO111MODULE=on go install "github.com/fluxcd/flux-schema/cmd/flux-schema@v${FLUX_SCHEMA_VERSION}"
