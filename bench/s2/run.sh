#!/usr/bin/env bash
# S2: conntrack table full (D2). The node table is shrunk for the run so the symptom is cheap to
# reproduce on a lab VM; the operator's knob is the same (nf_conntrack_max, hash size, timeouts).
#   symptom: nf_conntrack_max 4096   fixed: nf_conntrack_max 262144
# Every connection leaves a TIME_WAIT entry for 120 s: 4096 entries fill in seconds at the client's rate.
run_s2() {
  local mode=$1 max=4096 ns=skt-bench-s2 n=${S2_SERVICES:-200} before after i ips
  [ "$mode" = fixed ] && max=262144
  log "S2 ($mode): $n Services, node nf_conntrack_max=$max"
  ns_down "$ns"
  apply_tpl "$BENCH_DIR/s2/s2.yaml"
  for i in $(seq 0 $(( n - 1 ))); do
    printf -- '---\napiVersion: v1\nkind: Service\nmetadata: {name: svc-%d, namespace: %s}\nspec: {selector: {app: s2-backend}, ports: [{port: 8080}]}\n' "$i" "$ns"
  done | "$KUBECTL" apply -f - >/dev/null
  ips=$("$KUBECTL" -n "$ns" get svc -o jsonpath='{range .items[*]}{.spec.clusterIP}{" "}{end}')
  "$KUBECTL" -n "$ns" create configmap targets --from-literal=ips="$ips" >/dev/null
  wait_ready "$ns" app=s2-backend
  sleep "${S2_SETTLE:-10}"   # let kube-proxy program the Services
  local secs=${S2_SECS:-60}
  apply_tpl "$BENCH_DIR/s2/client-job.yaml" CONC="${S2_CONC:-200}" SECS="$secs"
  wait_ready "$ns" job-name=s2-client
  # Shrink the table only once the client runs, and make no API calls while it is full: kubectl
  # itself would be dropped. Wait out most of the load, read, restore, then talk to the API again.
  before=$(conntrack_drops)
  sysctl_tmp net.netfilter.nf_conntrack_max "$max"
  sleep $(( secs - 15 ))
  after=$(conntrack_drops)
  log "S2: conntrack count $(cat /proc/sys/net/netfilter/nf_conntrack_count) of $(cat /proc/sys/net/netfilter/nf_conntrack_max)"
  sysctl_restore_all
  wait_job "$ns" s2-client 300s
  "$KUBECTL" -n "$ns" logs job/s2-client | tail -1 >&2
  local rc=0
  verdict s2 "$mode" conntrack_drops $(( after - before )) "${S2_MIN:-100}" || rc=1
  [ -n "${KEEP:-}" ] || ns_down "$ns"
  return $rc
}
