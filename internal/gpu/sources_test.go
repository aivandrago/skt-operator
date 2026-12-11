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

package gpu

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const bus3b = "0000:3b:00"

func TestParseXID(t *testing.T) {
	for _, tc := range []struct {
		msg   string
		ok    bool
		bus   string
		xid   int
		class string
	}{
		{"NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, name=python, GPU has fallen off the bus.", true, bus3b, 79,
			XIDHardware},
		{"NVRM: Xid (PCI:0000:3B:00.0): 48, An uncorrectable double bit error", true, bus3b, 48, XIDHardware},
		{"NVRM: Xid (PCI:0001:c1:00): 13, pid=9, name=x, Graphics SM Warp Exception", true, "0001:c1:00", 13,
			XIDApplication},
		{"NVRM: Xid (PCI:0000:01:00): 31, pid=1, MMU Fault", true, "0000:01:00", 31, XIDApplication},
		{"NVRM: Xid (PCI:0000:01:00): 1000, new", true, "0000:01:00", 1000, XIDUnknown},
		{"NVRM: GPU 0000:07:00.0: GPU has fallen off the bus.", false, "", 0, ""},
		{"eth0: link up", false, "", 0, ""},
	} {
		ev, ok := ParseXID(tc.msg)
		if ok != tc.ok || ev.BusID != tc.bus || ev.XID != tc.xid || ev.Class != tc.class {
			t.Errorf("%q: got %+v ok=%v", tc.msg, ev, ok)
		}
	}
}

