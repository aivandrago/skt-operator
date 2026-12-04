#!/usr/bin/env bash
# Shared helpers for the bench scenarios. Runs as root on the lab node (k3s, single node):
# node counters are read from the host's /proc, pod counters with kubectl exec in the pod's netns.
set -euo pipefail

KUBECTL=${KUBECTL:-kubectl}
# Load generators and network tools (iperf3, tc). Pin a digest here when the lab is fixed.
NETSHOOT=${NETSHOOT:-nicolaka/netshoot:v0.13}
BENCH_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
STATE_DIR=${STATE_DIR:-/run/skt-bench}
mkdir -p "$STATE_DIR"

log() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 2; }

# ---- node sysctls, changed for one scenario and always restored -------------------------------
# sysctl_tmp KEY VALUE: remember the original once, then write. sysctl_restore_all puts them back.
sysctl_path() { printf '/proc/sys/%s' "${1//./\/}"; }
sysctl_get() { tr -s '\t ' ' ' <"$(sysctl_path "$1")"; }
# knob_tmp PATH VALUE: the same for any /proc or /sys file (RPS masks today, ring sizes later).
knob_key() { printf '%s' "$1" | tr '/' '%'; }
knob_tmp() {
  local path=$1 val=$2 f
  f="$STATE_DIR/orig.$(knob_key "$path")"
  [ -f "$f" ] || cat "$path" >"$f"
  printf '%s' "$val" >"$path"
  log "node $path: $(tr -s '\t ' ' ' <"$f") -> $(tr -s '\t ' ' ' <"$path")"
}
sysctl_tmp() { knob_tmp "$(sysctl_path "$1")" "$2"; }
sysctl_restore_all() {
  local f path
  for f in "$STATE_DIR"/orig.*; do
    [ -e "$f" ] || continue
    path=$(printf '%s' "${f##*/orig.}" | tr '%' '/')
    if [ -e "$path" ]; then
      cat "$f" >"$path"
      log "node $path restored: $(tr -s '\t ' ' ' <"$path")"
    else
      log "node $path is gone with its pod: nothing to restore"
    fi
    rm -f "$f"
  done
}

# host_veth NS POD: the root-namespace end of the pod's eth0.
host_veth() {
  local idx
  idx=$("$KUBECTL" -n "$1" exec "$2" -- cat /sys/class/net/eth0/iflink)
  ip -o link | awk -F': ' -v i="$idx" '$1 == i {sub(/@.*/, "", $2); print $2}'
}

# ---- node counters ------------------------------------------------------------------------------
# softnet_stat: one row per CPU, hex; column 2 = dropped (backlog full), column 3 = time_squeeze.
softnet_dropped() { awk '{s += strtonum("0x" $2)} END {print s+0}' /proc/net/softnet_stat; }
softnet_squeezed() { awk '{s += strtonum("0x" $3)} END {print s+0}' /proc/net/softnet_stat; }

# nf_conntrack stats: header names the columns, rows are per CPU in hex. Sum the named columns.
conntrack_stat() {
  awk -v want="$1" 'NR == 1 {for (i = 1; i <= NF; i++) if ($i == want) c = i; next}
       c {s += strtonum("0x" $c)} END {print s+0}' /proc/net/stat/nf_conntrack
}
conntrack_drops() { echo $(( $(conntrack_stat drop) + $(conntrack_stat insert_failed) + $(conntrack_stat early_drop) )); }

# ---- pod counters (the pod's own network namespace) ---------------------------------------------
# pod_mib NS POD FILE GROUP FIELD: a counter from /proc/net/netstat or /proc/net/snmp ("TcpExt" "ListenOverflows").
pod_mib() {
  "$KUBECTL" -n "$1" exec "$2" -- cat "/proc/net/$3" | awk -v g="$4:" -v f="$5" '
    $1 == g && !h {for (i = 2; i <= NF; i++) if ($i == f) c = i; h = 1; next}
    $1 == g && h {print (c ? $c : 0); exit}'
}

# ---- namespaces and manifests -------------------------------------------------------------------
# apply_tpl FILE KEY=VALUE...: substitute @KEY@ placeholders and apply.
apply_tpl() {
  local f=$1; shift
  local s
  s=$(cat "$f")
  for kv in "$@"; do s=${s//@${kv%%=*}@/${kv#*=}}; done
  printf '%s\n' "$s" | "$KUBECTL" apply -f - >/dev/null
}
ns_down() { "$KUBECTL" delete namespace "$1" --ignore-not-found --wait=true >/dev/null 2>&1 || true; }
# wait_ready NS SELECTOR [TIMEOUT]: kubectl wait fails at once while no pod exists yet, so wait for one first.
wait_ready() {
  local i
  for i in $(seq 1 90); do
    [ -n "$("$KUBECTL" -n "$1" get pod -l "$2" -o name 2>/dev/null)" ] && break
    sleep 2
  done
  "$KUBECTL" -n "$1" wait --for=condition=Ready pod -l "$2" --timeout="${3:-300s}" >/dev/null
}
wait_job() { "$KUBECTL" -n "$1" wait --for=condition=Complete "job/$2" --timeout="${3:-300s}" >/dev/null \
  || { "$KUBECTL" -n "$1" logs "job/$2" --tail=30 >&2 || true; die "job $2 did not complete"; }; }
# wait_tcp NS POD HOST PORT: until HOST:PORT answers from inside POD. A Ready pod behind a new Service
# is not enough: kube-proxy may not have programmed the Service yet. Call it before touching node knobs.
wait_tcp() {
  local i
  for i in $(seq 1 60); do
    "$KUBECTL" -n "$1" exec "$2" -- nc -z -w 2 "$3" "$4" >/dev/null 2>&1 && return 0
    sleep 2
  done
  die "$3:$4 does not answer from $2"
}
pod_name() { "$KUBECTL" -n "$1" get pod -l "$2" -o jsonpath='{.items[0].metadata.name}'; }

# ---- verdict ------------------------------------------------------------------------------------
# verdict SCENARIO MODE NAME DELTA MIN: in "symptom" mode PASS when DELTA >= MIN, in "fixed" mode PASS when DELTA < MIN.
verdict() {
  local sc=$1 mode=$2 name=$3 delta=$4 min=$5 ok
  if [ "$mode" = fixed ] || [ "$mode" = control ]; then [ "$delta" -lt "$min" ] && ok=PASS || ok=FAIL
  else [ "$delta" -ge "$min" ] && ok=PASS || ok=FAIL; fi
  printf 'RESULT %s %s %s %s delta=%s threshold=%s\n' "$sc" "$mode" "$ok" "$name" "$delta" "$min"
  [ "$ok" = PASS ]
}
