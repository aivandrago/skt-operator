# SKT Operator (System Kernel Tuning) — Specification v0.2

Status: draft, 2026-12-04. Measurement method: [measurement.md](measurement.md).
Repository `skt-operator`; API group `skt.hypersurgery.dev`; product page https://hypersurgery.dev/skt-operator/.

Changes since v0.1: the operator tunes **kernel parameters**, not only `net.*` sysctls. A parameter has a
**backend** (`sysctl`, `sysfs`, `ethtool`, `irq`) (§5). The parameter catalogue is split into tiers (§7):
A is applied at runtime with rollback, B is recommend-only, C is never touched. The detectors grow in three
releases (§10). There is a new section on parameter owners and conflicts (§11), and the denylist now
covers kubelet-managed keys (§12).

## 1. Problem

Linux defaults fit a general-purpose host. Kubernetes nodes under real load regularly hit kernel limits,
and the symptom is tail latency, retries or a stuck component, not a clear error:

- **network**: listen-queue overflows, conntrack table drops, softnet backlog drops, ephemeral-port
  exhaustion, socket memory pressure;
- **memory and files**: writeback stalls from dirty pages, atomic allocation failures on busy NICs,
  inotify watches running out, `mmap` limits, PID exhaustion;
- **devices**: NIC ring overruns, all interrupts on one CPU, the wrong block-device scheduler.

Teams rarely notice the cause: the counters sit in `/proc`, `/sys` and `ethtool -S`, and nobody watches
them. When teams do tune, they copy a list of settings from a blog post into a privileged DaemonSet, with
no measurement and no rollback.

## 2. Goals

- G1. **Detect**: on every node and in every pod network namespace, show which kernel limit is being hit,
  how often, and on which workload.
- G2. **Recommend**: for each detected symptom, propose a concrete parameter change with a bounded,
  documented safe range and the reason.
- G3. **Apply safely** (tier A only): roll changes out `observe → canary → rollout`, with automatic
  rollback driven by kernel symptoms and workload SLOs.
- G4. **Prove**: every change is an experiment with a statistically backed verdict
  (`improved | neutral | regressed | inconclusive`), visible in a CR status, Prometheus and Grafana.
- G5. **Be boring in production**: restoring the original values must always be possible, and if the
  operator fails it must leave nodes in a known state.
- G6. **Respect owners**: never fight another component that manages a parameter (kubelet, CNI,
  irqbalance, TuneD, the node image); report the conflict instead.

### Success metrics (product)
- Lab: on each reference scenario with a planted bottleneck, p99 latency improves by ≥ 10% with a 95% CI
  that excludes 0, and no scenario regresses.
- Production pilot: ≥ 1 real symptom found on ≥ 50% of pilot clusters; zero incidents caused by the
  operator; rollback works in ≤ 60 s.

## 3. Non-goals

- No blind "performance profile" pushed without a detected symptom.
- No ML or black-box optimisation in production (rules only; Bayesian search may come later, lab only).
- **No writes to tier B or C parameters** (§7): no kernel boot parameters, no CPU isolation, no boot-time
  hugepages, no module reloads, nothing that weakens security. Tier B appears in reports only.
- No application-level tuning (JVM, Go GC, connection pools), although symptoms may be reported for them.
- No Kubernetes resource tuning (requests/limits, cgroup quotas): that is the scheduler's and the team's job.
- No support for Windows nodes.

## 4. Users

- **Platform / SRE engineer**: installs it, defines policies, approves rollouts.
- **Service owner**: reads "your pods hit listen-queue overflows; fix proposed" reports.
- **Security reviewer**: needs a clear privilege model, the tier C list and an audit trail.

## 5. Tuning surfaces: parameters and backends

A **parameter** is `<backend>:<key>`. Each backend implements the same five operations, so snapshot,
rollback and verdicts work the same way for all of them.

