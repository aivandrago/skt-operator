#!/usr/bin/env bash
# S3: softnet backlog drops (D3) at line rate on one queue.
# A veth hands a packet to the stack on the sending CPU and processes it at once, so a plain pod-to-pod
# flood never fills a backlog. A NIC with one receive queue, or RPS steering a device to one CPU,
# does: every packet lands in that CPU's input backlog, bounded by net.core.netdev_max_backlog.
# The lab reproduces the single queue with RPS on the flood's host-side veth, steered to the last CPU.
#   symptom: netdev_max_backlog 16      fixed: 30000 (the same flood, the same single queue)
run_s3() {
  local mode=$1 backlog=16 ns=skt-bench-s3 pod veth mask before after sq0 sq1
  [ "$mode" = fixed ] && backlog=30000
  log "S3 ($mode): node netdev_max_backlog=$backlog, UDP 64-byte flood into one CPU's backlog"
  ns_down "$ns"
  apply_tpl "$BENCH_DIR/s3/s3.yaml" NETSHOOT="$NETSHOOT"
  apply_tpl "$BENCH_DIR/s3/client-job.yaml" NETSHOOT="$NETSHOOT"
  wait_ready "$ns" app=s3-sink
  wait_ready "$ns" app=s3-flood
  pod=$(pod_name "$ns" app=s3-flood)
  wait_tcp "$ns" "$pod" s3-sink 5201
  veth=$(host_veth "$ns" "$pod")
  [ -n "$veth" ] || die "S3: host veth of $pod not found"
  mask=$(printf '%x' $(( 1 << ($(nproc) - 1) )))
  knob_tmp "/sys/class/net/$veth/queues/rx-0/rps_cpus" "$mask"
  sysctl_tmp net.core.netdev_max_backlog "$backlog"
  before=$(softnet_dropped); sq0=$(softnet_squeezed)
  "$KUBECTL" -n "$ns" exec "$pod" -- iperf3 -c s3-sink -u -b 0 -l 64 -P "${S3_STREAMS:-4}" -t "${S3_SECS:-30}" \
    | grep -E 'SUM.*receiver|receiver' | tail -1 >&2 || true
  after=$(softnet_dropped); sq1=$(softnet_squeezed)
  sysctl_restore_all
  log "S3: time_squeeze +$(( sq1 - sq0 ))"
  local rc=0
  verdict s3 "$mode" softnet_dropped $(( after - before )) "${S3_MIN:-1000}" || rc=1
  [ -n "${KEEP:-}" ] || ns_down "$ns"
  return $rc
}
