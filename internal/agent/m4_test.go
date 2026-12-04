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
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

// widerDefaultRange is the default 32768–60999 doubled.
const widerDefaultRange = "9072 65535"

const tcpHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

// tcpLines are TIME_WAIT (06) sockets from local ports to remote; one ESTABLISHED (01) socket is added.
func tcpLines(local, remote string, n int) string {
	var b strings.Builder
	b.WriteString(tcpHeader)
	for i := range n {
		fmt.Fprintf(&b, "%4d: %s:%04X %s 06 00000000:00000000 03:00000F4D 00000000 0 0 0 3\n", i, local, 32768+i, remote)
	}
	fmt.Fprintf(&b, "%4d: %s:1F90 %s 01 00000000:00000000 00:00000000 00000000 0 0 12345 1\n", n, local, remote)
	return b.String()
}

func TestParseTCPTable(t *testing.T) {
	var tw TimeWait
	// 10.0.0.5:80 over IPv4, and the same endpoint v4-mapped over IPv6: one destination
	if err := ParseTCPTable(strings.NewReader(tcpLines("0100000A", "0500000A:0050", 3)), &tw); err != nil {
		t.Fatal(err)
	}
	v6 := tcpLines("00000000000000000000000001000000", "0000000000000000FFFF00000500000A:0050", 2) +
		"   9: 00000000000000000000000001000000:1F90 B80D0120000000000000000001000000:01BB 06 0 0 0 0 0 0 0 0\n"
	if err := ParseTCPTable(strings.NewReader(v6), &tw); err != nil {
		t.Fatal(err)
	}
	dest, n := tw.Busiest()
	if dest != "10.0.0.5:80" || n != 5 || tw.Total != 6 || tw.ByDest["[2001:db8::1]:443"] != 1 {
		t.Fatalf("busiest %s %d, total %d, %v", dest, n, tw.Total, tw.ByDest)
	}
	if err := ParseTCPTable(strings.NewReader(tcpHeader+"0: 0100000A:1 XYZ:0050 06\n"), &tw); err == nil {
		t.Error("a bad address must fail")
	}
}

func TestSteps(t *testing.T) {
	for _, c := range []struct {
		lo, hi uint64
		want   string
		ok     bool
	}{
		{32768, 60999, widerDefaultRange, true},
		{9072, 65535, "1024 65535", true},
		{1024, 65535, "", false},
		{60000, 61023, "63488 65535", true},
	} {
		got, ok := WiderPortRange(c.lo, c.hi)
		if got != c.want || ok != c.ok {
			t.Errorf("WiderPortRange(%d, %d) = %q %v, want %q %v", c.lo, c.hi, got, ok, c.want, c.ok)
		}
		if ok && portRange(got, 0) != nil {
			t.Errorf("%q fails the applier's check", got)
		}
	}
	mem := uint64(8 << 30) // 8 GiB: 10% = 209715 pages
	if got, ok := DoubleTCPMem("92160 122880 184320", mem); !ok || got != "184320 209715 209715" {
		t.Errorf("DoubleTCPMem = %q %v", got, ok)
	} else if err := tcpMem(got, mem); err != nil {
		t.Errorf("%q fails the applier's check: %v", got, err)
	}
	if _, ok := DoubleTCPMem("1 2 209715", mem); ok {
		t.Error("tcp_mem at the cap must not grow")
	}
	if got, ok := DoubleBufMax("4096 131072 6291456"); !ok || got != "4096 131072 12582912" {
		t.Errorf("DoubleBufMax = %q %v", got, ok)
	}
	if _, ok := DoubleBufMax("4096 131072 67108864"); ok {
		t.Error("tcp_rmem at 64 MiB must not grow")
	}
}

const m4Netstat = `TcpExt: ListenOverflows ListenDrops TCPMemoryPressures TCPAbortOnMemory PruneCalled RcvPruned
TcpExt: 0 0 %d %d %d %d
`

const m4Snmp = `Tcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens OutSegs RetransSegs
Tcp: 1 200 120000 -1 10 %d %d
`

