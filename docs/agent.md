# skt-agent (M1)

The node agent of SKT Operator, as of milestone M1 (SPEC §16): **observe mode only**. It reads kernel
counters, decides whether a limit is being hit, and says what it would change. It has no code that writes a
kernel parameter; the applier comes in M2.

## What it does

Every 10 s, on every node (DaemonSet):

| Detector | Reads | Symptom when (3 windows in a row = 30 s) | Recommends (tier A, ×2 step, safe range) |
|---|---|---|---|
| D1 `listen-queue` | `TcpExt ListenOverflows`, `ListenDrops` from `/proc/<pid>/net/netstat`, **per network namespace** (host and every pod) | ≥ 1/s | `net.core.somaxconn`, `net.ipv4.tcp_max_syn_backlog` in that pod's namespace, 4096–65535 |
| D2 `conntrack` | `/proc/net/stat/nf_conntrack` `drop + early_drop + insert_failed`; `nf_conntrack_count / max` | ≥ 1/s, or table ≥ 80% full | `nf_conntrack_max` up to 2% of RAM at ≈ 300 B/entry; `hashsize` = max/4 |
| D3 `softnet` | `/proc/net/softnet_stat` `dropped`, `time_squeeze` (sum over CPUs) | dropped ≥ 1/s, or squeeze ≥ 50/s | `netdev_max_backlog` 1000–32768 (drops), `netdev_budget` 300–1200 (squeeze) |

A symptom clears after 6 quiet windows (60 s) and stays in the report for 15 min after it was last seen.
A counter that goes down (namespace gone, module reloaded) resets the baseline instead of giving a rate.

Pod-scope values (somaxconn) are read inside the pod's network namespace: the agent joins it with
`setns` on a locked OS thread that is thrown away afterwards, so no thread stays in a pod's namespace.
Pod names come from the pod UID in `/proc/<pid>/cgroup` (cgroupfs and systemd drivers) and a list of the
node's pods every 30 s.

The **capability probe** reports, per catalogue parameter, whether it exists on the node, its host value and
its scope. Kernel version and BTF availability are reported too; M1 is counters-only (no eBPF).

## Output

- `GET :9810/metrics`: `hs_skt_symptom_rate{node,netns,pod,detector,counter}`, `hs_skt_symptom_active`,
  `hs_skt_symptom_activations_total{node,detector}`, `hs_skt_parameter_value{node,backend,scope,key,device}`,
  `hs_skt_recommendations{node,tier,id}`, `hs_skt_agent_errors_total{node,stage}`, `hs_skt_agent_info`.
- `GET :9810/report`: the same as JSON (stand-in for `NodeTuningState` status until M2).
- `kubectl skt report [-o json] [--node N]`: reads every agent's `/report` through the API server
  (`pods/proxy`), no direct network access to nodes needed.

```
$ kubectl skt report          # lab, during bench S1 (somaxconn 128 in the server pod)
NODE     KERNEL                      MODE                NETNS  SYMPTOMS  RECOMMENDATIONS  UPDATED
skt-lab  6.12.107+deb13-cloud-amd64  observe (counters)  5      1 active  2                2s ago

skt-lab
  SYMPTOM       WHERE                                       STATE                 RATES (/s)
  conntrack     node                                        cleared, last 6m ago  drop 0, early_drop 0, insert_failed 0, table 11% full
  listen-queue  pod skt-bench-s1/s1-server-8df6d948f-m84v5  active 2s             ListenDrops 98, ListenOverflows 98

  RECOMMEND (tier A; observe mode: not applied)  WHERE                                       FROM → TO   WHY
  sysctl:net.core.somaxconn                      pod skt-bench-s1/s1-server-8df6d948f-m84v5  128 → 4096  listen queue overflows 98/s, drops 98/s
  sysctl:net.ipv4.tcp_max_syn_backlog            pod skt-bench-s1/s1-server-8df6d948f-m84v5  512 → 4096  listen queue overflows 98/s, drops 98/s
```

## Permissions

Not privileged; read-only root filesystem; `hostPID`, `hostNetwork`; capabilities `SYS_PTRACE` (other
processes' `/proc` entries), `SYS_ADMIN` (`setns` to read pod sysctls), `DAC_READ_SEARCH`; AppArmor
unconfined, because the runtime's default profile denies reading other processes' `/proc`. RBAC: `list pods`.
These are the rights of `--observe-only`; since M2 the default agent writes sysctls and runs `privileged`: see [applier.md](applier.md).

## Build and deploy

```sh
make build-agent                  # bin/skt-agent, bin/kubectl-skt
make agent-image                  # bin/skt-agent-image.tar (crane, pinned distroless base, no docker)
# lab (k3s): import the image, apply the DaemonSet
sudo k3s ctr images import bin/skt-agent-image.tar
kubectl apply -k config/crd       # NodeTuningState (M2)
kubectl apply -k config/agent
```

## M1 exit checks (lab)

```sh
sudo bash bench/detect.sh s1   # D1 seen active with a recommendation while S1 runs
sudo bash bench/detect.sh s2   # D2
sudo bash bench/detect.sh s3   # D3
sudo bash bench/idle-check.sh start   # idle cluster: restart the agent, then after 24 h:
sudo bash bench/idle-check.sh         # PASS = 24 h uptime, 0 activations
```
