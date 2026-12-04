#!/usr/bin/env bash
# Rebuilds internal/bpf/skt_bpfel.o from internal/bpf/skt.bpf.c. The object is committed, so Go builds and
# CI need no clang; run this only after changing the C file.
#
# Needs clang (>= 14), llvm-strip and the libbpf headers (bpf/bpf_helpers.h). Without them, as root, it
# builds in a throwaway Alpine root file system fetched with crane (nothing is installed on the host):
#   sudo CRANE=/path/to/crane hack/bpf-build.sh
set -euo pipefail
cd "$(dirname "$0")/.."
SRC=internal/bpf/skt.bpf.c
OUT=internal/bpf/skt_bpfel.o
FLAGS=(-O2 -g -target bpf -D__TARGET_ARCH_x86 -Wall -Werror)

if command -v clang >/dev/null && echo '#include <bpf/bpf_helpers.h>' | clang -E -x c - >/dev/null 2>&1; then
  clang "${FLAGS[@]}" -c "$SRC" -o "$OUT.tmp"
  llvm-strip -g "$OUT.tmp" -o "$OUT"
  rm -f "$OUT.tmp"
else
  [ "$(id -u)" = 0 ] || { echo "no clang with libbpf headers; rerun as root to build in a throwaway rootfs" >&2; exit 1; }
  CRANE=${CRANE:-crane}
  root=$(mktemp -d)
  trap 'rm -rf "$root"' EXIT
  "$CRANE" export alpine:3.22 - | tar -C "$root" -xf -
  cp /etc/resolv.conf "$root/etc/resolv.conf"
  chroot "$root" /sbin/apk add --no-cache -q clang llvm libbpf-dev linux-headers
  mkdir -p "$root/src"
  cp "$SRC" "$root/src/"
  chroot "$root" clang "${FLAGS[@]}" -c /src/skt.bpf.c -o /src/skt_bpfel.full.o
  chroot "$root" llvm-strip -g /src/skt_bpfel.full.o -o /src/skt_bpfel.o
  cp "$root/src/skt_bpfel.o" "$OUT"
fi
sha256sum "$OUT"
