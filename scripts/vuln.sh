#!/usr/bin/env bash
# Runs govulncheck, given as $1, against upstream golang.org/x/crypto: it cannot tell the version of a local copy.
set -euo pipefail

cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp go.mod go.sum "$work/"
go mod edit -dropreplace golang.org/x/crypto -replace "github.com/Code-Hex/vz/v3=$PWD/third_party/vz" "$work/go.mod"
GOBIN="$work" go install "$1"
GOFLAGS="-tags=ts_omit_debug,ts_omit_peerapiserver -mod=mod -modfile=$work/go.mod" "$work/govulncheck" ./...
