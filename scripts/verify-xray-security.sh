#!/usr/bin/env bash
# Scan the exact versioned source packages of the digest-bound Xray binary.
# govulncheck v1.6.0 cannot recover inline symbols from stripped ELF and falls back
# to every advisory in its modules. Use all imported source packages instead of
# an advisory allowlist; any affected imported package fails the release.
set -euo pipefail
umask 077
export LC_ALL=C GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=''

readonly XRAY_COMMIT="676eaf66f8f05d4d558ee7a74b4736623d3feeb9"
readonly XRAY_MODULE_VERSION="v1.260327.1-0.20261109052709-676eaf66f8f0"
readonly XRAY_MODULE_SUM="h1:p2uoadP+ulClbJ9dn+QioF2SfBqRly6VoKJosHqwcRo="
readonly XRAY_GO_VERSION="go1.27.5"
readonly GOVULNCHECK_VERSION="v1.6.0"

fail() { printf 'Xray security verification failed: %s\n' "$*" >&2; exit 1; }
[[ $# -eq 1 ]] || fail "usage: $0 VERIFIED_XRAY_BINARY"
binary="$1"
[[ -f "$binary" && ! -L "$binary" ]] || fail "binary must be a regular non-symlink file"
for tool in go jq awk sort cmp mkdir mktemp sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || fail "missing tool: $tool"
done
[[ "$(go env GOVERSION)" == "$XRAY_GO_VERSION" ]] \
  || fail "use the exact Xray compiler $XRAY_GO_VERSION; automatic toolchain switching is disabled"

work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
go version -m "$binary" > "$work/buildinfo.txt"
[[ "$(awk 'NR == 1 {print $NF}' "$work/buildinfo.txt")" == "$XRAY_GO_VERSION" ]] \
  || fail "binary compiler differs from $XRAY_GO_VERSION"
[[ "$(awk -F '\t' '$2 == "path" {print $3}' "$work/buildinfo.txt")" == github.com/xtls/xray-core/main ]] \
  || fail "binary main package is not Xray"
goos="$(awk -F '\t' '$2 == "build" && $3 ~ /^GOOS=/ {sub(/^GOOS=/, "", $3); print $3}' "$work/buildinfo.txt")"
goarch="$(awk -F '\t' '$2 == "build" && $3 ~ /^GOARCH=/ {sub(/^GOARCH=/, "", $3); print $3}' "$work/buildinfo.txt")"
[[ "$goos" == linux ]] || fail "only pinned Linux binaries are supported"
goarm=""
case "$goarch" in
  amd64) expected_sha=3316b3ef9d6b91e97f38f0c095350810c2a49a9d645dcd2d7c859e76f155b885 ;;
  arm64) expected_sha=14387772202596ba1aa1c815687becd8caf9d1d03bd8bd0d4104099101e9acc0 ;;
  386) expected_sha=90b9b570bb3ef06aa0b7cfdf38664f7b7a4add0158dd0f37f0f3f1a61a68b58d ;;
  arm) expected_sha=b315364b03e2ca2681707bd4a7e7526332dcb2fef799a276398883c469547ba3; goarm=7 ;;
  *) fail "unsupported binary architecture: $goarch" ;;
esac
[[ "$(sha256sum "$binary" | awk '{print $1}')" == "$expected_sha" ]] \
  || fail "binary digest differs from the reviewed proxyscene build"

metadata="$(go mod download -json "github.com/xtls/xray-core@$XRAY_COMMIT")" \
  || fail "cannot obtain exact corresponding source"
jq -e --arg version "$XRAY_MODULE_VERSION" --arg sum "$XRAY_MODULE_SUM" --arg commit "$XRAY_COMMIT" '
  .Path == "github.com/xtls/xray-core" and .Version == $version and .Sum == $sum and
  .Origin.Hash == $commit and (.Error == null or .Error == "")
' <<< "$metadata" >/dev/null || fail "source identity, module sum, or commit mismatch"
source_dir="$(jq -er '.Dir' <<< "$metadata")"
[[ -d "$source_dir" && ! -L "$source_dir" ]] || fail "unsafe source directory"
mkdir "$work/source"
# Keep Xray as a versioned dependency: govulncheck skips advisories for an
# unversioned main module. This also lets go mod verify hash Xray itself.
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cp -- "$script_dir/xray/go.mod" "$script_dir/xray/go.sum" "$work/source/"
# go mod download trusts an existing extracted directory and cached ziphash.
# Recompute both ZIP and directory contents before loading any cached source.
go -C "$work/source" mod verify || fail "cached Xray source content mismatch"

# Re-resolve the exact build's complete imported-module set, including module
# checksums. An updated source graph must never stand in for an older binary.
awk -F '\t' '$2 == "dep" {print $3 "\t" $4 "\t" $5}' "$work/buildinfo.txt" \
  | sort -u > "$work/binary-dependencies.tsv"
[[ "$(wc -l < "$work/binary-dependencies.tsv")" -eq 45 ]] || fail "unexpected binary dependency count"
{ cat "$work/binary-dependencies.tsv"; printf '%s\t%s\t%s\n' github.com/xtls/xray-core "$XRAY_MODULE_VERSION" "$XRAY_MODULE_SUM"; } \
  | sort -u > "$work/expected-source-dependencies.tsv"
CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" GOARM="$goarm" GOFLAGS=-mod=readonly \
  go -C "$work/source" list -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}{{.Sum}}{{end}}{{end}}' github.com/xtls/xray-core/main \
  | awk 'NF' | sort -u > "$work/source-dependencies.tsv"
cmp -- "$work/expected-source-dependencies.tsv" "$work/source-dependencies.tsv" \
  || fail "source dependencies differ from the redistributed binary"
# The graph load may have downloaded additional packages. Verify every selected
# module's actual directory and ZIP against its checksum before analysis.
go -C "$work/source" mod verify || fail "cached dependency source content mismatch"

# Build the analyzer with the same Go language version it must type-check.
# Keep the analyzer native even when the scanned source targets another arch.
GOFLAGS='' GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)" GOARM='' \
  GOBIN="$work/tools" go install "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION"
printf 'Conservative stripped-binary advisory inventory (module precision):\n'
binary_status=0
"$work/tools/govulncheck" -mode=binary "$binary" || binary_status=$?
[[ "$binary_status" -eq 0 || "$binary_status" -eq 3 ]] \
  || fail "binary inventory failed with exit $binary_status"
printf 'Authoritative matching-source check: every imported package, no advisory exceptions.\n'
CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" GOARM="$goarm" GOFLAGS=-mod=readonly \
  "$work/tools/govulncheck" -C "$work/source" -scan=package github.com/xtls/xray-core/main
printf 'Xray exact-source imported-package security check passed: %s/%s\n' "$goos" "$goarch"
