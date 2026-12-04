#!/usr/bin/env bash
# Usage: sudo ./run.sh <s0|s1|s2|s3|s4|all> [--fixed]
#   Default mode reproduces the scenario's symptom and passes when the counter moves.
#   --fixed runs the same load with the parameter the operator would choose and passes when it does not.
# Every node setting the scenario touches is restored on exit, also on Ctrl-C.
set -euo pipefail
. "$(dirname "$0")/lib.sh"

[ "$(id -u)" = 0 ] || die "run as root on the lab node (node sysctls and /proc counters)"
mode=symptom
[ "${2:-}" = --fixed ] && mode=fixed
trap sysctl_restore_all EXIT INT TERM

case "${1:-}" in
  s0|s1|s2|s3|s4) . "$BENCH_DIR/$1/run.sh"; "run_$1" "$mode" ;;
  all)
    rc=0
    for s in s0 s1 s2 s3 s4; do
      . "$BENCH_DIR/$s/run.sh"
      "run_$s" "$mode" || rc=1
      sysctl_restore_all
    done
    exit $rc ;;
  *) sed -n '2,5p' "$0"; exit 2 ;;
esac