| Backend | Key examples | Read / apply | Revert | Survives reboot? | Typical owners to detect |
|---|---|---|---|---|---|
| `sysctl` | `sysctl:net.core.somaxconn`, `sysctl:vm.dirty_background_bytes`, `sysctl:fs.inotify.max_user_watches` | `/proc/sys` in the host or a pod netns | write the snapshot value | no: re-applied by the agent | kubelet, CNI, `/etc/sysctl.d` of the node image, TuneD |
| `sysfs` | `sysfs:kernel/mm/transparent_hugepage/enabled`, `sysfs:block/nvme0n1/queue/scheduler`, `sysfs:class/net/eth0/queues/rx-0/rps_cpus` | `/sys` (host mount) | write the snapshot value | no | udev rules, TuneD, the node image |
| `ethtool` | `ethtool:eth0/rings/rx`, `ethtool:eth0/coalesce/rx-usecs`, `ethtool:eth0/channels/combined` | netlink ethtool (`ETHTOOL_MSG_*`) | set the snapshot value | no | cloud-init, NetworkManager/systemd-networkd, the driver |
| `irq` | `irq:eth0-TxRx-3/affinity` | `/proc/irq/<n>/smp_affinity_list` | write the snapshot mask | no | **irqbalance**, TuneD |
| `cpufreq` (read-only) | governor, C-states, frequency | `/sys/devices/system/cpu` | — | — | report only (tier B) |

Rules for every backend:
- **Per-device keys** (NIC, queue, disk, IRQ) are resolved on each node. A policy names devices by role
  (`nic: primary`, `disk: data`), not by name; the agent maps roles to devices and records the mapping in
  `NodeTuningState`.
- Some writes reset state: changing NIC rings or channels can drop the link for a moment on some drivers.
  The capability map marks such keys `disruptive`. A disruptive key is applied only in a maintenance window
  that the policy defines, and the node is cordoned and drained first when `drain: true`.

## 6. Scopes

Most `net.*` sysctls are **per network namespace**: a pod with its own netns does **not** see the host's
values, so changing `net.core.somaxconn` on the host does nothing for a pod's listen socket. Almost
everything else is node-global.

| Scope | Examples | How it is applied |
|---|---|---|
| **Node (global)** | `net.core.netdev_max_backlog`, `netdev_budget(_usecs)`, `rmem_max/wmem_max`, `nf_conntrack_max`, `tcp_mem`; all `vm.*`, `fs.*`, `kernel.*` in the catalogue; all `sysfs`, `ethtool`, `irq` keys | the agent writes in the host namespace |
| **Pod netns** | `net.core.somaxconn`, `tcp_max_syn_backlog`, `ip_local_port_range`, `tcp_tw_reuse`, `tcp_fin_timeout`, `tcp_rmem/wmem`, `tcp_congestion_control`, `tcp_slow_start_after_idle`, keepalives | mode A: a mutating webhook adds `securityContext.sysctls` (unsafe ones need kubelet `--allowed-unsafe-sysctls`); mode B: the agent enters the pod netns (`setns`) and writes, and re-applies on every pod start |

Which sysctls are per-netns, and what a new netns inherits, depends on the kernel version. The agent
probes this at start and publishes a **capability map** per node: for every parameter in the catalogue,
whether it exists here, its scope, whether it is writable, whether it is disruptive, and its current owner.
The agent must not rely on a static list.

Pods with `hostNetwork: true` share the host netns: node-scope changes affect them directly.

## 7. Parameter catalogue

### Tier A: applied at runtime, with snapshot and rollback

