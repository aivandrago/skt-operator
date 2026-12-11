# skt-gpu-agent (G1)

The GPU node agent of SKT Operator, as of milestone G1 of the [GPU module](gpu.md) (§13): **observe mode
only**. It reads the GPUs of its node, maps them to pods, decides whether a GPU is idle, throttled, slowed
down by its PCIe link, short of memory or unhealthy, and says what it would do. It has no code that writes to
a GPU: the NVML binding registers getters only, and a unit test fails if a set, reset or clear symbol appears
in it. The applier (power limit, locked clocks) comes in G2.

**Tested against fakes only.** No real GPU has run this code yet. Every layer above the NVML binding is
tested with a pure-Go fake (`internal/gpu/fake`, profiles below); the binding itself is a thin mapping of
NVML calls and is first exercised on real GPUs in G2.

## Sources

| Source | How | Gives | Without it |
|---|---|---|---|
| NVML | `libnvidia-ml.so.1`, injected by the NVIDIA container runtime, opened with `dlopen` through [purego](https://github.com/ebitengine/purego): the binary is built with `CGO_ENABLED=0` | inventory, power, limits, energy, temperature, clock event reasons, SM clock, utilization, framebuffer, PCIe link and throughput, replay counter, retired pages, row remapping | the report says `nvml: unavailable` with the reason; the agent keeps running and retries every sample (the GPU Operator's driver container may start later) |
| DCGM exporter (optional) | `--dcgm-url`, Prometheus text: `DCGM_FI_PROF_SM_ACTIVE`, `DCGM_FI_PROF_DRAM_ACTIVE`, `DCGM_FI_PROF_PIPE_TENSOR_ACTIVE`, `DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION`, keyed by the `UUID` label | SM activity for GD1 | GD1 falls back to NVML utilization and marks its finding *coarse* |
| Kernel log | `/dev/kmsg`; if it cannot be opened (a container that is not privileged usually cannot), `syslog(2)` READ_ALL every interval, which needs `CAP_SYSLOG` only | `NVRM: Xid` lines, matched to GPUs by PCI bus id | GD8 sees row remapping and retired pages only |
| kubelet PodResources API | `List` on `/var/lib/kubelet/pod-resources/kubelet.sock` | which pod holds which GPU (`nvidia.com/gpu*` device ids; time-sliced replicas `GPU-…::N` map to their GPU) | GD1 says `insufficient signal: no pod mapping` |

Every NVML getter may return `NOT_SUPPORTED` or `NO_PERMISSION` (vGPU guests, older GPUs, older drivers);
the value is then absent, the **capability map** of the report says why, and a detector that needs it says
`insufficient signal: …` instead of guessing. A symbol missing from an older driver counts as not supported;
clock event reasons use `nvmlDeviceGetCurrentClocksEventReasons` and fall back to the older
`…ThrottleReasons`.

MIG: DCGM series of MIG instances are skipped, and MIG devices are not mapped to pods; G1 judges whole GPUs.

## Detectors

Every 10 s each GPU is sampled into a ring buffer of one hour. GD1 judges the last hour, the others the last
5 minutes. A window is judged once 80% of its samples are there; until then the detector says `warming up`.
The thresholds are named constants in `internal/gpu/catalogue.go`: starting values, to be calibrated on real
GPUs in G2.

| # | Detector | Finding when | Tier | Says |
|---|---|---|---|---|
| GD1 | idle-allocation | a pod holds the GPU for the whole hour, mean SM active < 15% (DCGM) or mean utilization < 15% (NVML, *coarse*), and peak framebuffer use < 50% | B | share it (MIG profile fitting the peak memory, MPS, time-slicing) or a smaller GPU; peak memory and hours |
| GD2 | power-throttle | `SwPowerCap` in > 20% of the busy samples (≥ 6 busy samples; busy = SM active ≥ 5% or utilization ≥ 5%) **and** the power limit below the default | A (proposed, not applied) | raise `nvml:power_limit` towards the default in steps |
| GD3 | thermal | a thermal or power-brake slowdown reason in ≥ 5% of the samples, or the temperature within 5 °C of the slowdown threshold | B | cooling, airflow, placement; power brake named separately |
| GD6 | pcie-link | under load only (TX+RX ≥ 500 MB/s in ≥ 3 samples): below the maximum generation or width in ≥ half of them; or PCIe replays ≥ 8/min (DCGM's health watch value) at any load | B | reseat, riser, slot, BIOS. An idle GPU with a downtrained link is normal and gives no finding |
| GD8 | health | a hardware-class XID in the last 24 h, retired pages pending, row remapping pending or failed (class *hardware*); an XID not in the table in 24 h (*unknown*); an application XID in the last hour (*application*) | report | drain and follow NVIDIA's XID guidance; application XIDs go to the workload owner |
| GD9 | memory-headroom | framebuffer > 95% used in ≥ half of the samples | B | a larger MIG profile or GPU, or the application's memory settings |

XID classes (`XIDTable`): application 13, 31, 43, 45; hardware 48, 63, 64, 74, 79, 92, 94, 95, 119, 120.
An XID of a bus NVML does not list (a GPU that fell off the bus may vanish from NVML) is reported against
`PCI:<bus>`.

Not in G1: GD4 and GD5 (experiments, G2), GD7 host starvation (G3), the OOM-restart correlation of GD9, the
money of GR1 and the MIG profile fit (G3).

## Output

- `GET :9811/metrics` (the `gpu` label is the GPU UUID):
  `hs_skt_gpu_agent_info{node,version,mode,driver,cuda,nvml,dcgm,podresources,kernellog}`,
  `hs_skt_gpu_info{node,gpu,index,product,architecture,virtualization,mig}`,
  `hs_skt_gpu_symptom_active{node,gpu,detector}`, `hs_skt_gpu_health{node,gpu,reason}`,
  `hs_skt_gpu_parameter_value{node,gpu,key="power_limit"}` (W), `hs_skt_gpu_power_default_limit_watts`,
  `hs_skt_gpu_power_watts`, `hs_skt_gpu_energy_joules_total`, `hs_skt_gpu_temperature_celsius`,
  `hs_skt_gpu_sm_clock_mhz`, `hs_skt_gpu_utilization_ratio{kind=gpu|memory|sm_active|dram_active|tensor_active}`,
  `hs_skt_gpu_memory_bytes{state=used|total}`, `hs_skt_gpu_throttle_reason_active{reason}`,
  `hs_skt_gpu_pcie_link{kind=generation|width,state=current|max}`, `hs_skt_gpu_pcie_replays_total`,
  `hs_skt_gpu_xid_errors_total{class}`, `hs_skt_gpu_idle_seconds_total{node,namespace,pod}`,
  `hs_skt_gpu_agent_errors_total{node,stage}`. A value the GPU does not give is not exported. Per GPU this is
  about 40 series; the pod label appears only on the idle counter, for pods that hold a GPU on the node.
- `GET :9811/report`: JSON: node, driver and CUDA versions, the state of each source, per GPU the inventory,
  the capability map (getter → `ok | not supported | no permission | error: …`), the latest reading and the
  state of each detector, and the findings (detector, GPU, pods, tier, class, since, evidence numbers, note,
  recommendation). It stands in for `NodeTuningState.status.gpu`, which comes in G2.
- `GET :9811/healthz`: 200 after the first sample.
- `kubectl skt gpu [-o json] [--node N]`: reads every GPU agent's `/report` through the API server
  (`pods/proxy`): a line per node, the GPU inventory, then the findings of all nodes, hardware faults first,
  then idle allocations, then the rest, application XIDs last.

## Deploy

```sh
make gpu-agent-image                      # bin/skt-gpu-agent-image.tar (crane, glibc base)
kubectl apply -k config/agent             # creates skt-system (and the node agent)
kubectl apply -k config/gpu-agent
kubectl skt gpu
```

`config/gpu-agent`: ServiceAccount without a token (G1 makes no API calls), a headless Service on 9811 and the
DaemonSet `skt-gpu-agent`:

- only on nodes labelled `nvidia.com/gpu.present=true` (GPU Feature Discovery), tolerating the
  `nvidia.com/gpu` NoSchedule taint;
- `runtimeClassName: nvidia`, `NVIDIA_VISIBLE_DEVICES=all`, `NVIDIA_DRIVER_CAPABILITIES=utility`, like the
  DCGM exporter; it does **not** request `nvidia.com/gpu`, so it takes no GPU from the scheduler;
- root (the NVIDIA device nodes), not privileged, no privilege escalation, read-only root file system,
  `RuntimeDefault` seccomp, every capability dropped except `CAP_SYSLOG` (reading the kernel log when
  `kernel.dmesg_restrict=1`, and the `syslog(2)` fallback);
- read-only hostPath mounts: `/var/lib/kubelet/pod-resources` and `/dev/kmsg`.

The image is the static binary's layer on `distroless/base` instead of `distroless/static`: purego makes the
binary dynamically linked (it needs the system's dynamic loader to `dlopen` NVML), and the library the NVIDIA
runtime injects needs glibc. The binary is still built without cgo, so CI needs no C compiler.

To use a DCGM exporter, add `--dcgm-url=http://$(HOST_IP):9400/metrics` when the exporter listens on the
node (hostPort or hostNetwork); otherwise point it at the exporter pod on the same node.

## Fakes

`internal/gpu/fake` profiles: `A100Node` (8 × A100-SXM4-80GB, idle, links downtrained at idle), `H100Node`,
`L4Node` (no row remapping), `VGPUGuest` (power, limits, clock reasons, PCIe, energy and health counters
denied or not supported; utilization and memory readable), `FaultyNode` (row remap and retired pages
pending on GPU 0; a link stuck at Gen3 x8 with growing replays on GPU 1). Tests drive them with an
injectable clock through hours of samples.

## Limits

- Tested only against fakes and recorded text fixtures (DCGM exporter output, kernel log lines); no real GPU
  yet. Struct layouts of the binding are checked against the C sizes; the calls are not.
- In a container that is not privileged, `/dev/kmsg` is normally refused by the device cgroup and the agent
  reads the kernel log with `syslog(2)`; that path has been tested only for parsing and de-duplication.
- The PodResources mapping covers whole GPUs; MIG devices and DRA-allocated GPUs are not mapped.
- Thresholds are starting values, not calibrated.
