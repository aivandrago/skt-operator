# SKT for GPU nodes: specification v0.1 (module)

Status: draft, 2026-12-04. Module of [SKT Operator](SPEC.md); measurement method: [measurement.md](measurement.md),
with the GPU additions in §9 below. Milestones G0–G3 (§13) run next to the main M-series (SPEC.md §16).

The GPU module follows the same approach as SKT: **detect a bottleneck → map it to a parameter with a
safe range → observe / canary / rollout → roll back on an SLO guard rail → give every change a verdict
with a confidence interval**. It adds a parameter backend `nvml` (§4), GPU detectors (§6), a GPU node
agent (§7) and the SLO metrics that GPU workloads are judged by: throughput, tail latency and
**energy per unit of work** (§9).

## 1. Problem

GPU nodes are the most expensive nodes in a cluster, and they are usually run with every setting at
its default and nobody measuring what that costs:

- **Idle allocations**: a pod requests `nvidia.com/gpu: 1` and keeps the GPU 10–30% busy. The cluster
  pays for a whole GPU.
- **Power and clocks**: the power limit and the clock policy are left at defaults. Memory-bound
  inference often keeps most of its throughput at a lower power limit. Latency-sensitive inference
  suffers from clock swings. Nobody runs the experiment, because nobody can prove the result.
- **Throttling** from power or temperature goes unseen. Utilization graphs look "busy" while the
  clocks are low.
- **Host-side starvation**: the GPU waits for data because the data-loader container is CPU-throttled,
  its CPUs sit on the wrong NUMA node, or the PCIe link trained at a lower generation or width.
- **Hardware faults** (XID errors, row remapping, a downtrained PCIe link) degrade a node quietly long
  before it fails.

The existing NVIDIA components install and expose GPUs (driver, device plugin, GPU Feature Discovery,
MIG manager, DCGM exporter). None of them decides what to change, measures the effect or rolls back.

## 2. Goals

- GG1. **Detect** per GPU and per pod: idle allocation, throttling, PCIe and host starvation, health faults.
- GG2. **Recommend** a bounded change or a tier B action, with evidence and, for idle allocations, the money involved.
- GG3. **Apply safely** (tier A only): power limit and locked clocks, `observe → canary → rollout`,
  with SKT's snapshot, verify, restore and kill switch.
- GG4. **Prove**: the same verdict engine as SKT (`improved | neutral | regressed | inconclusive`, paired
  bootstrap 95% CI), with GPU SLOs: throughput, p99 latency and joules per unit of work.
- GG5. **Respect owners**: GPU Operator, MIG manager, device plugin, DCGM and the node image own their
  settings. We report conflicts and never fight them (§8).

### Success metrics
- Lab (real GPUs, G2): on a memory-bound inference scenario, energy per token falls with a 95% CI
  that excludes 0, and throughput stays within the policy's bound. No lab scenario regresses.
- Observe-only pilot: the idle-allocation report finds at least one GPU-hour waste item on most pilot
  clusters, with zero writes.

## 3. Non-goals

- No driver, firmware, CUDA, or MIG/ECC mode changes: tier C (§5).
- **No overclocking**: never a power limit above the GPU's default limit, never clock offsets.
- No scheduling: no moving pods, no changes to requests or limits, no time-slicing/MPS rollout. These are
  recommendations only.
- No application tuning (batch size, inference-server settings, NCCL variables). These may appear
  as reports addressed to the service owner.
- NVIDIA first. AMD (`amd-smi`) and other accelerators are open question QG4.
- No vGPU guests: NVML denies most writes there. Observe only, and the capability map shows it.

## 4. Backend `nvml`

A parameter is `nvml:<gpu>/<key>`, where `<gpu>` is a role resolved on each node like SKT's NIC
roles. `{gpu: all}` means every GPU of the node, and a policy may narrow it by product
(`{gpu: all, product: "NVIDIA H100 80GB HBM3"}`). `NodeTuningState` records the UUIDs a role resolved to.

