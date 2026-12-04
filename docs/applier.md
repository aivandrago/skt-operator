# Applier and NodeTuningState (M2)

Milestone M2 (SPEC §16) gives the agent a write path: the **sysctl applier**, with snapshot and restore,
for node scope and pod network namespaces (mode B), driven by the cluster-scoped CRD **NodeTuningState**
(`nts`), one object per node, named after the node.

## NodeTuningState

```sh
kubectl get nts                     # NAME  KERNEL  CNI  READY  AGE
kubectl get nts skt-lab -o yaml     # spec.parameters = what to hold; status = what the agent sees and holds
```

- **spec.parameters**: what the node should hold. Written by hand for now (see
  `config/samples/`); from M3 the controller writes it from experiments. Each entry has:
  - `backend` (`sysctl`), `key`, `value`;
  - `scope`: `node` = host namespace, or `pod` = the network namespace of every pod on this node that
    matches `podSelector` (and `namespace`, if set);
  - `experiment`: shown in status and Events.
- **spec.disabled**: kill switch for this node. The node annotation `skt.hypersurgery.dev/disabled=true`
  does the same. The agent restores every original and writes nothing until the switch is off.
- **status** is written by the agent:
  - kernel, BTF, CNI, agent version;
  - capabilities (with the owner of each key);
  - `snapshot`: every original value the agent saved;
  - `applied`, `conflicts`, `rejected`;
  - symptoms and recommendations from M1;
  - conditions `Applied` and `Degraded`.

Admission (CEL rules in the CRD) refuses before anything reaches a node:

- tier C keys (SPEC §7), including every `rp_filter`;
- `scope: pod` without `podSelector`, and `podSelector` with `scope: node`.

Tested on a real API server in `internal/agent/nodestate_test.go`.

## What the agent does every 10 s

1. **Validate** each value:
   - not tier C;
   - in the tier A catalogue;
   - a node-global key is not asked for in pod scope;
   - not owned by kubelet or the CNI;
   - within the hard limits in `internal/agent/catalogue.go` (`Check`), which a spec cannot exceed:
     - conntrack ≤ 2 % of RAM;
     - socket buffers ≤ 64 MiB;
     - `tcp_mem` ≤ 10 % of RAM;
     - ranges and formats.

   A value that fails is listed in `status.rejected` and never written.
2. **Snapshot, then write, then verify.** The original goes to `/var/lib/skt/state.json` on the host
   (fsync + rename) before the value changes. After the write, the agent reads the value back. On a
   mismatch or an error it writes the original back and rejects the value.
3. **Restore** what left the spec: the original is written back and verified, and the entry is removed. A
   pod that is gone takes its namespace with it, so its entries are dropped.
4. **Conflicts** (SPEC §11): if a held value changes outside SKT, the agent records
   `conflicts[].owner=foreign-write` and raises a Warning Event. It stops managing that key and keeps the
   other value. A new value in the spec takes the key over again.
5. **Reboot**: a new `boot_id` means runtime values were reset. The agent re-applies everything it holds.
   If the node image now boots with a different value, that value becomes the original.
6. **Deletion**: the finalizer `skt.hypersurgery.dev/restore` keeps the object until the agent has
   restored everything.

Events (on the NodeTuningState): `Applied`, `Restored`, `Conflict`, `WriteFailed`, `RestoreFailed`,
`NotRestored`, `Rebooted`, `SnapshotFailed`.

## Owners

- **kubelet**: the keys `--protect-kernel-defaults` checks (`vm.overcommit_memory`, `vm.panic_on_oom`,
  `kernel.panic`, `kernel.panic_on_oops`, `kernel.keys.root_max*`). They are tier C anyway.
- **CNI**: detected from the first config in `/etc/cni/net.d` or, on k3s,
  `/var/lib/rancher/k3s/agent/etc/cni/net.d`, read through `/proc/1/root`.
  - Every CNI owns forwarding, `net.ipv4.conf.*`, `net.ipv6.conf.*` and `net.bridge.*`.
  - Cilium also owns the BPF JIT keys.
  - Calico also owns `neigh.*`.

## Permissions

The write path needs a writable `/proc/sys`, so the agent runs `privileged`, with `hostPID` and
`hostNetwork` and a read-only root filesystem. It writes to one host path, `/var/lib/skt`.

RBAC:

- `list pods`;
- `get nodes`;
- `get/create/patch/update` NodeTuningStates and their status;
- `create/patch` Events.

The agent only touches the object named after its own node. RBAC cannot express that for `create`, so it
is a property of the code.

`--observe-only` gives back the M1 agent, which needs no `privileged` (see [agent.md](agent.md)).

Removing SKT: `kubectl delete nts --all`, wait until the objects are gone (every node restored), then
remove the DaemonSet.

## M2 exit checks

| Check | How | Result |
|---|---|---|
| 1000 apply/restore cycles, no drift | `skt-agent cycle -n 1000 -set … -pod-pid <pid> -pod-set …` on the lab node: 5 node and 4 pod-namespace values, real kernel | PASS: 18 000 writes, drift 0, 6.4 s (2026-12-04) |
| Tier C rejected | envtest: every tier C key and an `rp_filter` refused at admission; the applier rejects them too (unit test) | PASS |
| Re-apply after reboot | unit test (`boot_id` change); on the lab: deploy, set a value, `sudo reboot`, value back within one interval | unit PASS; lab after the M1 idle check |

```sh
# lab, as root on the node: a test pod for the pod-scope values
kubectl run skt-cycle --image=nicolaka/netshoot:v0.13 --restart=Never --command -- sleep 3600
pid=$(crictl inspect $(crictl ps --name skt-cycle -q) | jq .info.pid)
skt-agent cycle -n 1000 -set net.core.netdev_max_backlog=2000 -set net.core.somaxconn=8192 \
  -pod-pid "$pid" -pod-set net.core.somaxconn=8192 -pod-set net.ipv4.tcp_tw_reuse=1
```
