#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
export CGO_ENABLED=1 GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off

go test -count=1 -mod=vendor -tags yesi_update_test -timeout=45s ./cmd/yesi ./internal/store
(cd examples/notes && go test -count=1 -mod=vendor -timeout=45s ./...)
