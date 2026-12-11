//go:build ignore

// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
// eBPF probes of the SKT agent (SPEC §10 D4, D6). Built with hack/bpf-build.sh; the object is committed.
//
// D4: connect() returning EADDRNOTAVAIL, counted per network namespace.
// D6: every TCP retransmit samples the connection's smoothed RTT into a log2 histogram and whether the
//     sender was limited by the receive window or its send buffer at that moment (chrono_type).
// Only retransmits are sampled: they are the flows D6 judges, and a probe per segment would cost too much.

#include <linux/types.h>
#include <linux/bpf.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_tracing.h>

#define EADDRNOTAVAIL 99
#define RTT_BUCKETS 24 /* bucket i: srtt in [2^i, 2^(i+1)) microseconds, up to ~16 s */

/* Minimal CO-RE views of kernel structs: field offsets are relocated from the running kernel's BTF. */
struct ns_common { unsigned int inum; } __attribute__((preserve_access_index));
struct net { struct ns_common ns; } __attribute__((preserve_access_index));
struct nsproxy { struct net *net_ns; } __attribute__((preserve_access_index));
struct task_struct { struct nsproxy *nsproxy; } __attribute__((preserve_access_index));
typedef struct { struct net *net; } possible_net_t;
struct sock_common { possible_net_t skc_net; } __attribute__((preserve_access_index));
struct sock { struct sock_common __sk_common; } __attribute__((preserve_access_index));
struct sk_buff;
struct tcp_sock {
	__u32 srtt_us;    /* smoothed RTT << 3, microseconds */
	__u8 chrono_type : 2; /* 1 busy, 2 rwnd limited, 3 sndbuf limited */
} __attribute__((preserve_access_index));

struct trace_event_raw_sys_exit {
	unsigned long long unused;
	long id;
	long ret;
};

struct netns_stats {
	__u64 eaddrnotavail;
	__u64 retrans;      /* retransmits sampled */
	__u64 wnd_limited;  /* of those, sender limited by rwnd or sndbuf */
	__u64 rtt[RTT_BUCKETS];
};

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__type(key, __u32); /* netns inode */
	__type(value, struct netns_stats);
} skt_stats SEC(".maps");

static __always_inline struct netns_stats *stats_for(__u32 inum)
{
	struct netns_stats *s = bpf_map_lookup_elem(&skt_stats, &inum);
	if (s)
		return s;
	struct netns_stats zero = {};
	bpf_map_update_elem(&skt_stats, &inum, &zero, BPF_NOEXIST);
	return bpf_map_lookup_elem(&skt_stats, &inum);
}

SEC("tracepoint/syscalls/sys_exit_connect")
int skt_connect_exit(struct trace_event_raw_sys_exit *ctx)
{
	if (ctx->ret != -EADDRNOTAVAIL)
		return 0;
	struct task_struct *task = (struct task_struct *)bpf_get_current_task();
	__u32 inum = BPF_CORE_READ(task, nsproxy, net_ns, ns.inum);
	struct netns_stats *s = stats_for(inum);
	if (s)
		__sync_fetch_and_add(&s->eaddrnotavail, 1);
	return 0;
}

static __always_inline __u32 log2_bucket(__u32 v)
{
	__u32 b = 0;
#pragma unroll
	for (int i = 0; i < RTT_BUCKETS - 1; i++) {
		if (v >= 2) {
			v >>= 1;
			b++;
		}
	}
	return b;
}

SEC("tp_btf/tcp_retransmit_skb")
int BPF_PROG(skt_retransmit, const struct sock *sk, const struct sk_buff *skb)
{
	__u32 inum = BPF_CORE_READ(sk, __sk_common.skc_net.net, ns.inum);
	const struct tcp_sock *tp = (const struct tcp_sock *)sk;
	__u32 srtt = BPF_CORE_READ(tp, srtt_us) >> 3;
	__u8 chrono = BPF_CORE_READ_BITFIELD_PROBED(tp, chrono_type);
	struct netns_stats *s = stats_for(inum);
	if (!s)
		return 0;
	__sync_fetch_and_add(&s->retrans, 1);
	if (chrono >= 2)
		__sync_fetch_and_add(&s->wnd_limited, 1);
	__u32 b = log2_bucket(srtt);
	if (b < RTT_BUCKETS)
		__sync_fetch_and_add(&s->rtt[b], 1);
	return 0;
}

char LICENSE[] SEC("license") = "Dual BSD/GPL";
