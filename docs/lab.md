# Lab cluster

The lab is two VMs with k3s: `skt-lab` (server) and `skt-lab-2` (agent, since M3/M4). It is where
the bench scenarios plant each symptom (bench/README.md), where the agent has to find them and,
with two nodes, where an experiment compares a canary node with a control node.

| | |
|---|---|
| VMs | `skt-lab` and `skt-lab-2`, each 4 vCPU (host CPU model), 4 GiB, 40 GiB: the same size, so canary and control differ only in the change |
| OS | Debian 13 genericcloud, kernel 6.12 (cloud build: has netem, conntrack, br_netfilter, bbr, fq) |
| Kubernetes | k3s v1.37.3+k3s1 (stable channel at setup), flannel, kube-proxy iptables |
| Disabled | traefik, servicelb, metrics-server |
| Access | `ssh <user>@<lab-ip>`, then `sudo kubectl ...` |

Why k3s on a VM and not kind: kind nodes are containers on one shared kernel, so node-global
parameters (conntrack, backlog, `tcp_mem`) would be the same for every "node". The operator tunes
a node's own kernel; the lab has to have one.

## Setup

`bench/lab/setup.sh` turns a fresh Debian VM into the lab (idempotent):

```sh
scp -r bench <user>@<lab-ip>:
# LAB_NET: the internal network the lab must not reach; ALLOW: one host:port it may (optional);
# PEERS: the other lab nodes, allowed through the isolation
ssh <user>@<lab-ip> 'sudo LAB_NET=10.0.0.0/24 ALLOW=10.0.0.1:443 PEERS=<node-2-ip> bash bench/lab/setup.sh'

# second node: the same k3s version as the server, its node token, the server as peer
ssh <user>@<lab-ip> 'sudo cat /var/lib/rancher/k3s/server/node-token'
ssh <user>@<node-2-ip> 'sudo ROLE=agent SERVER=<lab-ip> TOKEN=<token> PEERS=<lab-ip> \
  LAB_NET=10.0.0.0/24 ALLOW=10.0.0.1:443 K3S_VERSION=v1.37.3+k3s1 bash bench/lab/setup.sh'
```

`JOIN=no` installs the agent without starting it (`sudo systemctl enable --now k3s-agent` joins later):
useful when the cluster must stay quiet, e.g. during the 24 h idle check.

It installs:

- **k3s** with `kubelet-arg: allowed-unsafe-sysctls=net.core.somaxconn,net.ipv4.*`, so pods may set
  the network sysctls the scenarios use (and that pod-scope tuning, mode A of the spec, will need).
- **Isolation** (`nftables`, table `inet skt_lab_isolation`): the VM and its pods may reach the
  internet, the node's own address and `ALLOW`; the rest of `LAB_NET` is dropped. Without `LAB_NET`
  no isolation rules are installed.
  The lab runs load generators and pods with `NET_ADMIN`; nothing in it needs the internal network.

## Rules for the lab

- Scenarios change node settings only for their run and restore them on exit (also on Ctrl-C);
  the originals are kept in `/run/skt-bench` until restored.
- One scenario at a time: they share the node and its counters.
- Grow the VM only after checking the host's free memory (the host is shared by many VMs).
- A single node cannot compare two kernels: experiments need both nodes (one canary, one control).
- Both nodes are shut down 19:00–08:00 (host timer), so lab runs happen in the day.
