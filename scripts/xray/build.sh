#!/usr/bin/env bash
# Rebuild an unmodified Xray main package with the reviewed dependency graph.
# This script and its Go module files are also in the corresponding source asset.
set -euo pipefail
export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS='' GOEXPERIMENT='' CGO_ENABLED=0 GOOS=linux GOARM='' GOAMD64=v1 GO386=sse2 GOARM64=v8.0
[[ $# == 2 ]] || { echo "usage: $0 amd64|arm64|386|armv7 OUTPUT_DIR" >&2; exit 2; }
case "$1" in
  amd64|arm64|386) export GOARCH="$1" ;;
  armv7) export GOARCH=arm GOARM=7 ;;
  *) echo "unsupported Xray architecture" >&2; exit 2 ;;
esac
mkdir -p "$2"
out="$(cd "$2" && pwd)"
cd "$(dirname "${BASH_SOURCE[0]}")"
go_bin="${GO_BIN:-go}"
[[ "$("$go_bin" env GOVERSION)" == go1.27.5 ]] || { echo "Xray requires Go 1.27.5" >&2; exit 1; }
"$go_bin" list -mod=readonly -deps github.com/xtls/xray-core/main >/dev/null
"$go_bin" mod verify
source_dir="$("$go_bin" list -mod=readonly -m -f '{{.Dir}}' github.com/xtls/xray-core)"
[[ "$source_dir" == /* && -f "$source_dir/LICENSE" && ! -L "$source_dir/LICENSE" ]]
install -m 0644 "$source_dir/LICENSE" "$out/LICENSE"
"$go_bin" build -mod=readonly -trimpath -buildvcs=false \
  -ldflags='-s -w -buildid= -X github.com/xtls/xray-core/core.build=proxyscene.1' \
  -o "$out/xray" github.com/xtls/xray-core/main