| Key | NVML call (read / apply / revert) | Unit | Hard bounds (policy cannot widen) | Notes |
|---|---|---|---|---|
| `power_limit` | `GetPowerManagementLimit` / `SetPowerManagementLimit` / set the snapshot value | W | `[max(min constraint, 0.6 × default), default]` | not disruptive; reset by a driver reload, a GPU reset or a reboot |
| `locked_clocks/graphics` | `GetClockInfo` + snapshot / `SetGpuLockedClocks(min,max)` / `ResetGpuLockedClocks` | MHz | within `GetSupportedGraphicsClocks`; min ≥ 50% of max boost | Volta and newer; a lower lock reduces peak throughput |
| `locked_clocks/memory` | `SetMemoryLockedClocks` / `ResetMemoryLockedClocks` | MHz | supported memory clocks | Ampere and newer; after G2 |

Rules on top of SKT's applier ([applier.md](applier.md)):
- **Snapshot of "unset"**: the original state of locked clocks is "not locked", so revert means `Reset*()`,
  not writing a number. The snapshot stores `{mode: default}` for such keys.
- **Writability**: the capability probe reads constraints and supported clocks only. Whether a write is
  permitted (`NVML_ERROR_NO_PERMISSION` or `NOT_SUPPORTED` on managed or virtualised GPUs) is learnt from
  a same-value write. The agent does that only when a policy in `canary` or `rollout` mode first selects
  the node. In `observe` mode nothing is written, as in SKT.
- **Reset vs foreign write**: these values return to defaults on driver reload, GPU reset and reboot. A value
  that returns to the default is treated as a reset and re-applied once, with an Event. Any other value that
  differs from the applied one is a foreign write: stop managing the key and raise a conflict (QG3).
- **Health gate**: no write to a GPU with a hardware-class XID in the last 24 h, pending row remapping or
  retired pages over the vendor threshold. Such a GPU is never picked as canary or control.

## 5. Parameter tiers for GPU nodes

### Tier A: applied with snapshot and rollback
| Area | Parameters | Milestone |
|---|---|---|
| GPU power | `nvml:{gpu}/power_limit` | G2 |
| GPU clocks | `nvml:{gpu}/locked_clocks/graphics`; memory clocks later | G2 |
| Host side of GPU nodes | SKT's existing keys, unchanged: `kernel.numa_balancing`, THP, IRQ affinity and RPS of the NIC next to the GPU (GPUDirect RDMA), `vm.*` | as in SPEC.md §7 (v2, v3) |

### Tier B: recommend-only
- GPU sharing: MIG geometry, MPS, time-slicing (device plugin config), or a smaller GPU type, from GD1 evidence.
- Persistence mode, when it is off.
- kubelet Topology Manager `single-numa-node` and CPU Manager `static` for GPU pools, from GD7 evidence.
- NCCL and data-loader settings for the service owner (interface, workers, pinned memory), from GD7.
- Hardware or placement: reseat or replace a GPU with a downtrained PCIe link, cooling, instance type (GD3, GD6, GD8).

### Tier C: never touched (refused at admission and by the agent)
ECC mode, MIG mode and live MIG reconfiguration, compute mode, GPU reset, driver, firmware and VBIOS,
clock offsets and any overclocking, a power limit above the default, accounting mode, NVLink configuration,
confidential-computing mode, the vGPU scheduler.

## 6. Detectors

Sources, in order of preference: DCGM exporter if it runs (profiling fields and pod labels), then the
agent's own NVML reads, then the kubelet PodResources API (`/var/lib/kubelet/pod-resources/kubelet.sock`)
to map GPUs to pods. Without DCGM profiling fields only coarse utilization is available, and the
detectors that need them say "insufficient signal" instead of guessing.

