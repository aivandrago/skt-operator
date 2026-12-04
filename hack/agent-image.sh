#!/usr/bin/env bash
# Builds the skt-agent image as an OCI tarball without a container daemon: a static binary appended
# to a pinned distroless base with crane. Load it on a node with `k3s ctr images import <tar>` or
# push it with `crane push <tar> <ref>`.
#
# Usage: hack/agent-image.sh [out.tar] [tag]
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:-bin/skt-agent-image.tar}
TAG=${2:-hypersurgery.dev/skt-agent:dev}
BASE=gcr.io/distroless/static-debian12@sha256:6d635b323e6ab633016668144d38e368e2894bd824500369151573225078ee03
CRANE=${CRANE:-crane}
VERSION=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/root" bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
  -o "$work/root/skt-agent" ./cmd/agent
tar -C "$work/root" --owner=0 --group=0 --numeric-owner --mode=0755 -cf "$work/layer.tar" skt-agent
"$CRANE" append --platform linux/amd64 -b "$BASE" -f "$work/layer.tar" -t "$TAG" -o "$OUT"
echo "built $TAG ($VERSION) -> $OUT"
