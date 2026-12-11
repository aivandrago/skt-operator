#!/usr/bin/env bash
# Builds an SKT image as an OCI tarball without a container daemon: a static binary appended to a
# pinned distroless base with crane. Load it on a node with `k3s ctr images import <tar>` or push it
# with `crane push <tar> <ref>`.
#
# Usage: hack/agent-image.sh [out.tar] [tag]
#   agent (default):  binary /skt-agent from ./cmd/agent
#   controller:       BIN=manager PKG=./cmd hack/agent-image.sh bin/skt-controller-image.tar hypersurgery.dev/skt-controller:dev
#   GPU agent:        BIN=skt-gpu-agent PKG=./cmd/gpu-agent BASE=$GLIBC_BASE hack/agent-image.sh \
#                       bin/skt-gpu-agent-image.tar hypersurgery.dev/skt-gpu-agent:dev  (make gpu-agent-image)
#
# BASE defaults to distroless/static. The GPU agent dlopens the driver's libnvidia-ml.so.1 (purego, still
# CGO_ENABLED=0), so its binary is dynamically linked and needs a glibc base: distroless/base.
set -euo pipefail
cd "$(dirname "$0")/.."
BIN=${BIN:-skt-agent}
PKG=${PKG:-./cmd/agent}
OUT=${1:-bin/skt-agent-image.tar}
TAG=${2:-hypersurgery.dev/skt-agent:dev}
BASE=${BASE:-gcr.io/distroless/static-debian12@sha256:6d635b323e6ab633016668144d38e368e2894bd824500369151573225078ee03}
CRANE=${CRANE:-crane}
VERSION=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/root" bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
  -o "$work/root/$BIN" "$PKG"
tar -C "$work/root" --owner=0 --group=0 --numeric-owner --mode=0755 -cf "$work/layer.tar" "$BIN"
"$CRANE" append --platform linux/amd64 -b "$BASE" -f "$work/layer.tar" -t "$TAG" -o "$OUT"
echo "built $TAG ($VERSION) -> $OUT"
