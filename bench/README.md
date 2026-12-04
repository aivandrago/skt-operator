# bench — lab scenarios

Each scenario plants one kernel symptom on demand on the lab node ([docs/lab.md](../docs/lab.md)) and
checks that the counter the detector reads really moves. `--fixed` runs the same load with the value
the operator would choose and checks that the counter stays put: the parameter is the cause, not
something else in the scenario.

```sh
# on the lab node (as root: node sysctls and /proc counters)
sudo ./run.sh s1            # symptom: PASS when the counter moves
sudo ./run.sh s1 --fixed    # fixed:   PASS when it does not
sudo ./run.sh all           # S0..S4
KEEP=1 sudo ./run.sh s2     # keep the namespace for a look afterwards
```

Every node setting a scenario touches is restored on exit, also on Ctrl-C (originals in
`/run/skt-bench`). Scenarios run in their own namespace `skt-bench-sN`, removed at the end.
Output lines `RESULT <scenario> <mode> PASS|FAIL <counter> delta=<n> threshold=<n>`.

| | Plants | Symptom setting | Fixed setting | Counter (detector) |
|---|---|---|---|---|
| S0 | nothing: an idle cluster | – | – | softnet dropped, conntrack drops must stay 0 |
| S1 | 600 clients without keep-alive against a server that accepts ~500/s and asks for a 65535 backlog | pod `net.core.somaxconn=128` | 4096 | `TcpExt ListenOverflows` in the server pod (D1) |
| S2 | 200 Services, short connections round-robin over their ClusterIPs; each leaves a TIME_WAIT entry for 120 s | node `nf_conntrack_max=4096` (lowered once the client runs) | 262144 | conntrack `drop + insert_failed + early_drop` (D2) |
| S3 | 64-byte UDP flood pod to pod, steered into one CPU's backlog (RPS on the source's host veth = a single receive queue) | node `netdev_max_backlog=16` | 30000 | `softnet_stat` dropped (D3) |
| S4 | bulk TCP over 80 ms delay and 1% loss (netem in the client pod) | node `tcp_mem` pressure at 2 MiB | `tcp_mem` as found | `RetransSegs/OutSegs` (D6), `TCPMemoryPressures` (D5) |

## Results on the lab (2026-12-04, k3s v1.37.3, kernel 6.12, 4 vCPU)

| | Symptom run | Fixed run | What the fix buys in the same run |
|---|---|---|---|
| S0 | 0 / 0 | – | no false positives in 60 s idle |
| S1 | ListenOverflows +14.6–20.4k, 2.5–3.0k client errors | 0, no errors | 1.3–3× completed requests |
| S2 | conntrack drops +9.1–9.4k, 4.4–5.4k errors | 0 | 3.7–8.4× completed connections (≈ 550 errors left: client-side, not conntrack) |
| S3 | softnet dropped +31M, 91–92% UDP loss | 0, 0.27–0.29% loss | 3.7× received rate |
| S4 | retransmits 1.1–1.4%, 2–5 memory pressures | 0 pressures | +34–59% throughput (retransmits stay: the loss is on the path) |

Ranges are over four runs per mode (single runs and two full `all` runs). The gains vary with what
else the node does; that is why the operator decides with canary vs control in the same window, not
with one before/after.

S3 note: a veth processes a sent packet on the sending CPU straight away, so a plain pod-to-pod flood
never fills a backlog. Drops need what production has: a NIC with one receive queue or RPS steering a
device to one CPU. The scenario reproduces that with RPS; it is also the setup of detector D16 (v3).

## Agent checks (M1)

With the agent deployed (`config/agent`, see [docs/agent.md](../docs/agent.md)):

```sh
sudo bash detect.sh s1     # PASS when the agent reports listen-queue active with a recommendation
sudo bash detect.sh s2     # conntrack
sudo bash detect.sh s3     # softnet
sudo bash idle-check.sh start   # idle cluster: restart the agent; then, 24 h later:
sudo bash idle-check.sh         # PASS = 24 h uptime and 0 activations
```

`detect.sh` runs S1 and S3 for 60 s (a symptom needs 3 windows of 10 s). Lab, 2026-12-04: S2 and S3
detected in 3 runs out of 3, S1 in 3 out of 4: in the first S1 run the scenario itself stopped after
its first line, before any load (no RESULT line; cause not found, not seen again); S1 recommendations are read inside the server pod's namespace
(`somaxconn 128 → 4096`, `tcp_max_syn_backlog 512 → 4096`).

## Images

Load generators run from public images: `python:3.13-alpine` (S1, S2) and `nicolaka/netshoot`
(iperf3, tc; S3, S4). Pin digests in `lib.sh` (`NETSHOOT`) and the manifests when the lab is fixed.