func TestAgentM4Detectors(t *testing.T) {
	f := newFakeNode(t)
	f.write(t, "1/net/tcp", tcpLines("0100000A", "0500000A:0050", 20000)) // 71% of 32768–60999
	f.write(t, "sys/net/ipv4/ip_local_port_range", "32768\t60999")
	f.write(t, "sys/net/ipv4/tcp_tw_reuse", "2")
	f.write(t, "sys/net/ipv4/tcp_mem", "92160\t122880\t184320")
	f.write(t, "sys/net/ipv4/tcp_rmem", "4096\t131072\t6291456")
	f.write(t, "meminfo", "MemTotal: 8388608 kB\n")
	a := &Agent{Proc: f.proc, Sys: f.sys, Node: "n1", Interval: 10 * time.Second, Log: logr.Discard()}
	at := time.Unix(2_000_000, 0)
	for i := range MinWindows + 1 {
		f.write(t, "1/net/netstat", fmt.Sprintf(m4Netstat, i, i, 20*i, 5*i))
		f.write(t, "1/net/snmp", fmt.Sprintf(m4Snmp, 10000*i, 500*i)) // 5% retransmits
		a.Sample(at.Add(time.Duration(i) * 10 * time.Second))
	}
	r := a.Report()
	sym := map[string]Symptom{}
	for _, s := range r.Symptoms {
		sym[s.Detector] = s
	}
	for _, d := range []string{DetEphemeralPorts, DetSocketMemory, DetRetransmits} {
		if !sym[d].Active {
			t.Errorf("%s not active: %+v", d, r.Symptoms)
		}
	}
	if sym[DetListenQueue].Active {
		t.Error("listen-queue must stay quiet")
	}
	if !strings.Contains(sym[DetEphemeralPorts].Note, "TIME_WAIT to 10.0.0.5:80: 20000 of 28232") {
		t.Errorf("D4 note %q", sym[DetEphemeralPorts].Note)
	}
	if !strings.Contains(sym[DetRetransmits].Note, "eBPF") {
		t.Errorf("D6 note %q", sym[DetRetransmits].Note)
	}
	got := map[string]Recommendation{}
	for _, rc := range r.Recommendations {
		got[rc.Key] = rc
	}
	for k, v := range map[string]string{
		KeyPortRange: widerDefaultRange, KeyTwReuse: "1", KeyTCPMem: "184320 209715 209715",
		KeyTCPRmem: "4096 131072 12582912",
	} {
		if got[k].To != v {
			t.Errorf("%s: got %+v want %q", k, got[k], v)
		}
		if p, _ := ParamFor(k); p.Check(v, 8<<30) != nil {
			t.Errorf("%s=%s fails the applier's check", k, v)
		}
	}
	if got[KeyTCPMem].From != "92160 122880 184320" || !strings.Contains(got[KeyPortRange].Reason, "connection pool") {
		t.Errorf("from/reason: %+v %+v", got[KeyTCPMem], got[KeyPortRange])
	}
	if _, ok := got[KeyCongestion]; ok {
		t.Error("no bbr without RTT")
	}
}

// D6 with the eBPF gauges: a long, window-limited path gets bbr, fq and slow_start_after_idle=0.
func TestRetransmitsLongPath(t *testing.T) {
	f := newFakeNode(t)
	f.write(t, "sys/net/ipv4/tcp_congestion_control", "cubic")
	f.write(t, "sys/net/ipv4/tcp_available_congestion_control", "reno cubic bbr")
	f.write(t, "sys/net/core/default_qdisc", "fq_codel")
	f.write(t, "sys/net/ipv4/tcp_slow_start_after_idle", "1")
	if err := os.MkdirAll(filepath.Join(f.sys, "module/sch_fq"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &Agent{Proc: f.proc, Sys: f.sys, Log: logr.Discard()}
	a.init()
	s := &Series{Detector: DetRetransmits, Rates: map[string]float64{CtrOutSegs: 1000, CtrRetransSegs: 30}}
	host := seriesMeta{host: true}
	s.Gauges = map[string]float64{GaugeRTTms: 5, GaugeWndLimited: 0.9}
	if out := a.recommendM4(s, host, ""); len(out) != 0 {
		t.Errorf("short path: %+v", out)
	}
	s.Gauges = map[string]float64{GaugeRTTms: 80, GaugeWndLimited: 0.7}
	got := map[string]string{}
	for _, r := range a.recommendM4(s, host, "") {
		got[r.Key] = r.To
	}
	want := map[string]string{KeyCongestion: "bbr", KeyDefaultQdisc: "fq", KeySlowStartIdle: "0"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v want %v", got, want)
	}
}
