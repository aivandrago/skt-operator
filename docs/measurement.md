# How we prove a tuning change worked

A tuning change is an **experiment**, not a config push. Each one has a hypothesis, a metric,
a control group and a verdict. Without that, kernel tuning gains (often 2–10%) disappear in noise.

## 1. Three layers of metrics

| Layer | Question | Examples | Source |
|---|---|---|---|
| **Symptom** (kernel) | Did the bottleneck go away? | `ListenOverflows`, `ListenDrops`, conntrack `drop`/`insert_failed`, softnet `dropped`/`time_squeeze`, `TCPRetransSegs`, `TCPMemoryPressures`, `TCPAbortOnMemory`, ephemeral-port exhaustion, TIME_WAIT count | `nstat` / `/proc/net/{netstat,snmp,softnet_stat}`, `conntrack -S`, eBPF (`tcp_retransmit_skb`, `tcp_drop`/`kfree_skb` reasons) |
| **Node cost** | Is the node more efficient? | CPU softirq %, CPU per packet / per request, context switches, run-queue latency | node-exporter, eBPF runqlat |
| **Workload SLO** (what the customer pays for) | Did users get faster? | p50/p95/p99/p99.9 latency, RPS at fixed CPU, error rate, connect time (SYN→ESTABLISHED) | service mesh / ingress metrics (Istio, Cilium Hubble, nginx), app histograms in Prometheus, eBPF `tcp_connect` latency |

Rule: **the symptom must fall AND the SLO must not get worse.** A symptom fix with no SLO gain is
reported honestly as "no measurable effect", and the change may be reverted to keep nodes close to default.

## 2. Experimental design

### Lab (proof for marketing and regression tests)
- Fixed scenarios in `bench/`: many short connections (HTTP/1.1 without keep-alive), gRPC streams,
  high-BDP bulk transfer (netem delay 50–100 ms), conntrack flood (NodePort/kube-proxy iptables).
- Measure **before and after on the same nodes**, alternating A/B/A/B over ≥ 5 rounds
  (cancels out drift, cache warm-up, noisy neighbours).
- Report the median with a 95% bootstrap confidence interval. A gain counts only if the CI excludes 0.
- Load at a fixed **open-model rate** (fortio `-qps`, k6 constant-arrival-rate). Closed-loop load hides tail
  latency (coordinated omission).

### Production (per-customer proof)
- **Canary vs control**: tune 1 node (or N% of a node pool) and keep matching nodes untouched.
  Same instance type, same pool, pods spread the same way (check per-node RPS share before trusting it).
- Compare canary vs control **in the same time window** (not "yesterday vs today": traffic shape changes).
- Normalise per request: latency histograms, CPU-seconds per 1k requests, drops per 1M packets.
- Minimum observation window: 1 h and ≥ 10k requests on the canary; longer for low traffic.
- Statistical test: Mann-Whitney U on per-minute p99 samples, or a bootstrap of the difference of quantiles.
  Verdict values: `improved`, `neutral`, `regressed`, `inconclusive` (not enough data).

## 3. Automatic rollback (guard rails)
During `canary` and `rollout` the controller watches, every 30 s, compared with the control group:
- p99 latency worse by > X% (default 10%) for 3 windows in a row
- error rate up by > Y (default 0.5 pp)
- new kernel drops appear (any counter that was 0 starts growing)
- node NotReady / kubelet or CNI restarts
Any trigger → restore the previous parameter snapshot on the node, mark the experiment `regressed`, emit an Event.

## 4. What the operator stores

`TuningExperiment` CR (status), plus the same data as Prometheus metrics:
```yaml
status:
  hypothesis: "ListenOverflows on api pool; raise somaxconn 4096 -> 16384, tcp_max_syn_backlog -> 16384"
  canaryNodes: [node-a]
  controlNodes: [node-b, node-c]
  window: {start: ..., end: ...}
  symptom: {metric: ListenOverflows_per_s, before: 120, after: 0}
  slo:
    p99_ms: {control: 48.1, canary: 39.7, delta: -17.5%, ci95: [-21.0%, -13.9%]}
    cpu_per_1k_req: {control: 0.82, canary: 0.80, delta: -2.4%, ci95: [-5.1%, +0.3%]}
  verdict: improved
```
The same data as Prometheus metrics (full list in [controller.md](controller.md#metrics-and-dashboards)):
`hs_skt_experiment_delta{experiment,metric,quantile=estimate|low|high}`, `hs_skt_experiment_verdict`,
`hs_skt_rollbacks_total{reason}`, and per node `hs_skt_symptom_rate`. Three Grafana dashboards ship with them.

## 5. Where SLO metrics come from (no app changes required)
In order of preference:
1. Existing Prometheus histograms of the ingress, mesh or app (user maps them in `TuningPolicy.spec.slo`).
2. Cilium Hubble / Istio L7 metrics.
3. Fallback: the agent's own eBPF TCP-level latency (connect time, SRTT, time from first request byte to first response byte per socket).
   It is coarser, but works everywhere.
