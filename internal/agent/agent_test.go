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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

const testUID = "0f8e3c1a-1111-2222-3333-444455556666"

const netstatFmt = `TcpExt: SyncookiesSent ListenOverflows ListenDrops TCPMemoryPressures
TcpExt: 0 %d %d 0
IpExt: InNoRoutes InOctets
IpExt: 0 123456
`

const conntrackFmt = `entries  clashres found new invalid ignore delete delete_list insert insert_failed drop early_drop icmp_error
0000002a 00000000 00000000 00000000 00000000 00000000 00000000 00000000 00000000 %08x %08x 00000000 00000000
0000002a 00000000 00000000 00000000 00000000 00000000 00000000 00000000 00000000 00000000 %08x 00000000 00000000
`

func TestParseNetstat(t *testing.T) {
	m, err := ParseNetstat(strings.NewReader(fmt.Sprintf(netstatFmt, 7, 9)))
	if err != nil {
		t.Fatal(err)
	}
	if m[CtrListenOverflows] != 7 || m[CtrListenDrops] != 9 || m["IpExt.InOctets"] != 123456 {
		t.Fatalf("got %v", m)
	}
	snmp := "Tcp: RtoAlgorithm MaxConn ActiveOpens\nTcp: 1 -1 42\n"
	m, err = ParseNetstat(strings.NewReader(snmp))
	if err != nil || m["Tcp.ActiveOpens"] != 42 {
		t.Fatalf("snmp: %v %v", m, err)
	}
	if _, ok := m["Tcp.MaxConn"]; ok {
		t.Fatal("negative values must be skipped")
	}
	if _, err := ParseNetstat(strings.NewReader("TcpExt: A B\nTcpExt: 1\n")); err == nil {
		t.Fatal("want an error on a short value line")
	}
}

