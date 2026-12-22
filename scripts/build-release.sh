#!/usr/bin/env bash
# Builds everything a release contains into dist/. Usage: scripts/build-release.sh 1.2.3
set -euo pipefail
v=$1
cd "$(dirname "$0")/.."
export CGO_ENABLED=0
rm -rf dist && mkdir dist
pids=()
for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os=${t%/*} arch=${t#*/} ext=
  [ "$os" = windows ] && ext=.exe
  GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X oops/internal/oops.version=$v" -o "dist/oops-$os-$arch$ext" . &
  pids+=($!)
done
for p in "${pids[@]}"; do wait "$p"; done
go run ./tools/bundle "$v" dist
cd dist && sha256sum oops-* oops.mcpb > SHA256SUMS
