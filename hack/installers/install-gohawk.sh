#!/bin/bash
set -eux -o pipefail

# renovate: datasource=go packageName=github.com/kojah/gohawk
GOHAWK_VERSION=0.8.1

GO111MODULE=on go install "github.com/kojah/gohawk@v${GOHAWK_VERSION}"