func TestNormalizeBusID(t *testing.T) {
	for in, want := range map[string]string{
		"00000000:3B:00.0": bus3b,
		bus3b:              bus3b,
		"PCI:0000:3b:00":   "0000:3b:00",
		"00000001:C1:00.0": "0001:c1:00",
		"garbage":          "garbage",
	} {
		if got := NormalizeBusID(in); got != want {
			t.Errorf("NormalizeBusID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKmsgFixture(t *testing.T) {
	f, err := os.Open("testdata/kmsg.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	boot := time.Unix(1_000_000, 0)
	k := &KernelLog{Boot: boot}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		since, msg, ok := ParseKmsgRecord(sc.Text())
		if !ok {
			t.Fatalf("not a kmsg record: %q", sc.Text())
		}
		k.add(since, msg)
	}
	evs := k.Drain()
	if len(evs) != 6 {
		t.Fatalf("got %d XIDs, want 6: %+v", len(evs), evs)
	}
	if evs[0].XID != 79 || evs[0].BusID != "0000:07:00" || !evs[0].At.Equal(boot.Add(2*time.Hour)) ||
		!strings.Contains(evs[0].Message, "fallen off the bus") {
		t.Errorf("first XID: %+v", evs[0])
	}
	classes := map[string]int{}
	for _, e := range evs {
		classes[e.Class]++
	}
	if classes[XIDHardware] != 3 || classes[XIDApplication] != 2 || classes[XIDUnknown] != 1 {
		t.Errorf("classes %v", classes)
	}
	if len(k.Drain()) != 0 {
		t.Error("Drain did not empty the buffer")
	}
}

func TestKmsgRecordContinuation(t *testing.T) {
	since, msg, ok := ParseKmsgRecord("4,7,1500000,-;NVRM: Xid (PCI:0000:07:00): 79, x\n SUBSYSTEM=pci\n")
	if !ok || since != 1500*time.Millisecond || msg != "NVRM: Xid (PCI:0000:07:00): 79, x" {
		t.Errorf("got %v %q %v", since, msg, ok)
	}
	if _, _, ok := ParseKmsgRecord("no header"); ok {
		t.Error("accepted a line without ';'")
	}
}

func TestSyslogDedup(t *testing.T) {
	dump, err := os.ReadFile("testdata/syslog.txt")
	if err != nil {
		t.Fatal(err)
	}
	k := &KernelLog{Boot: time.Unix(0, 0)}
	last := k.addSyslog(dump, -1)
	if evs := k.Drain(); len(evs) != 2 || evs[1].XID != 13 || !evs[1].At.Equal(time.Unix(7300, 0)) {
		t.Fatalf("first read: %+v", evs)
	}
	// The next READ_ALL returns the same buffer plus one new line: only that line is new.
	dump = append(dump, []byte("<4>[ 7900.500000] NVRM: Xid (PCI:0000:07:00): 94, contained ECC error\n")...)
	k.addSyslog(dump, last)
	if evs := k.Drain(); len(evs) != 1 || evs[0].XID != 94 {
		t.Fatalf("second read: %+v", evs)
	}
}

func TestKernelLogBounded(t *testing.T) {
	k := &KernelLog{MaxEvents: 3}
	for i := range 10 {
		k.add(time.Duration(i)*time.Second, "NVRM: Xid (PCI:0000:07:00): 13, x")
	}
	evs := k.Drain()
	if len(evs) != 3 || !evs[0].At.Equal(time.Time{}.Add(7*time.Second)) {
		t.Fatalf("kept %+v, want the 3 newest", evs)
	}
}

func TestKernelLogMissingDevice(t *testing.T) {
	k := &KernelLog{Path: "/nonexistent/kmsg", Interval: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { k.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for k.State() == "starting" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	// Without the device: syslog(2) when this process may read it, otherwise unavailable. Never a hang.
	if s := k.State(); s != "syslog" && !strings.HasPrefix(s, "unavailable") {
		t.Errorf("state %q", s)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestParseDCGM(t *testing.T) {
	f, err := os.Open("testdata/dcgm-exporter.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	v, err := ParseDCGM(f)
	if err != nil {
		t.Fatal(err)
	}
	g0 := v["GPU-000000a0-0000-4000-8000-000000000000"]
	g1 := v["GPU-000000a1-0000-4000-8000-000000000001"]
	if !g0.SMActive.OK || g0.SMActive.V != 0.03125 || !g0.DRAMActive.OK || g0.TensorActive.OK ||
		g0.EnergyMJ.V != 123456789 {
		t.Errorf("GPU 0: %+v", g0)
	}
	if g1.SMActive.V != 0.874 || g1.TensorActive.V != 0.41 || g1.DRAMActive.OK {
		t.Errorf("GPU 1: %+v", g1)
	}
	if _, ok := v["GPU-000000a2-0000-4000-8000-000000000002"]; ok {
		t.Error("a MIG instance series was taken as a whole GPU")
	}
	if _, err := ParseDCGM(strings.NewReader("this is { not prometheus")); err == nil {
		t.Error("no error for garbage")
	}
}

func TestDCGMScraper(t *testing.T) {
	body, err := os.ReadFile("testdata/dcgm-exporter.txt")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	v, err := (&DCGMScraper{URL: srv.URL + "/metrics"}).Scrape(context.Background())
	if err != nil || len(v) != 2 {
		t.Fatalf("got %d GPUs, err %v", len(v), err)
	}
	if _, err := (&DCGMScraper{URL: srv.URL + "/nope"}).Scrape(context.Background()); err == nil {
		t.Error("no error for a 404")
	}
}

func TestRing(t *testing.T) {
	r := newRing(3)
	if _, ok := r.last(); ok {
		t.Fatal("empty ring has a last sample")
	}
	t0 := time.Unix(0, 0)
	for i := range 5 {
		r.push(Sample{At: t0.Add(time.Duration(i) * time.Second)})
	}
	got := r.since(t0)
	if len(got) != 3 || got[0].At != t0.Add(2*time.Second) || got[2].At != t0.Add(4*time.Second) {
		t.Fatalf("since: %+v", got)
	}
	if len(r.since(t0.Add(4*time.Second))) != 1 || r.oldest() != t0.Add(2*time.Second) {
		t.Error("since/oldest")
	}
}
