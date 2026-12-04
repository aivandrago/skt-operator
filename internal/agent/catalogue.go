/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package agent

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Scope is where a parameter applies (SPEC §6).
type Scope string

const (
	// ScopeNode is a node-global parameter, or one only the host namespace may change.
	ScopeNode Scope = "node"
	// ScopeNetns is a parameter each network namespace has its own copy of.
	ScopeNetns Scope = "netns"
)

// Backends of M1.
const (
	BackendSysctl = "sysctl"
	BackendSysfs  = "sysfs"
)

// Param is one tier A parameter of the catalogue (SPEC §7, §10) with its safe range.
type Param struct {
	Backend  string
	Key      string
	Scope    Scope
	Detector string
	Min, Max uint64 // safe range of a proposed value; Max 0 = computed per node (conntrack)
	// Check validates a value before it is applied: format and hard limits a policy cannot exceed
	// (SPEC §12.4). mem is the node's RAM in bytes. nil = the key is recommend-only (not applied in M2).
	Check func(value string, mem uint64) error
}

// ID is "backend:key", the form a TuningPolicy allow-list uses.
func (p Param) ID() string { return p.Backend + ":" + p.Key }

// Detector names (SPEC §10, v1).
const (
	DetListenQueue = "listen-queue"
	DetConntrack   = "conntrack"
	DetSoftnet     = "softnet"
)

// Keys the M1 detectors recommend.
const (
	KeySomaxconn     = "net.core.somaxconn"
	KeySynBacklog    = "net.ipv4.tcp_max_syn_backlog"
	KeyConntrackMax  = "net.netfilter.nf_conntrack_max"
	KeyConntrackHash = "module/nf_conntrack/parameters/hashsize"
	KeyNetdevBacklog = "net.core.netdev_max_backlog"
	KeyNetdevBudget  = "net.core.netdev_budget"
	KeyPortRange     = "net.ipv4.ip_local_port_range"
	KeyTwReuse       = "net.ipv4.tcp_tw_reuse"
	KeyTCPMem        = "net.ipv4.tcp_mem"
	KeyTCPRmem       = "net.ipv4.tcp_rmem"
	KeyCongestion    = "net.ipv4.tcp_congestion_control"
	KeyDefaultQdisc  = "net.core.default_qdisc"
	KeySlowStartIdle = "net.ipv4.tcp_slow_start_after_idle"
)

// Catalogue is the v1 network part of the parameter catalogue (SPEC §7 tier A, §10 D1–D7): what the
// detectors recommend and what the sysctl applier may write.
var Catalogue = []Param{
	{Backend: BackendSysctl, Key: KeySomaxconn, Scope: ScopeNetns, Detector: DetListenQueue, Min: 4096, Max: 65535,
		Check: intRange(16, 65535)},
	{Backend: BackendSysctl, Key: KeySynBacklog, Scope: ScopeNetns, Detector: DetListenQueue, Min: 4096, Max: 65535,
		Check: intRange(128, 262144)},
	{Backend: BackendSysctl, Key: KeyConntrackMax, Scope: ScopeNode, Detector: DetConntrack, Check: conntrackMax},
	{Backend: BackendSysfs, Key: KeyConntrackHash, Scope: ScopeNode, Detector: DetConntrack},
	{Backend: BackendSysctl, Key: KeyNetdevBacklog, Scope: ScopeNode, Detector: DetSoftnet, Min: 1000, Max: 32768,
		Check: intRange(100, 32768)},
	{Backend: BackendSysctl, Key: KeyNetdevBudget, Scope: ScopeNode, Detector: DetSoftnet, Min: 300, Max: 1200,
		Check: intRange(100, 1200)},
	{Backend: BackendSysctl, Key: "net.core.netdev_budget_usecs", Scope: ScopeNode, Detector: DetSoftnet,
		Check: intRange(1000, 8000)},
	{Backend: BackendSysctl, Key: KeyPortRange, Scope: ScopeNetns, Detector: DetEphemeralPorts,
		Check: portRange},
	{Backend: BackendSysctl, Key: KeyTwReuse, Scope: ScopeNetns, Detector: DetEphemeralPorts,
		Check: intRange(0, 2)},
	{Backend: BackendSysctl, Key: "net.core.rmem_max", Scope: ScopeNode, Detector: DetSocketMemory,
		Check: intRange(212992, socketBufMax)},
	{Backend: BackendSysctl, Key: "net.core.wmem_max", Scope: ScopeNode, Detector: DetSocketMemory,
		Check: intRange(212992, socketBufMax)},
	{Backend: BackendSysctl, Key: KeyTCPRmem, Scope: ScopeNetns, Detector: DetSocketMemory, Check: tcpBuf},
	{Backend: BackendSysctl, Key: "net.ipv4.tcp_wmem", Scope: ScopeNetns, Detector: DetSocketMemory, Check: tcpBuf},
	{Backend: BackendSysctl, Key: KeyTCPMem, Scope: ScopeNode, Detector: DetSocketMemory, Check: tcpMem},
	{Backend: BackendSysctl, Key: KeySlowStartIdle, Scope: ScopeNetns, Detector: DetRetransmits,
		Check: intRange(0, 1)},
	{Backend: BackendSysctl, Key: KeyCongestion, Scope: ScopeNetns, Detector: DetRetransmits,
		Check: oneOf("bbr", "cubic", "reno")},
	{Backend: BackendSysctl, Key: KeyDefaultQdisc, Scope: ScopeNode, Detector: DetRetransmits,
		Check: oneOf("fq", "fq_codel", "pfifo_fast")},
}

