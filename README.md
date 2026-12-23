# skt-operator — SKT Operator (System Kernel Tuning)

[![CI](https://github.com/aivandrago/skt-operator/actions/workflows/ci.yml/badge.svg)](https://github.com/aivandrago/skt-operator/actions/workflows/ci.yml)
[![CodeQL](https://github.com/aivandrago/skt-operator/actions/workflows/codeql.yml/badge.svg)](https://github.com/aivandrago/skt-operator/actions/workflows/codeql.yml)
[![gitleaks](https://github.com/aivandrago/skt-operator/actions/workflows/gitleaks.yml/badge.svg)](https://github.com/aivandrago/skt-operator/actions/workflows/gitleaks.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/aivandrago/skt-operator/badge)](https://scorecard.dev/viewer/?uri=github.com/aivandrago/skt-operator)

Kubernetes operator that finds the kernel limits nodes hit (network stack first) and fixes them safely
by tuning kernel parameters: sysctl first (network stack), then memory, files, THP and NUMA,
then NIC, interrupts and block devices. Boot-time settings are only recommended; security settings are never touched.

It does not promise "+30% for any node". It promises:

1. **Detect**: per-node eBPF and kernel-counter detectors show *where* the stack saturates
   (accept-queue overflow, conntrack drops, softnet drops, retransmits, socket memory pressure...).
2. **Recommend**: a rules table maps each symptom to a parameter and a safe range.
3. **Apply safely**: `observe` → `canary` (one node) → `rollout`, with an automatic rollback when the
   workload SLO gets worse.
4. **Prove it**: every change is an experiment with a before/after verdict (see
   [docs/measurement.md](docs/measurement.md)).

## Components

| Component | Role |
|---|---|
| `skt-agent` (DaemonSet) | detectors (eBPF, /proc, /sys, nstat, conntrack, ethtool stats, PSI), applies/reverts parameters (sysctl, sysfs, ethtool, irq), exports Prometheus metrics |
| `skt-controller` | CRDs `TuningPolicy` / `TuningExperiment`, canary selection, verdicts, rollback |
| `bench/` | reproducible load scenarios that plant each symptom on demand, with a `--fixed` run to show the parameter is the cause |

## Status

**M1 (node agent, observe mode).** `skt-agent` (DaemonSet) runs detectors D1–D3 on counters
(listen queue per pod network namespace, conntrack, softnet backlog), probes which parameters exist,
proposes tier A changes and writes nothing; `/metrics` with `hs_skt_*`, `kubectl skt report`.
See [docs/agent.md](docs/agent.md).

**M2 (applier).** The agent holds the sysctl values in its node's `NodeTuningState` (CRD, group
`skt.hypersurgery.dev`), node scope and pod network namespaces, with a snapshot of every original on the
host, verify after write, restore, conflict detection, owner checks (kubelet, CNI) and a kill switch; tier C
is refused at admission. See [docs/applier.md](docs/applier.md).

**M3 (controller).** `skt-controller` reads a `TuningPolicy` (node pool, allow-list, bounds, SLO queries),
proposes a `TuningExperiment` from the agents' recommendations, writes the change into the canary nodes'
`NodeTuningState`, compares canary with control from Prometheus every window, rolls back after
`consecutiveWindows` bad windows (≤ 60 s to originals restored, tested) and gives a verdict
(`improved` / `neutral` / `regressed` / `inconclusive`, paired bootstrap 95% CI, cross-checked against a
scipy analysis on 13 fixtures). `kubectl skt experiments | approve | abort`. See
[docs/controller.md](docs/controller.md). M0 (repository, CI, lab, bench S0–S4) is done.

**G1 (GPU agent, observe mode).** `skt-gpu-agent` (DaemonSet on GPU nodes) reads NVML without cgo, the DCGM
exporter when present, XIDs from the kernel log and the kubelet PodResources API; it finds idle GPU
allocations, power and thermal throttling, slow PCIe links, health faults and full framebuffers (GD1–GD3,
GD6, GD8, GD9), shows a capability map per GPU and writes nothing; `/metrics` with `hs_skt_gpu_*`,
`kubectl skt gpu`. Tested against fakes only so far. See [docs/gpu-agent.md](docs/gpu-agent.md).

- Specification: [docs/SPEC.md](docs/SPEC.md) · measurement: [docs/measurement.md](docs/measurement.md)
- Lab cluster: [docs/lab.md](docs/lab.md) · scenarios: [bench/README.md](bench/README.md)
- GPU nodes (module, in design): [docs/gpu.md](docs/gpu.md)

## Development

Kubebuilder v4 layout (see [AGENTS.md](AGENTS.md) for the rules: generated files, scaffold markers,
CLI-first). Go version from `go.mod`.

```sh
make build    # manifests, generate, fmt, vet, bin/manager
make build-agent   # bin/skt-agent, bin/kubectl-skt
make agent-image   # bin/skt-agent-image.tar (crane, no docker)
make controller-image   # bin/skt-controller-image.tar
make test     # unit tests with envtest
make lint     # golangci-lint
```

CI (`.github/workflows/ci.yml`, same jobs in `.gitea/workflows/ci.yml`) runs lint, test + build and the bench syntax check on every pull request.

## License

Apache License 2.0, see [LICENSE](LICENSE).
The eBPF program `internal/bpf/skt.bpf.c` (and its compiled object) is dual-licensed GPL-2.0-only OR
BSD-2-Clause, as the kernel requires a GPL-compatible license for the helpers it uses.