| # | Detector | Signal | Action | Tier |
|---|---|---|---|---|
| GD1 | idle-allocation | a GPU allocated to a pod (PodResources) with SM active (`DCGM_FI_PROF_SM_ACTIVE`) < 15% and memory used < 50% over ≥ 1 h of the pod's busy hours | report GR1: sharing option (MIG profile that fits the peak memory used, MPS or time-slicing), GPU-hours and money wasted | B |
| GD2 | power-throttle | clock event reason `SwPowerCap` active > 20% of busy time and the current limit below the default | raise `power_limit` back towards the default in steps | A |
| GD3 | thermal | `HwThermalSlowdown` / `SwThermalSlowdown` / `HwPowerBrakeSlowdown` events, temperature near the slowdown threshold | report: cooling or placement; optionally a lower `power_limit` on opt-in pools to stop thermal oscillation | B (A opt-in) |
| GD4 | efficiency | memory-bound profile under steady load: DRAM active high, SM and tensor active moderate, power near the limit | experiment: `power_limit` −10% of the default per step, down to the floor, judged on energy per unit with a throughput bound (§9) | A, policy `goal: efficiency` |
| GD5 | clock-jitter | latency pool (`goal: latency`): SM clock varies > 10% under steady load, and p99/p50 of the SLO latency is wide | experiment: lock graphics clocks to a fixed sustained value | A, policy `goal: latency` |
| GD6 | pcie-link | under load (PCIe TX/RX above a threshold), current link generation or width below the maximum; growing `PcieReplayCounter` | report: hardware or slot. Idle GPUs lower their link speed on purpose, so the check runs under load only | B |
| GD7 | host-starvation | GPU busy in bursts with low PCIe RX, while the feeding container is CPU-throttled (`cpu.stat nr_throttled`) or runs on CPUs of another NUMA node than the GPU | report: CPU limits, Topology/CPU Manager, data-loader workers; host tier A via SKT D13/D14 where they fire | B |
| GD8 | health | XID errors (classified: application vs hardware), row-remap pending or failures, retired pages, NVLink CRC errors | report and health gate (§4); never tuned | report |
| GD9 | memory-headroom | framebuffer used > 95% with CUDA OOM restarts of the pod | report: a larger MIG profile or GPU, or the app's memory settings | B |

Thresholds above are starting values in the rules catalogue, to be calibrated in the lab (G2).
Rules engine as in SKT: one detector's parameter group per experiment, step changes only, the next
step only after `improved`, and rules shipped as a versioned catalogue (per GPU architecture, since
power and clock ranges differ).

## 7. Architecture

```
skt-controller (same reconcilers: TuningPolicy, TuningExperiment, verdict, rollback)
        │ desired values in NodeTuningState.spec.parameters (nvml:* keys)
        ▼
skt-agent (DaemonSet, every node)          skt-gpu-agent (DaemonSet, GPU nodes only)
 sysctl / sysfs / ethtool / irq             nvml backend: probe, detectors GD1–GD9,
 host-side keys of GPU nodes too            applier (power limit, locked clocks), health gate,
                                            /metrics hs_skt_gpu_*, reads DCGM exporter if present
```

- **Why a separate DaemonSet**: NVML is a C library loaded from the host driver (`go-nvml` uses cgo and
  `dlopen`). The main agent stays static, small and driver-independent. The GPU agent exists only on nodes
  labelled `nvidia.com/gpu.present=true` (GPU Feature Discovery).
- **Driver access** the way DCGM exporter gets it: `runtimeClassName: nvidia`,
  `NVIDIA_VISIBLE_DEVICES=all`, `NVIDIA_DRIVER_CAPABILITIES=utility`. The agent does **not** request
  `nvidia.com/gpu`, so it takes no GPU from the scheduler. Root inside the container (NVML set calls need
  root), not privileged, read-only root filesystem, PodResources socket mounted read-only.
- **One NodeTuningState per node**: the GPU agent writes `status.gpu` (GPU inventory, capability map,
  applied `nvml:*` values, detector readings) with server-side apply under its own field manager
  `skt-gpu-agent`. The main agent keeps the rest. Spec parameters with the `nvml:` prefix are handled only
  by the GPU agent, and the main agent ignores them.
- **State on the host**: `/var/lib/skt/gpu-state.json` (snapshot per GPU UUID). On uninstall the same
  finalizer and `preStop` restore as in SKT (`skt.hypersurgery.dev/restore`); the kill switch annotation
  works the same.
- **Reuse**: `internal/verdict`, `internal/prom`, the controller reconcilers and `kubectl skt` gain GPU
  fields. No second controller. The `nvml` backend has to be added to the API's allowed backends and to
  the controller's proposal filter (G1/G2).

## 8. Owners and conflicts

