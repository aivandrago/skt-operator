#!/usr/bin/env bash
# M1 exit check, second half: zero false positives on an idle cluster over 24 h.
# Start: restart the agent on an idle cluster (no bench running), so its counters begin at zero:
#   sudo ./idle-check.sh start
# Check (any time; PASS needs ≥ 24 h of agent uptime and 0 activations of any detector):
#   sudo ./idle-check.sh
set -euo pipefail
export KUBECONFIG=${KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}
if [[ ${1:-} == start ]]; then
  if kubectl get ns -o name | grep -q '^namespace/skt-bench-'; then
    echo "a bench namespace exists: the cluster is not idle" >&2
    exit 1
  fi
  kubectl -n skt-system rollout restart ds/skt-agent
  kubectl -n skt-system rollout status ds/skt-agent --timeout=120s
  echo "agent restarted at $(date -u +%FT%TZ); check again in 24 h"
  exit 0
fi
need=${IDLE_HOURS:-24}
kubectl skt report -o json | jq -r --argjson need "$need" '
  .[] |
  ((now - (.started | sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601)) / 3600) as $h |
  ([.activations[]] | add) as $act |
  "\(.node): uptime \($h * 10 | floor / 10) h, activations \(.activations), errors \(.errors // {})",
  (if $act > 0 then "IDLE \(.node) FAIL \($act) activation(s)"
   elif $h < $need then "IDLE \(.node) PENDING \($h * 10 | floor / 10) h of \($need) h, 0 activations so far"
   else "IDLE \(.node) PASS \($h | floor) h, 0 activations" end)'
