#!/usr/bin/env bash
# Executed by the external Tekton CI in its isolated, pinned toolchain.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

go version
case "${1:-}" in
  go)
    work="$(mktemp -d)"
    trap 'rm -rf "$work"' EXIT
    go mod download
    go mod verify
    CGO_ENABLED=0 go test -count=1 ./...
    go vet ./...
    CGO_ENABLED=1 go test -race -count=1 ./...
    CGO_ENABLED=0 go build -trimpath -o "$work/walter" .
    ;;
  browser)
    : "${CI_REVISION:?missing candidate SHA}" "${CI_BASELINE:?missing baseline SHA}"
    : "${CI_BASE_ROOT:?missing baseline checkout}" "${CI_ARTIFACTS:?missing artifact directory}"
    [[ "$CI_REVISION" =~ ^[0-9a-f]{40}$ ]]
    [[ "$CI_BASELINE" =~ ^[0-9a-f]{40}$ ]]
    test "$(git rev-parse HEAD)" = "$CI_REVISION"
    test "$(git -C "$CI_BASE_ROOT" rev-parse HEAD)" = "$CI_BASELINE"
    export WALTER_BROWSER_EXECUTABLE="$(command -v chromium)"
    test -x "$WALTER_BROWSER_EXECUTABLE"
    "$WALTER_BROWSER_EXECUTABLE" --version
    # CI runs Chromium inside a Kata VM. Never disable Chromium's sandbox
    # for normal local testing; use the documented Go commands instead.
    export WALTER_BROWSER_NO_SANDBOX=1
    go -C tests/browser mod download
    go -C tests/browser mod tidy -diff
    go -C tests/browser mod verify
    go -C tests/browser test ./... -count=1 -v -timeout 6m
    go -C tests/browser vet ./...
    mkdir -p "$CI_ARTIFACTS"
    go -C tests/browser run . capture --out "$CI_ARTIFACTS/candidate" --revision "$CI_REVISION" --base-root "$CI_BASE_ROOT"
    go -C tests/browser run . compare --base "$CI_ARTIFACTS/candidate" --candidate "$CI_ARTIFACTS/candidate" --out "$CI_ARTIFACTS/self-check"
    jq -e --slurpfile m "$CI_ARTIFACTS/candidate/manifest.json" '
      .counts.unchanged == ($m[0].images | length) and
      .counts.changed == 0 and .counts.added == 0 and .counts.removed == 0 and
      .counts["contract-changed"] == 0
    ' "$CI_ARTIFACTS/self-check/summary.json"
    ;;
  *)
    echo 'Usage: bash ci/check.sh go|browser' >&2
    exit 2
    ;;
esac
