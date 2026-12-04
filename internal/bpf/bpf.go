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

// Package bpf loads the agent's eBPF probes (skt.bpf.c): connect() EADDRNOTAVAIL for D4 and a
// retransmit sampler (RTT histogram, window-limited share) for D6. They need BTF (CO-RE); without it
// Load fails and the agent runs counters-only.
package bpf

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
)

// object is skt.bpf.c compiled by hack/bpf-build.sh (little-endian, CO-RE).
//
//go:embed skt_bpfel.o
var object []byte

// RTTBuckets is the number of log2 buckets of the RTT histogram: bucket i holds RTTs in [2^i, 2^(i+1)) µs.
const RTTBuckets = 24

// Stats are the cumulative counters of one network namespace; the layout matches struct netns_stats.
type Stats struct {
	Eaddrnotavail uint64
	Retrans       uint64
	WndLimited    uint64
	RTT           [RTTBuckets]uint64
}

// Probes are the loaded and attached programs.
type Probes struct {
	coll  *ebpf.Collection
	links []link.Link
	stats *ebpf.Map
}

// Load loads the object and attaches both probes. Close releases them.
func Load() (*Probes, error) {
	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("memlock: %w", err)
	}
	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(object))
	if err != nil {
		return nil, fmt.Errorf("bpf object: %w", err)
	}
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		return nil, fmt.Errorf("load (needs BTF and CAP_BPF/CAP_SYS_ADMIN): %w", err)
	}
	p := &Probes{coll: coll, stats: coll.Maps["skt_stats"]}
	l, err := link.Tracepoint("syscalls", "sys_exit_connect", coll.Programs["skt_connect_exit"], nil)
	if err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("attach sys_exit_connect: %w", err)
	}
	p.links = append(p.links, l)
	l, err = link.AttachTracing(link.TracingOptions{Program: coll.Programs["skt_retransmit"]})
	if err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("attach tcp_retransmit_skb: %w", err)
	}
	p.links = append(p.links, l)
	return p, nil
}

// Stats returns the counters per network namespace inode.
func (p *Probes) Stats() (map[uint64]Stats, error) {
	out := map[uint64]Stats{}
	var key uint32
	var val Stats
	it := p.stats.Iterate()
	for it.Next(&key, &val) {
		out[uint64(key)] = val
	}
	return out, it.Err()
}

// Prune drops the entries of namespaces that no longer exist.
func (p *Probes) Prune(live map[uint64]bool) error {
	var key uint32
	var val Stats
	var gone []uint32
	it := p.stats.Iterate()
	for it.Next(&key, &val) {
		if !live[uint64(key)] {
			gone = append(gone, key)
		}
	}
	var errs []error
	for _, k := range gone {
		if err := p.stats.Delete(k); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, it.Err())...)
}

// Close detaches the probes and frees the maps.
func (p *Probes) Close() error {
	errs := make([]error, 0, len(p.links))
	for _, l := range p.links {
		errs = append(errs, l.Close())
	}
	p.coll.Close()
	return errors.Join(errs...)
}

// MedianRTTms is the median of a histogram (counts per log2 bucket) in milliseconds, taken at the
// geometric middle of the median bucket; 0 when the histogram is empty.
func MedianRTTms(hist []uint64) float64 {
	var total uint64
	for _, c := range hist {
		total += c
	}
	if total == 0 {
		return 0
	}
	var seen uint64
	for i, c := range hist {
		seen += c
		if 2*seen >= total {
			return float64(uint64(1)<<i) * 1.4142135623730951 / 1000
		}
	}
	return 0
}