| Area | Parameters | Release |
|---|---|---|
| Network stack | `net.core.somaxconn`, `tcp_max_syn_backlog`, `netdev_max_backlog`, `netdev_budget(_usecs)`, `ip_local_port_range`, `tcp_tw_reuse`, `tcp_fin_timeout`, `tcp_mem`, `tcp_rmem/wmem`, `rmem_max/wmem_max`, `tcp_congestion_control`, `default_qdisc`, `tcp_slow_start_after_idle` | v1 |
| Conntrack | `nf_conntrack_max`, hashsize (runtime via `/sys/module/nf_conntrack/parameters/hashsize`), `nf_conntrack_tcp_timeout_time_wait/close_wait` | v1 |
| Memory | `vm.dirty_background_bytes` / `vm.dirty_bytes` (or the `_ratio` pair), `vm.dirty_expire_centisecs`, `vm.min_free_kbytes`, `vm.max_map_count`, `vm.zone_reclaim_mode`, `vm.vfs_cache_pressure` | v2 |
| Files and processes | `fs.inotify.max_user_watches`, `fs.inotify.max_user_instances`, `fs.file-max`, `fs.nr_open`, `kernel.pid_max`, `kernel.threads-max` | v2 |
| Transparent hugepages | `sysfs:kernel/mm/transparent_hugepage/enabled` and `defrag` (`always` → `madvise`), `khugepaged/defrag` | v2 |
| NUMA | `kernel.numa_balancing` | v2 |
| Scheduler | `kernel.sched_autogroup_enabled` (most `sched_*` moved to debugfs in 5.13 and are out of scope) | v2 |
| NIC | ring sizes, interrupt coalescing, channel count (`ethtool`); marked disruptive where the driver resets the link | v3 |
| Interrupts and steering | IRQ affinity, RPS (`rps_cpus`), RFS (`rps_sock_flow_entries`, `rps_flow_cnt`), XPS | v3 |
| Block devices | `queue/scheduler` (`none` for NVMe), `queue/read_ahead_kb`, `queue/nr_requests` | v3 |
| Low-latency networking | `net.core.busy_poll`, `busy_read` (only for policies that opt in) | v3 |

### Tier B: recommend-only, never written

Reported in `kubectl skt report` and in `NodeTuningState.status.recommendations`, with the evidence:

- CPU frequency governor and C-states (the largest latency win on bare metal; usually not available in cloud VMs);
- kernel command line: `isolcpus`, `nohz_full`, `rcu_nocbs`, preemption model, boot-time hugepages;
- kernel version and module parameters that need a reload;
- node image or instance type changes (e.g. a NIC with more queues).

### Tier C: never touched

The agent refuses these even if a policy allows them; the controller rejects such a policy at admission.

- **Security**: `mitigations=` and any CPU vulnerability mitigation, `kernel.randomize_va_space`,
  `kernel.kptr_restrict`, `kernel.dmesg_restrict`, `kernel.unprivileged_bpf_disabled`,
  `kernel.yama.ptrace_scope`, `net.core.bpf_jit_harden`, `net.ipv4.tcp_syncookies=0`.
- **kubelet-managed** (`--protect-kernel-defaults` makes kubelet refuse to start when they differ):
  `vm.overcommit_memory`, `vm.panic_on_oom`, `kernel.panic`, `kernel.panic_on_oops`,
  `kernel.keys.root_maxkeys`, `kernel.keys.root_maxbytes`.
- **CNI- and routing-managed**: `net.ipv4.ip_forward`, `net.ipv4.conf.*.rp_filter`, `net.bridge.*`,
  `net.ipv4.conf.*.forwarding`, anything the detected CNI sets.