// Detectors of M4 (SPEC §10 D4–D6).
const (
	DetEphemeralPorts = "ephemeral-ports"
	DetSocketMemory   = "socket-memory"
	DetRetransmits    = "retransmits"
)

// socketBufMax is the hard limit for one socket buffer: 64 MiB (SPEC §10 D5).
const socketBufMax = 64 << 20

// tierC are keys the operator never touches (SPEC §7, tier C): security settings, keys kubelet
// protects with --protect-kernel-defaults, and keys CNIs own.
var tierC = []string{
	"kernel.panic", "kernel.panic_on_oops", "vm.panic_on_oom", "vm.overcommit_memory",
	"kernel.keys.root_maxkeys", "kernel.keys.root_maxbytes",
	"net.ipv4.ip_forward", "net.ipv6.conf.all.forwarding", "net.bridge.bridge-nf-call-iptables",
	"net.ipv4.conf.all.rp_filter", "net.ipv4.tcp_syncookies",
	"kernel.kptr_restrict", "kernel.dmesg_restrict", "kernel.yama.ptrace_scope",
	"kernel.unprivileged_bpf_disabled", "net.core.bpf_jit_harden", "kernel.randomize_va_space",
}

// IsTierC reports whether a sysctl key is never to be touched.
func IsTierC(key string) bool {
	if slices.Contains(tierC, key) {
		return true
	}
	return strings.HasPrefix(key, "net.ipv4.conf.") && strings.HasSuffix(key, ".rp_filter")
}

// ParamFor returns the catalogue entry for a key.
func ParamFor(key string) (Param, bool) {
	for _, p := range Catalogue {
		if p.Key == key {
			return p, true
		}
	}
	return Param{}, false
}

// NextStep is the next value for a parameter: ×2 (SPEC §10 rules: steps, never a jump to the maximum),
// raised to the lower bound and capped at the upper. ok is false when the value cannot grow.
func NextStep(cur, lo, hi uint64) (uint64, bool) {
	to := max(cur*2, lo)
	if hi > 0 {
		to = min(to, hi)
	}
	return to, to > cur
}

// ConntrackCap is the upper bound for nf_conntrack_max on a node: ≈ 300 bytes per entry, ≤ 2% of RAM.
func ConntrackCap(memTotalBytes uint64) uint64 {
	return memTotalBytes / 50 / 300
}

func parseInts(v string, n int) ([]uint64, error) {
	f := strings.Fields(v)
	if len(f) != n {
		return nil, fmt.Errorf("want %d numbers", n)
	}
	out := make([]uint64, n)
	for i, x := range f {
		u, err := strconv.ParseUint(x, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("not a number: %q", x)
		}
		out[i] = u
	}
	return out, nil
}

func intRange(lo, hi uint64) func(string, uint64) error {
	return func(v string, _ uint64) error {
		n, err := parseInts(v, 1)
		if err != nil {
			return err
		}
		if n[0] < lo || n[0] > hi {
			return fmt.Errorf("outside the safe range %d–%d", lo, hi)
		}
		return nil
	}
}

func oneOf(allowed ...string) func(string, uint64) error {
	return func(v string, _ uint64) error {
		if !slices.Contains(allowed, v) {
			return fmt.Errorf("allowed: %s", strings.Join(allowed, ", "))
		}
		return nil
	}
}

// conntrackMax: at least 65536 and at most 2% of RAM at ≈ 300 B per entry (SPEC §10 D2).
func conntrackMax(v string, mem uint64) error {
	if mem == 0 {
		return fmt.Errorf("node memory unknown")
	}
	return intRange(65536, max(ConntrackCap(mem), 65536))(v, mem)
}

func portRange(v string, _ uint64) error {
	n, err := parseInts(v, 2)
	if err != nil {
		return err
	}
	if n[0] < 1024 || n[1] > 65535 || n[0] >= n[1] {
		return fmt.Errorf("want 1024 ≤ low < high ≤ 65535")
	}
	return nil
}

// tcpBuf: "min default max", ascending, max ≤ 64 MiB.
func tcpBuf(v string, _ uint64) error {
	n, err := parseInts(v, 3)
	if err != nil {
		return err
	}
	if n[0] < 4096 || n[0] > n[1] || n[1] > n[2] || n[2] > socketBufMax {
		return fmt.Errorf("want 4096 ≤ min ≤ default ≤ max ≤ %d", socketBufMax)
	}
	return nil
}

// tcpMem: "low pressure high" in pages, ascending, high ≤ 10% of RAM (SPEC §10 D5).
func tcpMem(v string, mem uint64) error {
	n, err := parseInts(v, 3)
	if err != nil {
		return err
	}
	if mem == 0 {
		return fmt.Errorf("node memory unknown")
	}
	pages := mem / 10 / 4096
	if n[0] == 0 || n[0] > n[1] || n[1] > n[2] || n[2] > pages {
		return fmt.Errorf("want 0 < low ≤ pressure ≤ high ≤ %d pages (10%% of RAM)", pages)
	}
	return nil
}

// kubeletKeys are the keys kubelet checks with --protect-kernel-defaults; all are tier C.
var kubeletKeys = []string{"vm.overcommit_memory", "vm.panic_on_oom", "kernel.panic", "kernel.panic_on_oops",
	"kernel.keys.root_maxkeys", "kernel.keys.root_maxbytes"}

// IsKubeletKey reports whether kubelet owns a key.
func IsKubeletKey(key string) bool { return slices.Contains(kubeletKeys, key) }