| Owner | Detected by | What the module does |
|---|---|---|
| NVIDIA GPU Operator (driver container, `nvidia-persistenced`) | its DaemonSets and ClusterPolicy | never touches driver, persistence or ECC; reads ClusterPolicy for the MIG strategy |
| MIG manager | `nvidia.com/mig.config` node label, its DaemonSet | MIG is recommend-only; a node under reconfiguration (`mig.config.state != success`) is excluded |
| Device plugin (time-slicing, MPS config) | its ConfigMap | sharing is recommend-only; shared GPUs are judged per GPU, not per pod |
| DCGM host engine with a config or policy that sets power limits | the DCGM config API | keys DCGM enforces are reported, not changed |
| Node image or a systemd unit running `nvidia-smi -pl / -lgc` at boot | the value at agent start differs from the default; unit files on the host | the image value becomes the snapshot original; changes are allowed but flagged as lost on the next image change |
| NVIDIA DRA driver | ResourceSlices of its driver | GPUs handed out through DRA are observe-only in G1–G3 |
| Anyone else | foreign write (§4) | stop managing the key, keep the foreign value, Event + `hs_skt_conflicts_total{backend="nvml"}` |

## 9. Measurement additions

All of [measurement.md](measurement.md) applies. GPU-specific points:

| Layer | Metrics | Source |
|---|---|---|
| Symptom | throttle-reason time share, SM clock variance, SM active / DRAM active, PCIe link state and replays, XIDs | DCGM exporter, NVML |
| Node cost | **energy per unit of work** = Δ`DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION` / Δunits (J/token, J/request, J/sample); average power | DCGM exporter or NVML `GetTotalEnergyConsumption` |
| Workload SLO | inference: tokens/s, time to first token and inter-token latency p99 (vLLM, TGI, Triton, TensorRT-LLM metrics); training: step time, samples/s | Prometheus, mapped in `TuningPolicy.spec.slo` |

Policy `goal` (required for tier A GPU keys, QG1) decides the verdict:

| goal | improved when | guard rails (rollback) |
|---|---|---|
| `efficiency` | energy per unit CI below 0 **and** throughput CI above −`maxLossPercent` (default 3%) | throughput loss > bound for `consecutiveWindows`; p99 latency above `maxRegressionPercent` |
| `latency` | p99 latency CI below 0 | throughput loss > `maxLossPercent`; error ratio up |
| `throughput` | throughput CI above 0 (GD2: back to the default limit) | p99 latency, error ratio |

Common guard rails for every goal: a new XID on the canary, a thermal slowdown that was not there before,
a GPU that falls off the bus. Any of these rolls back at once.

**Multi-node training.** In an all-reduce job the slowest rank sets the pace, so capping power on one node
slows the whole job, and a same-window control group does not exist inside one job. For such pools the
experiment alternates in time on the job's whole node set (A/B/A/B rounds of ≥ 10 steps each, paired by
adjacent rounds), the lab design of measurement.md §2. QG5 decides whether this counts as proof in production.

**Money.** GR1 multiplies idle GPU-hours by a price per GPU-hour from a ConfigMap the user fills
(`skt-gpu-prices`, per product or instance type). The module never calls a cloud pricing API.

## 10. API changes (group `skt.hypersurgery.dev/v1alpha1`)

```yaml
kind: TuningPolicy
metadata: {name: llm-inference}
spec:
  nodeSelector: {matchLabels: {pool: gpu-inference}}
  mode: canary
  goal: efficiency                 # new: efficiency | latency | throughput; required for nvml:* keys
  detectors: [gpu-efficiency, gpu-power-throttle, gpu-idle-allocation, gpu-health]
  allow:
    - nvml:{gpu: all}/power_limit
  bounds:
    nvml:{gpu: all}/power_limit: {minPercentOfDefault: 70}   # never wider than the hard bounds (§4)
  canary: {nodes: 1, minDuration: 2h, minRequests: 20000}
  slo:
    prometheus: {url: http://prometheus.monitoring:9090}
    throughput:                    # new
      query: sum by (node) (rate(vllm:generation_tokens_total[1m]))
      maxLossPercent: 3
    latency:
      query: histogram_quantile(0.99, sum by (le, node) (rate(vllm:time_to_first_token_seconds_bucket[1m])))
      maxRegressionPercent: 10
    energy:                        # new; default = DCGM energy counter per node, in joules per second
      query: sum by (node) (rate(DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION[1m])) / 1000
  rollback: {consecutiveWindows: 3, window: 30s}
  approval: manual
```