- **Swap**: `vm.swappiness` and swap itself (kubelet's NodeSwap feature owns that decision).

## 8. Architecture

```
            ┌───────────────────────── control plane ─────────────────────────┐
            │ skt-controller (Deployment, leader election)                    │
            │  - reconciles TuningPolicy / TuningExperiment                   │
            │  - rejects tier C keys at admission                            │
            │  - picks canary + control nodes, runs verdict statistics       │
            │  - queries Prometheus for SLO metrics                          │
            │ skt-webhook (optional, mode A pod sysctls)                      │
            └───────────────▲───────────────────────────────┬─────────────────┘
                            │ NodeTuningState (status)      │ desired state
            ┌───────────────┴───────────────────────────────▼─────────────────┐
            │ skt-agent (DaemonSet, privileged, hostPID, hostNetwork)          │
            │  - capability probe: per parameter exists/scope/writable/owner  │
            │  - detectors: /proc, /sys, nstat per netns, conntrack, ethtool  │
            │    stats, PSI, eBPF                                             │
            │  - appliers: sysctl, sysfs, ethtool, irq                        │
            │    (snapshot → write → verify → revert)                         │
            │  - owner watch: foreign writes to managed parameters            │
            │  - /metrics for Prometheus                                      │
            └─────────────────────────────────────────────────────────────────┘
```

- Language: Go, controller-runtime / kubebuilder. eBPF via cilium/ebpf, CO-RE, needs BTF (kernel ≥ 5.8);
  without BTF the agent runs in counters-only mode. Ethtool via netlink (genetlink `ethtool` family).
- The agent works without the controller: it keeps the last applied state and the snapshot on the host
  (`/var/lib/skt/`). If the controller is gone it keeps applied values and stops new changes.
- If the agent is uninstalled, a `preStop` hook plus a finalizer on `NodeTuningState` restore the snapshot.

## 9. API (CRDs, group `skt.hypersurgery.dev/v1alpha1`)

### 9.1 TuningPolicy (cluster-scoped)
```yaml
apiVersion: skt.hypersurgery.dev/v1alpha1
kind: TuningPolicy
metadata: {name: api-pool}
spec:
  nodeSelector: {matchLabels: {pool: api}}
  podSelector: {matchLabels: {tier: frontend}}  # optional, for pod-netns scope
  mode: observe            # observe | canary | rollout
  detectors: [listen-queue, conntrack, softnet, ephemeral-ports, socket-memory, retransmits,
              writeback, inotify, thp-stalls]
  allow:                   # explicit allow-list of tier A parameters; anything else is recommend-only
    - sysctl:net.core.somaxconn
    - sysctl:net.ipv4.tcp_max_syn_backlog
    - sysctl:net.netfilter.nf_conntrack_max
    - sysctl:fs.inotify.max_user_watches
    - sysfs:kernel/mm/transparent_hugepage/enabled
    - ethtool:{nic: primary}/rings/rx            # devices by role, resolved per node
  bounds:                  # optional overrides of the built-in safe ranges (never wider than the hard limits)
    sysctl:net.netfilter.nf_conntrack_max: {max: 2097152}
  disruptive:              # keys that may reset a device: only in this window, optionally drained
    window: {days: [Sat, Sun], start: "02:00", duration: 2h, timeZone: Europe/Berlin}
    drain: true
  canary:
    nodes: 1               # or percent: 10
    minDuration: 1h
    minRequests: 10000
  slo:
    prometheus: {url: http://prometheus.monitoring:9090}
    latency:
      query: histogram_quantile(0.99, sum by (le, node) (rate(http_server_duration_seconds_bucket{pool="api"}[1m])))
      maxRegressionPercent: 10
    errors:
      query: sum by (node) (rate(http_server_requests_total{code=~"5.."}[1m])) / sum by (node) (rate(http_server_requests_total[1m]))
      maxIncreasePP: 0.5
  rollback: {consecutiveWindows: 3, window: 30s}
  approval: manual         # manual | auto (auto promotes canary→rollout on "improved")
```

A plain key without a backend prefix (`net.core.somaxconn`) means `sysctl:` for compatibility with v0.1 policies.

### 9.2 TuningExperiment (cluster-scoped, created by the controller)
One per change set. Spec = hypothesis + parameters (`backend:key`, from, to, scope, device mapping).
Status = phase, canary and control nodes, windows, symptom before/after, SLO deltas with CI, verdict,
rollback reason. Example in measurement.md §4.
Phases: `Proposed → AwaitingApproval → [WaitingForWindow] → Canary → Evaluating → RollingOut → Done | RolledBack | Inconclusive`.

### 9.3 NodeTuningState (cluster-scoped, one per node, written by the agent)
Kernel version, BTF, environment (cloud/instance type or bare metal), device-role mapping, the capability
map (§6), original snapshot (hash + values per backend), currently applied values and their experiment,
detected owners and conflicts, the latest detector readings, and tier B recommendations with evidence.

## 10. Detectors and rules

Each detector maps a measured signal to a parameter group, a step and a safe range. "Scope" is where the
change applies (§6).

### v1: network stack

| # | Detector | Signal (rate per s, per netns) | Proposed change | Safe range (default) | Scope |
|---|---|---|---|---|---|
| D1 | listen-queue | `TcpExtListenOverflows`, `ListenDrops` > 0 | `somaxconn`, `tcp_max_syn_backlog` ×2 steps; also reports the app's `listen()` backlog (eBPF on `inet_listen`), since the kernel uses min(backlog, somaxconn) | 4096–65535 | pod |
| D2 | conntrack | `conntrack -S` `drop`, `insert_failed`, early_drop; fill ratio > 80% | `nf_conntrack_max` up, hashsize = max/4; shorter `time_wait`/`close_wait` timeouts if most entries are in those states | max ≤ RAM-based cap (≈ 300 B/entry, ≤ 2% RAM) | node |
| D3 | softnet | `/proc/net/softnet_stat` dropped, time_squeeze | `netdev_max_backlog`, `netdev_budget`, `netdev_budget_usecs`; IRQ/RPS imbalance → D16 | backlog 1000–32768, budget 300–1200 | node |
| D4 | ephemeral-ports | `connect()` EADDRNOTAVAIL (eBPF), TIME_WAIT per destination > 50% of range | widen `ip_local_port_range`, `tcp_tw_reuse=1`; recommend keep-alive/pooling to the service owner | range ≥ 1024–65535 | pod |
| D5 | socket-memory | `TCPMemoryPressures`, `TCPAbortOnMemory`, `PruneCalled`, `RcvPruned` | `tcp_mem`, `tcp_rmem/wmem` max, `rmem_max/wmem_max` | ≤ 64 MiB per socket, tcp_mem ≤ 10% RAM | node + pod |
| D6 | retransmits / BDP | high `TCPRetransSegs` ratio with RTT > 20 ms and window-limited (eBPF `tcp_probe`) | `tcp_congestion_control=bbr` + `default_qdisc=fq` (if the module exists), `tcp_slow_start_after_idle=0` | — | pod (cc) / node (qdisc) |
| D7 | syn-flood vs. load | `TCPReqQFullDoCookies`, `SyncookiesSent` | confirms D1; never disables syncookies | — | report |

### v2: memory, files, THP, NUMA

| # | Detector | Signal | Proposed change | Safe range (default) |
|---|---|---|---|---|
| D8 | writeback | PSI `io` some/full, `fsync`/`write` latency outliers (eBPF), `nr_dirty` near the threshold, `balance_dirty_pages` throttling | lower `vm.dirty_background_bytes`, cap `vm.dirty_bytes` (byte values, not ratios, on large-RAM nodes) | background 64 MiB–1 GiB, dirty ≤ 4× background |
| D9 | atomic-alloc | `page allocation failure` / `order:N` in the kernel log, `allocstall`, drops correlated with low free memory | raise `vm.min_free_kbytes` | ≤ 1% of RAM, ≤ 1 GiB |
| D10 | inotify | `ENOSPC` from `inotify_add_watch`, `EMFILE` from `inotify_init` (eBPF); per-user usage near the limit | `fs.inotify.max_user_watches`, `max_user_instances` ×2 | watches ≤ 1 M (≈ 1 KiB each), instances ≤ 8192 |
| D11 | map-count | `mmap` ENOMEM with `map_count` near `vm.max_map_count` (eBPF) | raise `vm.max_map_count` | ≤ 1 048 576 |
| D12 | pids-files | fork `EAGAIN` with `nr_threads` near the limits; `EMFILE`/`ENFILE` | `kernel.pid_max`, `kernel.threads-max`, `fs.file-max`, `fs.nr_open` | pid_max ≤ 4 194 304 |
| D13 | thp-stalls | `thp_fault_alloc` with compaction stalls (`compact_stall`), khugepaged CPU, latency spikes aligned with them | THP `enabled`/`defrag` `always` → `madvise` | — |
| D14 | numa | `numa_hint_faults`, `numa_pages_migrated` high on multi-socket nodes, remote-memory ratio; `zone_reclaim` activity | `kernel.numa_balancing=0` for opted-in pools; `vm.zone_reclaim_mode=0` | — |

### v3: NIC, interrupts, block devices

| # | Detector | Signal | Proposed change | Notes |
|---|---|---|---|---|
| D15 | nic-rings | `ethtool -S` `rx_missed`/`rx_no_buffer`/`rx_fifo_errors` growing | rx/tx rings ×2 up to the driver max | may be disruptive: window + drain |
| D16 | irq-balance | softirq time concentrated on few CPUs (per-CPU `NET_RX`), queues < CPUs | spread IRQ affinity over the NUMA-local CPUs, RPS/XPS masks, RFS tables | conflicts with irqbalance (§11) |
| D17 | coalescing | high interrupt rate with low per-interrupt work, or latency-sensitive pool with adaptive coalescing off | `rx-usecs`/`adaptive-rx` | per-pool intent: throughput vs latency |
| D18 | block-queue | NVMe with `mq-deadline`/`bfq`, queue depth saturation, `await` vs device latency | `scheduler=none` for NVMe, `nr_requests`, `read_ahead_kb` for sequential readers | — |
| D19 | busy-poll | opt-in only: latency-critical pods with small messages | `busy_poll`/`busy_read` 50 µs | costs CPU; only with an explicit policy flag |

### Tier B reports

| # | Evidence | Recommendation |
|---|---|---|
| R1 | frequency scaling and deep C-state residency on a latency pool (bare metal) | `performance` governor, limit C-states |
| R2 | run-queue latency from noisy kernel work on CPUs that run latency pods | CPU isolation via the kubelet CPU manager (`static`), `isolcpus`/`nohz_full` |
| R3 | NIC with fewer queues than CPUs and D16 already applied | instance type or NIC change |
| R4 | a fix needs a newer kernel (e.g. BIG TCP, a congestion-control module) | node image upgrade |

### Rules engine
- Each rule = (signal threshold, minimum duration, change, step size, bounds, conflicts, owner check).
- One experiment changes **one detector's parameter group** at a time, so the effect can be attributed.
- Step changes (×2), never a jump to the maximum. A next step happens only after an `improved` verdict and only while the symptom remains.
- Rules are data (a versioned catalogue shipped with the agent), so a new kernel or driver quirk is a catalogue change, not a code change.

## 11. Owners and conflicts

Before managing a parameter the agent checks who else sets it, and it keeps watching:

| Owner | How it is detected | What the operator does |
|---|---|---|
| kubelet | tier C list; `--protect-kernel-defaults` in the kubelet config | never touches these keys |
| CNI (Cilium, Calico, Flannel, AWS VPC CNI) | CNI type and version from its DaemonSet; known key list per CNI | never touches them |
| irqbalance | running service on the host | IRQ affinity is recommend-only unless the policy sets `irqbalance: banned-irqs`, in which case the agent writes the IRQs to irqbalance's ban list rather than fighting it |
| TuneD / Node Tuning Operator | active profile | parameters in the active profile are reported, not changed |
| Node image (`/etc/sysctl.d`, udev rules, cloud-init, systemd-networkd) | files and units on the host | allowed, but the image value becomes the snapshot "original", and the agent reports that its value will be lost on the next node image change if the image is not updated |
| Anyone else | a foreign write to a managed parameter (the agent re-reads every 30 s and on inotify for sysfs) | stop managing the key, keep the foreign value, raise an Event and `hs_skt_conflicts_total` |

## 12. Safety model

1. Default mode is `observe`: nothing is written until a policy says `canary`.
2. **Snapshot first**: original values are stored on the node and in `NodeTuningState` before any write, for every backend.
3. **Verify after write**: read back the value; a mismatch means revert and an Event.
4. **Bounds**: built-in hard limits that a policy cannot exceed (conntrack and inotify memory, socket buffers, min_free_kbytes).
5. **Tiers**: only tier A is ever written; tier C keys are rejected at admission and by the agent (§7).
6. **Owners**: never fight another owner (§11).
7. **Disruptive keys** only in the policy's maintenance window, with cordon and drain when requested.
8. **Rollback**: triggers from measurement.md §3; target ≤ 60 s from trigger to restored values on all affected nodes.
9. **Blast radius**: canary is ≤ 1 node or ≤ 10% of a pool; one active experiment per pool.
10. **Kill switch**: annotate a node `skt.hypersurgery.dev/disabled=true` or delete the policy → restore snapshot.
11. **Reboots**: runtime parameters reset at boot; the agent re-applies on start (DaemonSet pods start early);
    whether to also taint the node until values are applied is open question Q3.

## 13. Security

- Agent: privileged, `hostPID`, `hostNetwork`, host `/sys` and `/proc` mounted read-write; capabilities
  `SYS_ADMIN` (setns, bpf, sysfs), `NET_ADMIN` (ethtool, netns sysctls), `BPF`, `PERFMON`. Read-only root FS.
  No outbound network except the API server.
- Controller: no host access; RBAC limited to its CRDs, Nodes (read, and cordon only when a policy enables drain),
  Pods (read; evict only when drain is enabled), Events (create).
- Webhook (mode A only) mutates only pods matching a policy's `podSelector`, `failurePolicy: Ignore`.
- Audit: every write = a Kubernetes Event + a log line with backend, key, device, old value, new value, experiment, actor.
- Images are signed (cosign), and an SBOM is published.

## 14. Observability

Prometheus metrics: `hs_skt_symptom_rate{node,netns,pod,detector,counter}`,
`hs_skt_parameter_value{node,backend,scope,key,device}`, `hs_skt_experiment_phase`,
`hs_skt_experiment_delta{metric,quantile}`, `hs_skt_experiment_verdict`, `hs_skt_rollbacks_total{reason}`,
`hs_skt_conflicts_total{backend,key,owner}`, `hs_skt_recommendations{tier,id}`, `hs_skt_agent_errors_total`.
Grafana dashboards: *Cluster overview* (symptoms heat-map by pool), *Experiment* (canary vs control),
*Node detail*. `kubectl skt report` (plugin): a text summary of symptoms, tier A recommendations and tier B reports.

## 15. Compatibility

- Kubernetes ≥ 1.28; kernels ≥ 5.4 (counters-only), ≥ 5.8 with BTF (eBPF detectors).
- CNI: Cilium, Calico, Flannel, AWS VPC CNI; kube-proxy iptables / ipvs / nftables or Cilium KPR
  (conntrack detector adapts; with Cilium KPR it reads Cilium CT map pressure instead).
- Managed: EKS, GKE Standard, AKS: privileged DaemonSet allowed. GKE Autopilot is not supported.

What can be tuned depends on where the node runs; the capability map shows it per node:

| Surface | Bare metal | Cloud VM (EKS / GKE / AKS) |
|---|---|---|
| `net.*`, `vm.*`, `fs.*`, `kernel.*` (tier A) | yes | yes |
| THP, NUMA | yes | yes (NUMA only on large multi-socket instances) |
| NIC rings, coalescing, channels | yes | limited: ENA, gVNIC and MANA expose few settings, some need a reboot |
| IRQ affinity, RPS/XPS | yes | yes, few queues |
| Block scheduler, read-ahead | yes | yes for local NVMe; network volumes (EBS, PD) gain little |
| CPU governor, C-states (tier B) | report | usually not exposed; not reported |

## 16. Milestones

| M | Scope | Exit criteria |
|---|---|---|
| M0 | Repo, CI, lab cluster (kind or k3s on a VM), bench scenarios S1–S4 | scenarios reproduce each symptom on demand |
| M1 | Agent, counters-only D1–D3, capability probe, `observe` mode, metrics, `kubectl skt report` | finds planted symptoms in S1–S3, zero false positives on an idle cluster over 24 h |
| M2 | `sysctl` applier + snapshot/revert, node and pod-netns scope (mode B), NodeTuningState, owner checks for kubelet/CNI | apply/revert 1000 cycles without drift; reboot re-apply; tier C rejected |
| M3 | Controller: TuningPolicy/Experiment, canary/control, verdict stats, SLO rollback | rollback ≤ 60 s on a forced regression; verdicts match a manual analysis |
| M4 | eBPF detectors D4–D6, webhook mode A, Grafana dashboards | lab gains reported with CI per scenario |
| M5 | Pilot on 1–2 external clusters in observe mode, then canary | product success metrics in §2 |
| M6 | v2: `sysfs` applier, detectors D8–D14, owner checks for TuneD and the node image | S5–S7 reproduced and fixed in the lab with CI |
| M7 | v3: `ethtool` and `irq` appliers, D15–D19, disruptive windows with drain, irqbalance integration | S8 fixed on bare metal and on one cloud VM type; no link flap outside the window |
| M8 | Tier B reports R1–R4 | reports reviewed with 2 pilot users |

GPU nodes are a module with their own G-series milestones (G0–G3): [gpu.md](gpu.md).

## 17. Reference lab scenarios (bench/)

- S0 control: a healthy cluster, to check that no symptoms and no false recommendations appear.
- S1 short connections: HTTP/1.1 without keep-alive, 20–50k conn/s → D1, D4.
- S2 Service fan-out: 2k Services, kube-proxy iptables, connection churn → D2.
- S3 packet rate: small UDP/TCP packets at line rate on 1 queue → D3, D16.
- S4 high BDP: netem 80 ms RTT, 1% loss, bulk transfer → D5, D6.
- S5 writeback: a log-heavy pod writing GBs next to a latency-sensitive pod on a large-RAM node → D8.
- S6 inotify: many pods with file watchers (log shippers, hot reload) → D10.
- S7 THP: a Redis-like allocator workload with `transparent_hugepage=always` under memory fragmentation → D13.
- S8 NIC saturation: line-rate small packets with default rings and all IRQs on one CPU → D15, D16.

## 18. Open questions

- Q1. Pod-scope default: webhook (needs kubelet allow-list, visible in pod spec) or setns (invisible, works everywhere)?
- Q2. Licence and distribution: open-core (agent + observe open, controller/experiments commercial) or fully closed?
- Q3. After a reboot, taint the node until values are applied, or accept a short window with defaults?
- Q4. ~~NIC/IRQ tuning in v1?~~ Decided 2026-12-04: v3, applied with rollback; recommend-only until then.
- Q5. ~~Display name~~ Decided 2026-12-04: "SKT Operator — System Kernel Tuning"; API group `skt.hypersurgery.dev`.
- Q6. irqbalance: integrate through its ban list (proposed), or require it to be stopped on tuned pools?
- Q7. THP and NUMA are node-global but workloads differ: tune per pool only (proposed), or also steer pods to tuned pools with a node label?
- Q8. Tier B: reports only in `kubectl skt report` and status, or also as a separate `TuningRecommendation` CR that can be assigned and tracked?
