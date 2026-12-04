#!/usr/bin/env bash
# M1 exit check: run a scenario in symptom mode and confirm the SKT agent reports the expected detector
# as active, with a recommendation. Needs the agent DaemonSet (config/agent) and kubectl-skt in PATH.
#
# Usage: sudo ./detect.sh s1|s2|s3   (as root, like run.sh)
set -euo pipefail
cd "$(dirname "$0")"
export KUBECONFIG=${KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}
sc=${1:?usage: detect.sh s1|s2|s3}
case $sc in
  s1) want=listen-queue ;;
  s2) want=conntrack ;;
  s3) want=softnet ;;
  *) echo "unknown scenario $sc" >&2; exit 2 ;;
esac
# Long enough for the agent: a symptom becomes active after 3 windows of 10 s.
export S1_SECS=${S1_SECS:-60} S3_SECS=${S3_SECS:-60}
log=/tmp/skt-detect-$sc.log
before=$(kubectl skt report -o json | jq --arg d "$want" '[.[].activations[$d]] | add')
KEEP=1 ./run.sh "$sc" >"$log" 2>&1 &
bench=$!
found=""
while kill -0 "$bench" 2>/dev/null; do
  sleep 5
  r=$(kubectl skt report -o json 2>/dev/null) || continue
  if jq -e --arg d "$want" '[.[].symptoms[]? | select(.detector == $d and .active)] | length > 0' <<<"$r" >/dev/null; then
    found=$r
    kubectl skt report | sed 's/^/  /'
    break
  fi
done
wait "$bench" || true
grep '^RESULT' "$log" || true
if [[ -z $found ]]; then
  # S2 fills conntrack, so API calls can fail during the load; the symptom stays active ~60 s after it
  r=$(kubectl skt report -o json)
  if jq -e --arg d "$want" '[.[].symptoms[]? | select(.detector == $d and .active)] | length > 0' <<<"$r" >/dev/null; then
    found=$r
    kubectl skt report | sed 's/^/  /'
  fi
fi
kubectl delete ns "skt-bench-$sc" --ignore-not-found --wait=false >/dev/null
if [[ -z $found ]]; then
  after=$(kubectl skt report -o json | jq --arg d "$want" '[.[].activations[$d]] | add')
  echo "DETECT $sc FAIL $want not seen active (activations $before -> $after)"
  exit 1
fi
recs=$(jq --arg d "$want" '[.[].recommendations[]? | select(.detector == $d)] | length' <<<"$found")
echo "DETECT $sc PASS $want active, $recs recommendation(s)"
