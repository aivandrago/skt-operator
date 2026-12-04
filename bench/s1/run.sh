#!/usr/bin/env bash
# S1: listen-queue overflows (D1). Symptom: somaxconn 128, 600 concurrent clients without keep-alive.
# Fixed: somaxconn 4096, the same load: the queue is deep enough and ListenOverflows stays at 0.
run_s1() {
  local mode=$1 somax=128 ns=skt-bench-s1 pod before after
  [ "$mode" = fixed ] && somax=4096
  log "S1 ($mode): somaxconn=$somax in the server pod"
  ns_down "$ns"
  apply_tpl "$BENCH_DIR/s1/s1.yaml" SOMAXCONN="$somax" CONC="${S1_CONC:-600}" SECS="${S1_SECS:-30}"
  # The Job starts at once; recreate it after the server is ready so the load meets a listening socket.
  "$KUBECTL" -n "$ns" delete job s1-client --wait=true >/dev/null
  wait_ready "$ns" app=s1-server
  pod=$(pod_name "$ns" app=s1-server)
  before=$(pod_mib "$ns" "$pod" netstat TcpExt ListenOverflows)
  apply_tpl "$BENCH_DIR/s1/s1.yaml" SOMAXCONN="$somax" CONC="${S1_CONC:-600}" SECS="${S1_SECS:-30}"
  wait_job "$ns" s1-client
  "$KUBECTL" -n "$ns" logs job/s1-client | tail -1 >&2
  after=$(pod_mib "$ns" "$pod" netstat TcpExt ListenOverflows)
  local rc=0
  verdict s1 "$mode" ListenOverflows $(( after - before )) "${S1_MIN:-100}" || rc=1
  [ -n "${KEEP:-}" ] || ns_down "$ns"
  return $rc
}
