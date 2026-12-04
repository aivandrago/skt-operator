#!/usr/bin/env bash
# Prepares a fresh Debian 13 VM as the single-node SKT lab: k3s, the pod sysctls the bench needs,
# and network isolation. Idempotent. Usage: sudo ./setup.sh   (see docs/lab.md)
set -euo pipefail

K3S_VERSION=${K3S_VERSION:-}   # empty = the stable channel; the installed version is logged below
LAB_NET=${LAB_NET:-}           # internal network the lab must not reach, e.g. 10.0.0.0/24; empty = no isolation
ALLOW=${ALLOW:-}               # one host:port inside LAB_NET the lab may reach (e.g. a Git server), optional
NODE_IP=$(ip -4 -o addr show scope global | awk '{print $4}' | cut -d/ -f1 | head -1)
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 2; }

apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl nftables iproute2 conntrack ethtool python3 python3-yaml gawk jq >/dev/null

# Isolation: the lab runs load generators and privileged scenario pods, so neither the VM nor its
# pods may reach the internal network (LAB_NET), except ALLOW and the node's own address (pods reach
# the Kubernetes API through it). Own table only: k3s keeps its rules across reloads.
if [ -n "$LAB_NET" ]; then
allow_rule=""
if [ -n "$ALLOW" ]; then allow_rule="ip daddr ${ALLOW%:*} tcp dport ${ALLOW##*:} accept"; fi
cat >/etc/nftables.conf <<EOF
#!/usr/sbin/nft -f
table inet skt_lab_isolation
delete table inet skt_lab_isolation
table inet skt_lab_isolation {
	chain output {
		type filter hook output priority filter; policy accept;
		ct state established,related accept
		ip daddr ${NODE_IP} accept
		${allow_rule}
		ip daddr ${LAB_NET} counter drop
	}
	chain forward {
		type filter hook forward priority filter - 10; policy accept;
		ct state established,related accept
		ip daddr ${NODE_IP} accept
		${allow_rule}
		ip daddr ${LAB_NET} counter drop
	}
}
EOF
mkdir -p /etc/systemd/system/nftables.service.d
printf '[Service]\nExecStop=\nExecStop=-/usr/sbin/nft delete table inet skt_lab_isolation\n' \
  >/etc/systemd/system/nftables.service.d/override.conf
systemctl daemon-reload
systemctl enable --now nftables >/dev/null
nft -f /etc/nftables.conf
else
	echo "LAB_NET not set: no network isolation installed" >&2
fi

# k3s. Pods may set the network sysctls the scenarios and later the operator (pod scope, mode A)
# need; kubelet treats them as unsafe by default.
mkdir -p /etc/rancher/k3s
cat >/etc/rancher/k3s/config.yaml <<EOF
node-ip: ${NODE_IP}
write-kubeconfig-mode: "0600"
disable: [traefik, servicelb, metrics-server]
kubelet-arg:
  - "allowed-unsafe-sysctls=net.core.somaxconn,net.ipv4.*"
EOF
if ! command -v k3s >/dev/null; then
  curl -sfL https://get.k3s.io -o /tmp/k3s-install.sh
  # Output to a log and stdin closed: k3s's children otherwise keep an ssh session open after the script ends.
  INSTALL_K3S_VERSION="$K3S_VERSION" INSTALL_K3S_CHANNEL=stable sh /tmp/k3s-install.sh </dev/null >/var/log/skt-k3s-install.log 2>&1
fi
systemctl enable --now k3s
for _ in $(seq 1 60); do k3s kubectl get node >/dev/null 2>&1 && break; sleep 2; done
k3s kubectl wait --for=condition=Ready node --all --timeout=180s
echo "k3s $(k3s --version | head -1)"
echo "kernel $(uname -r)"
k3s kubectl get nodes -o wide
