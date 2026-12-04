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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"hypersurgery.dev/skt-operator/internal/bpf"
)

// fakeBPF hands out cumulative eBPF stats per netns, like the kernel map.
type fakeBPF struct {
	stats  map[uint64]bpf.Stats
	pruned map[uint64]bool
}

func (f *fakeBPF) Stats() (map[uint64]bpf.Stats, error) { return f.stats, nil }
func (f *fakeBPF) Prune(live map[uint64]bool) error     { f.pruned = live; return nil }

const hostIno = 4026531840

func TestAgentWithBPF(t *testing.T) {
	f := newFakeNode(t)
	f.write(t, "sys/net/ipv4/ip_local_port_range", "32768\t60999")
	f.write(t, "sys/net/ipv4/tcp_tw_reuse", "2")
	f.write(t, "sys/net/ipv4/tcp_congestion_control", "cubic")
	f.write(t, "sys/net/ipv4/tcp_available_congestion_control", "reno cubic")
	f.write(t, "sys/net/core/default_qdisc", "fq_codel")
	f.write(t, "sys/net/ipv4/tcp_slow_start_after_idle", "1")
	for _, m := range []string{"tcp_bbr", "sch_fq"} {
		if err := os.MkdirAll(filepath.Join(f.sys, "module", m), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fb := &fakeBPF{stats: map[uint64]bpf.Stats{}}
	a := &Agent{Proc: f.proc, Sys: f.sys, Node: "n1", Interval: 10 * time.Second, Log: logr.Discard(), BPF: fb}
	at := time.Unix(3_000_000, 0)
	var cum bpf.Stats
	for i := range MinWindows + 1 {
		// per 10 s window: 20 EADDRNOTAVAIL, 40 retransmits at ~90 ms RTT (bucket 16), 30 of them window-limited
		cum.Eaddrnotavail += 20
		cum.Retrans += 40
		cum.WndLimited += 30
		cum.RTT[16] += 38
		cum.RTT[9] += 2
		fb.stats[hostIno] = cum
		f.write(t, "1/net/netstat", fmt.Sprintf(m4Netstat, 0, 0, 0, 0))
		f.write(t, "1/net/snmp", fmt.Sprintf(m4Snmp, 20000*i, 400*i)) // 2% retransmits
		a.Sample(at.Add(time.Duration(i) * 10 * time.Second))
	}
	r := a.Report()
	if r.CountersOnly {
		t.Error("report must say eBPF is on")
	}
	sym := map[string]Symptom{}
	for _, s := range r.Symptoms {
		sym[s.Detector] = s
	}
	d4, d6 := sym[DetEphemeralPorts], sym[DetRetransmits]
	if !d4.Active || d4.Rates[CtrEaddrnotavail] != 2 {
		t.Errorf("D4 from EADDRNOTAVAIL alone: %+v", d4)
	}
	if !d6.Active || d6.Gauges[GaugeRTTms] < 65 || d6.Gauges[GaugeRTTms] > 131 || d6.Gauges[GaugeWndLimited] != 0.75 {
		t.Errorf("D6 gauges: %+v", d6)
	}
	if d6.Note != "" {
		t.Errorf("D6 note with gauges: %q", d6.Note)
	}
	got := map[string]string{}
	for _, rc := range r.Recommendations {
		got[rc.Key] = rc.To
	}
	for k, v := range map[string]string{KeyPortRange: widerDefaultRange, KeyTwReuse: "1", KeyCongestion: "bbr",
		KeyDefaultQdisc: "fq", KeySlowStartIdle: "0"} {
		if got[k] != v {
			t.Errorf("%s: got %q want %q (all %v)", k, got[k], v, got)
		}
	}
	if !fb.pruned[hostIno] || len(fb.pruned) != 2 {
		t.Errorf("prune got the live namespaces wrong: %v", fb.pruned)
	}

	// a quiet window keeps the last gauges instead of dropping to zero
	fb.stats[hostIno] = cum
	a.Sample(at.Add(time.Duration(MinWindows+1) * 10 * time.Second))
	for _, s := range a.Report().Symptoms {
		if s.Detector == DetRetransmits && s.Gauges[GaugeRTTms] == 0 {
			t.Error("gauges dropped in a window without retransmits")
		}
	}
}
