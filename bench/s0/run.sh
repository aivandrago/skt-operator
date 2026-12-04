#!/usr/bin/env bash
# S0 control: an idle cluster. No node counter of D2/D3 may move; this guards against false positives.
run_s0() {
  local secs=${S0_SECONDS:-60} sd0 cd0 sq0 sd cd sq rc=0
  log "S0: idle for ${secs}s, watching softnet drops, time_squeeze and conntrack drops"
  sd0=$(softnet_dropped); sq0=$(softnet_squeezed); cd0=$(conntrack_drops)
  sleep "$secs"
  sd=$(( $(softnet_dropped) - sd0 )); sq=$(( $(softnet_squeezed) - sq0 )); cd=$(( $(conntrack_drops) - cd0 ))
  # S0 always checks "nothing happened", whatever the mode.
  verdict s0 control softnet_dropped "$sd" 1 || rc=1
  verdict s0 control conntrack_drops "$cd" 1 || rc=1
  log "S0: time_squeeze moved by $sq (informational: a busy idle node may squeeze)"
  return $rc
}
