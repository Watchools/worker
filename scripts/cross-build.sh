#!/usr/bin/env bash
# Cross-compile the worker into dist/. CGO is off, so every target is one
# static binary with no toolchain on the target.
#
#   scripts/cross-build.sh                 all targets
#   scripts/cross-build.sh darwin/arm64    only the named os/arch targets
#
# VERSION overrides the stamped version (default: git describe, else "dev").
set -euo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "$repo"

# os/arch[/goarm]
targets=(
  "darwin/arm64"
  "darwin/amd64"
  "linux/amd64"
  "linux/arm64"
  "linux/arm/7"
  "windows/amd64"
)

version="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
module="github.com/watchools/worker"
ldflags="-s -w -X ${module}/internal/version.Version=${version}"

wanted=("$@")

selected() {
  local target="$1" want

  if [ "${#wanted[@]}" -eq 0 ]; then
    return 0
  fi

  for want in "${wanted[@]}"; do
    if [ "$want" = "$target" ]; then
      return 0
    fi
  done

  return 1
}

# Refuse an unknown target name rather than building nothing for it.
for want in ${wanted[@]+"${wanted[@]}"}; do
  known=0
  for target in "${targets[@]}"; do
    IFS=/ read -r os arch _ <<<"$target"
    if [ "$want" = "$os/$arch" ]; then
      known=1
    fi
  done

  if [ "$known" -eq 0 ]; then
    echo "unknown target: $want" >&2
    exit 2
  fi
done

mkdir -p dist

for target in "${targets[@]}"; do
  IFS=/ read -r os arch goarm <<<"$target"

  if ! selected "$os/$arch"; then
    continue
  fi

  name="watchools-worker-${os}-${arch}"
  if [ -n "$goarm" ]; then
    name="watchools-worker-${os}-armv${goarm}"
  fi
  if [ "$os" = "windows" ]; then
    name="${name}.exe"
  fi

  echo "build ${os}/${arch}${goarm:+ (GOARM=$goarm)} -> dist/${name}" >&2
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" GOARM="$goarm" \
    go build -trimpath -ldflags "$ldflags" -o "dist/${name}" ./cmd/watchools-worker
done
