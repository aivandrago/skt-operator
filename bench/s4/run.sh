#!/usr/bin/env bash
# S4: high BDP with loss (D5 socket memory, D6 retransmits).
#   symptom: node tcp_mem pressure threshold lowered to 2 MiB; netem 80 ms, 1% loss
#   fixed:   node tcp_mem as found (the operator would raise it, never lower it); the same path.
# Loss on the path keeps retransmits in both modes: in fixed mode they are reported, not judged.
# (The operator's answer to D6 is the congestion control, which is an experiment, not a lab switch.)
run_s4() {
  local mode=$1 ns=skt-bench-s4 cli srv r0 o0 r1 o1 mp0 mp1 ms0 ms1 rc=0 retr out pct
  log "S4 ($mode): netem ${S4_DELAY:-80ms} loss ${S4_LOSS:-1%}, bulk TCP for ${S4_SECS:-30}s"
  ns_down "$ns"
  apply_tpl "$BENCH_DIR/s4/s4.yaml" NETSHOOT="$NETSHOOT" DELAY="${S4_DELAY:-80ms}" LOSS="${S4_LOSS:-1%}"
  wait_ready "$ns" app=s4-sink
  wait_ready "$ns" app=s4-client
  cli=$(pod_name "$ns" app=s4-client); srv=$(pod_name "$ns" app=s4-sink)
  wait_tcp "$ns" "$cli" s4-sink 5201
  # 512 pages = 2 MiB before pressure; the hard limit stays high so the node's own traffic is safe.
  [ "$mode" = fixed ] || sysctl_tmp net.ipv4.tcp_mem "256 512 262144"
  r0=$(pod_mib "$ns" "$cli" snmp Tcp RetransSegs); o0=$(pod_mib "$ns" "$cli" snmp Tcp OutSegs)
  mp0=$(pod_mib "$ns" "$cli" netstat TcpExt TCPMemoryPressures); ms0=$(pod_mib "$ns" "$srv" netstat TcpExt TCPMemoryPressures)
  "$KUBECTL" -n "$ns" exec "$cli" -- iperf3 -c s4-sink -t "${S4_SECS:-30}" -P "${S4_STREAMS:-4}" \
    | grep -E 'SUM.*sender|sender' | tail -1 >&2 || true
  r1=$(pod_mib "$ns" "$cli" snmp Tcp RetransSegs); o1=$(pod_mib "$ns" "$cli" snmp Tcp OutSegs)
  mp1=$(pod_mib "$ns" "$cli" netstat TcpExt TCPMemoryPressures); ms1=$(pod_mib "$ns" "$srv" netstat TcpExt TCPMemoryPressures)
  sysctl_restore_all
  retr=$(( r1 - r0 )); out=$(( o1 - o0 ))
  pct=$(awk -v r="$retr" -v o="$out" 'BEGIN {printf "%.2f", (o ? 100 * r / o : 0)}')
  log "S4: retransmits $retr of $out segments = ${pct}%"
  # Retransmit share in hundredths of a percent, so the integer verdict can compare it.
  if [ "$mode" = fixed ]; then
    log "S4: retransmits are informational in fixed mode (loss is on the path)"
  else
    verdict s4 "$mode" retransmit_pct_x100 "$(awk -v p="$pct" 'BEGIN {printf "%d", p * 100}')" "${S4_MIN_PCT_X100:-50}" || rc=1
  fi
  verdict s4 "$mode" TCPMemoryPressures $(( (mp1 - mp0) + (ms1 - ms0) )) "${S4_MIN_PRESSURE:-1}" || rc=1
  [ -n "${KEEP:-}" ] || ns_down "$ns"
  return $rc
}