func TestParseSoftnet(t *testing.T) {
	in := "0000a000 00000010 00000002 0 0 0 0 0 0 0 0 0 00000000\n00000100 00000001 00000003 0 0 0 0 0 0 0 0 0 00000001\n"
	s, err := ParseSoftnet(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if s.Processed != 0xa100 || s.Dropped != 17 || s.TimeSqueeze != 5 || s.CPUs != 2 {
		t.Fatalf("got %+v", s)
	}
}

func TestParseConntrackStat(t *testing.T) {
	m, err := ParseConntrackStat(strings.NewReader(fmt.Sprintf(conntrackFmt, 3, 16, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if m[CtrCtInsertFailed] != 3 || m[CtrCtDrop] != 17 {
		t.Fatalf("got %v", m)
	}
	if _, ok := m["entries"]; ok {
		t.Fatal("entries is global, must be skipped")
	}
}

func TestParseMemTotal(t *testing.T) {
	v, err := ParseMemTotal(strings.NewReader("MemTotal:        6000000 kB\nMemFree: 1 kB\n"))
	if err != nil || v != 6000000*1024 {
		t.Fatalf("got %d %v", v, err)
	}
}

func TestPodUIDFromCgroup(t *testing.T) {
	cases := map[string]string{
		"0::/kubepods/besteffort/pod0f8e3c1a-1111-2222-3333-444455556666/abc":                                            "0f8e3c1a-1111-2222-3333-444455556666",
		"0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod0f8e3c1a_1111_2222_3333_444455556666.slice/x": testUID,
		"0::/system.slice/k3s.service": "",
	}
	for in, want := range cases {
		if got := PodUIDFromCgroup(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestNextStepAndBounds(t *testing.T) {
	cases := []struct{ cur, lo, hi, want uint64 }{
		{128, 4096, 65535, 4096},    // raised to the lower bound
		{8192, 4096, 65535, 16384},  // ×2
		{40000, 4096, 65535, 65535}, // capped
		{16, 1000, 32768, 1000},
	}
	for _, c := range cases {
		got, ok := NextStep(c.cur, c.lo, c.hi)
		if got != c.want || !ok {
			t.Errorf("NextStep(%d,%d,%d) = %d,%v want %d", c.cur, c.lo, c.hi, got, ok, c.want)
		}
	}
	if _, ok := NextStep(65535, 4096, 65535); ok {
		t.Error("at the upper bound nothing can be proposed")
	}
	// 6 GB RAM: 2% / 300 B ≈ 400k entries
	if got := ConntrackCap(6 << 30); got < 400000 || got > 450000 {
		t.Errorf("ConntrackCap(6 GiB) = %d", got)
	}
	for _, p := range Catalogue {
		if IsTierC(p.Key) {
			t.Errorf("catalogue key %s is tier C", p.Key)
		}
	}
	if !IsTierC("net.ipv4.conf.eth0.rp_filter") || !IsTierC("vm.overcommit_memory") {
		t.Error("tier C keys not recognised")
	}
}

func TestSeriesHysteresis(t *testing.T) {
	s := &Series{Detector: DetSoftnet}
	at := time.Unix(1000, 0)
	var dropped uint64
	step := func(delta uint64) bool {
		at = at.Add(10 * time.Second)
		dropped += delta
		return s.Observe(at, map[string]uint64{CtrSoftnetDropped: dropped, CtrTimeSqueeze: 0}, nil)
	}
	step(0) // baseline
	for i := range MinWindows - 1 {
		if step(100) || s.Active {
			t.Fatalf("active too early at window %d", i)
		}
	}
	if !step(100) || !s.Active || s.Activations != 1 {
		t.Fatal("want active after MinWindows windows above")
	}
	if s.Rates[CtrSoftnetDropped] != 10 {
		t.Fatalf("rate %v", s.Rates)
	}
	for range ClearWindows - 1 {
		step(0)
	}
	if !s.Active {
		t.Fatal("cleared too early")
	}
	step(0)
	if s.Active {
		t.Fatal("want cleared after ClearWindows windows below")
	}
	// one window above and a counter reset never activate
	step(100)
	dropped = 0
	step(0)
	if s.Active || s.Activations != 1 {
		t.Fatal("unexpected activation")
	}
}

// fakeNode builds a procfs/sysfs tree with a host namespace (PID 1) and one pod namespace (PID 200).
type fakeNode struct{ proc, sys string }

func newFakeNode(t *testing.T) fakeNode {
	t.Helper()
	root := t.TempDir()
	f := fakeNode{proc: filepath.Join(root, "proc"), sys: filepath.Join(root, "sys")}
	f.pid(t, 1, 4026531840, "0::/init.scope")
	f.pid(t, 200, 4026532999, "0::/kubepods/besteffort/pod"+testUID+"/c1")
	f.pid(t, 201, 4026532999, "0::/kubepods/besteffort/pod"+testUID+"/c2")
	f.write(t, "sys/kernel/osrelease", "6.12.0-test")
	f.write(t, "sys/net/core/somaxconn", "4096")
	f.write(t, "sys/net/ipv4/tcp_max_syn_backlog", "4096")
	f.write(t, "sys/net/core/netdev_max_backlog", "16")
	f.write(t, "sys/net/core/netdev_budget", "300")
	f.write(t, "sys/net/netfilter/nf_conntrack_max", "4096")
	f.write(t, "sys/net/netfilter/nf_conntrack_count", "4000")
	f.write(t, "meminfo", "MemTotal: 6000000 kB\n")
	if err := os.MkdirAll(filepath.Join(f.sys, "module/nf_conntrack/parameters"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.sys, "module/nf_conntrack/parameters/hashsize"), []byte("1024\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.counters(t, 0, 0, 0)
	return f
}

func (f fakeNode) pid(t *testing.T, pid int, inode uint64, cgroup string) {
	t.Helper()
	d := filepath.Join(f.proc, fmt.Sprint(pid))
	if err := os.MkdirAll(filepath.Join(d, "ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fmt.Sprintf("net:[%d]", inode), filepath.Join(d, "ns/net")); err != nil {
		t.Fatal(err)
	}
	f.write(t, fmt.Sprintf("%d/cgroup", pid), cgroup)
}

func (f fakeNode) write(t *testing.T, rel, content string) {
	t.Helper()
	p := filepath.Join(f.proc, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// counters sets host listen overflows, softnet drops and conntrack drops (cumulative).
func (f fakeNode) counters(t *testing.T, overflows, softnetDropped, ctDrops uint64) {
	t.Helper()
	f.write(t, "1/net/netstat", fmt.Sprintf(netstatFmt, overflows, overflows))
	f.write(t, "200/net/netstat", fmt.Sprintf(netstatFmt, 0, 0))
	f.write(t, "201/net/netstat", fmt.Sprintf(netstatFmt, 0, 0))
	f.write(t, "1/net/softnet_stat", fmt.Sprintf("00001000 %08x 00000000 0 0 0 0 0 0 0 0 0 00000000\n", softnetDropped))
	f.write(t, "1/net/stat/nf_conntrack", fmt.Sprintf(conntrackFmt, 0, ctDrops, 0))
}

type staticPods map[string]PodRef

func (s staticPods) Pod(uid string) (PodRef, bool) { r, ok := s[uid]; return r, ok }

func TestAgentDetectsAndRecommends(t *testing.T) {
	f := newFakeNode(t)
	a := &Agent{Proc: f.proc, Sys: f.sys, Node: "n1", Interval: 10 * time.Second, Log: logr.Discard(),
		Pods: staticPods{testUID: {Namespace: "web", Name: "api-0"}}}
	at := time.Unix(1_000_000, 0)
	a.Sample(at)
	r := a.Report()
	if r.Namespaces != 2 || len(r.Symptoms) != 0 || r.Kernel != "6.12.0-test" || r.Mode != "observe" {
		t.Fatalf("idle node: %+v", r)
	}
	for i := 1; i <= MinWindows; i++ {
		f.counters(t, uint64(i)*500, uint64(i)*1000, uint64(i)*200)
		a.Sample(at.Add(time.Duration(i) * 10 * time.Second))
	}
	r = a.Report()
	active := map[string]bool{}
	for _, s := range r.Symptoms {
		if s.Active {
			active[s.Detector] = true
		}
	}
	for _, d := range []string{DetListenQueue, DetConntrack, DetSoftnet} {
		if !active[d] || r.Activations[d] != 1 {
			t.Errorf("%s not active: %+v", d, r.Symptoms)
		}
	}
	want := map[string]string{
		KeySomaxconn: "8192", KeySynBacklog: "8192", KeyNetdevBacklog: "1000",
		KeyConntrackMax: "8192", KeyConntrackHash: "2048",
	}
	got := map[string]string{}
	for _, rec := range r.Recommendations {
		got[rec.Key] = rec.To
		if rec.Tier != "A" || rec.Scope != ScopeNode {
			t.Errorf("recommendation %+v", rec)
		}
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q want %q (all %v)", k, got[k], v, got)
		}
	}

	srv := httptest.NewServer(Handler(a))
	defer srv.Close()
	body := get(t, srv.URL+"/metrics")
	for _, s := range []string{
		`hs_skt_symptom_active{detector="softnet"`,
		`hs_skt_symptom_activations_total{detector="conntrack",node="n1"} 1`,
		`hs_skt_parameter_value{backend="sysctl",device="",key="net.core.netdev_max_backlog",node="n1",scope="node"} 16`,
		`hs_skt_recommendations{id="softnet/sysctl:net.core.netdev_max_backlog@node",node="n1",tier="A"} 1`,
		`hs_skt_symptom_rate{counter="dropped",detector="softnet",netns="4026531840",node="n1",pod=""} 100`,
		`pod="web/api-0"`,
	} {
		if !strings.Contains(body, s) {
			t.Errorf("metrics missing %s", s)
		}
	}
	if !strings.Contains(get(t, srv.URL+"/report"), `"mode": "observe"`) {
		t.Error("report")
	}
}

func get(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