`NodeTuningState.status.gpu`: driver and CUDA versions, per GPU (UUID, product, architecture, MIG mode,
virtualisation mode, power limit constraints and default, supported clocks, writable per key, health),
applied `nvml:*` values with their experiment, detector readings, GR recommendations.
`TuningExperiment.status.slo` gains `throughput` and `energyPerUnit` rows.

## 11. Security

- `skt-gpu-agent`: root in its container, not privileged, no host network or host PID, read-only root FS,
  NVIDIA runtime with `utility` capability only, PodResources socket read-only, `/var/lib/skt` read-write.
  No outbound network except the API server and, if configured, the DCGM exporter endpoint on the same node.
- Audit as in SKT: every NVML write = Event + log line (GPU UUID, key, old, new, experiment, actor).
- Tier C NVML calls are not compiled into the applier at all: the code has no call path to ECC, MIG mode,
  reset or clock offsets.

## 12. Observability

`hs_skt_gpu_symptom_rate{node,gpu,detector}`, `hs_skt_gpu_parameter_value{node,gpu,key}`,
`hs_skt_gpu_energy_per_unit{node,pool}`, `hs_skt_gpu_idle_hours{namespace,pod,product}`,
`hs_skt_gpu_health{node,gpu,reason}`, plus the shared `hs_skt_experiment_*`, `hs_skt_rollbacks_total`,
`hs_skt_conflicts_total{backend="nvml"}`. `kubectl skt report` gets a GPU section (idle allocations by money,
throttling, health). Grafana: *GPU pool* (energy per unit, throttle share, idle GPU-hours).

## 13. Milestones (G-series)

| G | Scope | Exit criteria |
|---|---|---|
| G0 | This specification, product page section and demo dashboard; answers to QG1–QG7 | spec merged; page and demo live |
| G1 | `skt-gpu-agent` in observe mode: capability probe, PodResources mapping, GD1–GD3, GD6, GD8, GD9 from NVML; DCGM exporter scrape when present; `/metrics`; `kubectl skt report` GPU section. Tests on the `go-nvml` mock (`pkg/nvml/mock`, DGX A100 profile) including `NOT_SUPPORTED` / `NO_PERMISSION` / vGPU paths; CI with cgo | unit tests and envtest pass without a GPU; image builds |
| G2 | `nvml` applier (power limit, graphics locked clocks): snapshot, verify, restore, reset detection, health gate; controller goals `efficiency` / `latency` / `throughput`; GD4, GD5 | mock: 1000 apply/revert cycles without drift. Real GPUs: rollback ≤ 60 s on a forced regression; GS1 energy per token CI below 0 within the throughput bound |
| G3 | GR1 idle-allocation report with MIG profile fit and money; GR2 host topology report (GD7) | reports reviewed with one pilot user |

## 14. Lab scenarios (bench/gpu/, need real GPUs from G2)

- GS0 control: idle GPU node, no symptoms and no recommendations.
- GS1 memory-bound inference: a small LLM on vLLM at a constant arrival rate → GD4.
- GS2 planted power cap: the power limit set externally to 60% of the default under compute-bound load → GD2, fixed by the module.
- GS3 latency inference: small batches, latency SLO → GD5.
- GS4 host starvation: a training loop with a CPU-limited data loader → GD7.
- GS5 idle allocation: a pod holding a GPU at 5% use → GD1, GR1.

## 15. Open questions

- QG1. `goal` required for any `nvml:*` key (proposed), or a default per detector?
- QG2. Require DCGM exporter (profiling fields, pod labels), or keep NVML-only as a supported mode with fewer detectors (proposed: both, shown in the capability map)?
- QG3. Reset vs foreign write: "value back at the default = reset, re-apply once" (proposed), or also watch driver reloads explicitly?
- QG4. AMD Instinct (`amd-smi`) as a later backend, or NVIDIA only?
- QG5. Multi-node training: accept time-alternated A/B rounds as production proof, or limit canary to single-node workloads?
- QG6. Licence: the GPU module under the same Apache-2.0 as SKT, or a commercial part (relates to SPEC.md Q2)?
- QG7. Real GPUs for G2: where and on what budget.
