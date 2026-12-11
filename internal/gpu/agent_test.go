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

package gpu_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"hypersurgery.dev/skt-operator/internal/gpu"
	"hypersurgery.dev/skt-operator/internal/gpu/fake"
)

// clock is an injectable time source.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

type fakePods struct {
	m   map[string][]gpu.PodRef
	err error
}

func (f *fakePods) GPUPods(context.Context) (map[string][]gpu.PodRef, error) { return f.m, f.err }

type fakeDCGM struct{ v map[string]gpu.DCGMValues }

func (f *fakeDCGM) Scrape(context.Context) (map[string]gpu.DCGMValues, error) { return f.v, nil }

type fakeXIDs struct {
	mu  sync.Mutex
	evs []gpu.XIDEvent
}

func (f *fakeXIDs) push(e gpu.XIDEvent) { f.mu.Lock(); f.evs = append(f.evs, e); f.mu.Unlock() }
func (f *fakeXIDs) State() string       { return "syslog" }
func (f *fakeXIDs) Drain() []gpu.XIDEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.evs
	f.evs = nil
	return out
}

func newAgent(lib gpu.Library) (*gpu.Agent, *clock) {
	c := &clock{t: t0}
	return &gpu.Agent{Lib: lib, Node: "gpu-node-1", Version: "test", Interval: iv, Now: c.now, Log: logr.Discard()}, c
}

// run takes n samples, advancing the clock by the interval before each.
func run(a *gpu.Agent, c *clock, n int) {
	for range n {
		c.t = c.t.Add(iv)
		a.Sample(context.Background())
	}
}

func findings(r gpu.Report, det string) []gpu.Finding {
	var out []gpu.Finding
	for _, f := range r.Findings {
		if f.Detector == det {
			out = append(out, f)
		}
	}
	return out
}

func TestReadSampleA100(t *testing.T) {
	lib := fake.A100Node()
	if err := lib.Init(); err != nil {
		t.Fatal(err)
	}
	d, err := lib.DeviceByIndex(3)
	if err != nil {
		t.Fatal(err)
	}
	caps := map[string]string{}
	inv, err := gpu.ReadInventory(d, 3, caps)
	if err != nil || inv.Architecture != "Ampere" || inv.PCIBusID != "00000000:37:00.0" || inv.Virtualization != "none" ||
		!inv.MinorNumber.OK || inv.MinorNumber.V != 3 {
		t.Fatalf("inventory %+v %v", inv, err)
	}
	s := gpu.ReadSample(d, t0, caps)
	if !s.LimitMW.OK || s.LimitMW.V != 400_000 || !s.MaxMW.OK || s.MinMW.V != 100_000 || !s.Rows.OK ||
		s.GenMax.V != 4 || s.Reasons.V != gpu.ReasonGpuIdle {
		t.Errorf("sample %+v", s)
	}
	for k, v := range caps {
		if v != gpu.CapOK {
			t.Errorf("A100 capability %s = %s", k, v)
		}
	}
}

func TestReadSampleVGPU(t *testing.T) {
	lib := fake.VGPUGuest()
	_ = lib.Init()
	d, _ := lib.DeviceByIndex(0)
	caps := map[string]string{}
	inv, err := gpu.ReadInventory(d, 0, caps)
	if err != nil || inv.Virtualization != "vgpu" {
		t.Fatalf("inventory %+v %v", inv, err)
	}
	s := gpu.ReadSample(d, t0, caps)
	if s.PowerMW.OK || s.LimitMW.OK || s.MinMW.OK || s.MaxMW.OK || s.Reasons.OK || s.Gen.OK || s.GenMax.OK || s.Rows.OK {
		t.Errorf("denied values present: %+v", s)
	}
	if !s.Util.OK || !s.Mem.OK || !s.TempC.OK {
		t.Errorf("readable values missing: %+v", s)
	}
	if caps[gpu.CapPowerLimit] != gpu.CapNoPermission || caps[gpu.CapPower] != gpu.CapNotSupported ||
		caps[gpu.CapUtilization] != gpu.CapOK {
		t.Errorf("capabilities %v", caps)
	}
}

func TestReadSampleError(t *testing.T) {
	lib := fake.L4Node()
	_ = lib.Init()
	d := lib.Devices[0]
	d.Errs[fake.GTemperature] = gpu.Error{Code: 15} // GPU is lost
	caps := map[string]string{}
	s := gpu.ReadSample(d, t0, caps)
	if s.TempC.OK || caps[gpu.CapTemperature] != "error: GPU is lost" || caps[gpu.CapRemappedRows] != gpu.CapNotSupported {
		t.Errorf("caps %v", caps)
	}
	if !gpu.Unsupported(gpu.ErrNoPermission) || gpu.Unsupported(gpu.Error{Code: 15}) || !errors.Is(gpu.Error{Code: 3},
		gpu.ErrNotSupported) {
		t.Error("Unsupported")
	}
}

// TestAgentA100 runs an 8-GPU node for 70 minutes: GPU 0 allocated and idle (GD1 with DCGM), GPU 1 allocated
// and busy, GPU 2 power-capped below its default under load (GD2), GPU 3 an XID 79, the rest unallocated
// and idle (their links downtrained: no GD6).
func TestAgentA100(t *testing.T) {
	lib := fake.A100Node()
	u := func(i int) string { return lib.Devices[i].UUIDv }
	pods := &fakePods{m: map[string][]gpu.PodRef{
		u(0): {{Namespace: "ml", Name: "notebook-7", Container: "jupyter"}},
		u(1): {{Namespace: "ml", Name: "trainer-0", Container: "main"}},
		u(2): {{Namespace: "ml", Name: "infer-1", Container: "server"}},
	}}
	dcgm := &fakeDCGM{v: map[string]gpu.DCGMValues{
		u(0): {SMActive: gpu.Some(0.02)},
		u(1): {SMActive: gpu.Some(0.9), TensorActive: gpu.Some(0.6)},
	}}
	xids := &fakeXIDs{}
	a, c := newAgent(lib)
	a.Pods, a.DCGM, a.XIDs = pods, dcgm, xids
	fake.Busy(lib.Devices[1], 95)
	fake.Busy(lib.Devices[2], 90)
	lib.Devices[2].Set(func(d *fake.Device) { d.LimitMW = 250_000; d.Reasons = gpu.ReasonSwPowerCap })

	run(a, c, 3)
	r := a.Report()
	if r.Sources.NVML.State != gpu.SourceOK || r.Driver != "550.127.05" || r.CUDA != "12.4" || len(r.GPUs) != 8 {
		t.Fatalf("report %+v", r)
	}
	if r.GPUs[0].Detectors[gpu.DetIdleAllocation] != gpu.StatusWarmingUp || len(r.Findings) != 0 {
		t.Errorf("findings before the windows filled: %+v", r.Findings)
	}
	xids.push(gpu.XIDEvent{At: c.t, BusID: "0000:37:00", XID: 79, Class: gpu.XIDHardware, Message: "fallen off the bus"})
	xids.push(gpu.XIDEvent{At: c.t, BusID: "0000:99:00", XID: 79, Class: gpu.XIDHardware})
	run(a, c, 30)
	r = a.Report()
	if f := findings(r, gpu.DetPowerThrottle); len(f) != 1 || f[0].Index != 2 || f[0].Tier != gpu.TierA ||
		len(f[0].Pods) != 1 || f[0].Pods[0] != "ml/infer-1" {
		t.Errorf("GD2: %+v", f)
	}
	health := findings(r, gpu.DetHealth)
	if len(health) != 2 || health[0].GPU != "PCI:0000:99:00" || health[0].Index != -1 || health[1].Index != 3 {
		t.Fatalf("GD8: %+v", health)
	}
	if r.Findings[0].Detector != gpu.DetHealth {
		t.Errorf("hardware faults not first: %+v", r.Findings[0])
	}
	if len(findings(r, gpu.DetPCIeLink)) != 0 || len(findings(r, gpu.DetIdleAllocation)) != 0 {
		t.Errorf("unexpected findings: %+v", r.Findings)
	}
	since := health[1].Since

	run(a, c, 360) // one hour more
	checkAfterHour(t, a.Report(), since)

	// The pod leaves: GD1 clears, and its idle counter goes away.
	delete(pods.m, u(0))
	run(a, c, 1)
	if f := findings(a.Report(), gpu.DetIdleAllocation); len(f) != 0 {
		t.Errorf("GD1 after the pod left: %+v", f)
	}

	// XIDs leave the report after the health window.
	c.t = c.t.Add(gpu.HealthWindow)
	run(a, c, 1)
	if f := findings(a.Report(), gpu.DetHealth); len(f) != 0 {
		t.Errorf("GD8 after 24 h: %+v", f)
	}
}

func checkAfterHour(t *testing.T, r gpu.Report, since time.Time) {
	t.Helper()
	idle := findings(r, gpu.DetIdleAllocation)
	if len(idle) != 1 || idle[0].Index != 0 || idle[0].Pods[0] != "ml/notebook-7" || idle[0].Note != "" ||
		!near(idle[0].Evidence["smActiveMean"], 0.02) || !idle[0].Since.Equal(t0.Add(time.Hour)) {
		t.Fatalf("GD1: %+v", idle)
	}
	if f := findings(r, gpu.DetHealth); len(f) != 2 || !f[1].Since.Equal(since) {
		t.Errorf("finding since moved: %+v", f)
	}
	g4 := r.GPUs[4]
	if g4.Detectors[gpu.DetIdleAllocation] != gpu.StatusOK || g4.Detectors[gpu.DetPCIeLink] != gpu.StatusOK ||
		g4.Reading == nil || g4.Reading.PCIeLink != "Gen1 x16 (max Gen4 x16)" || len(g4.Reading.ClockReasons) != 1 {
		t.Errorf("GPU 4: %+v", g4)
	}
	if r.GPUs[1].Detectors[gpu.DetIdleAllocation] != gpu.StatusOK || r.GPUs[1].Reading.TensorActive == nil {
		t.Errorf("GPU 1: %+v", r.GPUs[1])
	}
}

func TestAgentFaultyNode(t *testing.T) {
	lib := fake.FaultyNode()
	a, c := newAgent(lib)
	fake.Busy(lib.Devices[1], 80)
	replays := uint32(100)
	for range 31 {
		replays += 20
		lib.Devices[1].Set(func(d *fake.Device) { d.Replays = replays })
		run(a, c, 1)
	}
	r := a.Report()
	h := findings(r, gpu.DetHealth)
	if len(h) != 1 || h[0].Index != 0 || h[0].Evidence["rowRemapPending"] != 1 || h[0].Evidence["retiredPagesPending"] != 1 {
		t.Errorf("GD8: %+v", h)
	}
	p := findings(r, gpu.DetPCIeLink)
	if len(p) != 1 || p[0].Index != 1 || p[0].Evidence["linkGeneration"] != 3 || !near(p[0].Evidence["replaysPerMinute"], 120) {
		t.Errorf("GD6: %+v", p)
	}
	if r.GPUs[0].Detectors[gpu.DetIdleAllocation] != "insufficient signal: no pod mapping (PodResources API)" {
		t.Errorf("GD1 without PodResources: %q", r.GPUs[0].Detectors[gpu.DetIdleAllocation])
	}
}

func TestAgentVGPU(t *testing.T) {
	lib := fake.VGPUGuest()
	a, c := newAgent(lib)
	a.Pods = &fakePods{m: map[string][]gpu.PodRef{lib.Devices[0].UUIDv: {{Namespace: "a", Name: "b"}}}}
	run(a, c, 400)
	r := a.Report()
	g := r.GPUs[0]
	if g.Virtualization != "vgpu" || g.PowerLimitW != 0 || g.Capabilities[gpu.CapPowerLimit] != gpu.CapNoPermission {
		t.Errorf("vGPU inventory: %+v", g)
	}
	for _, det := range []string{gpu.DetPowerThrottle, gpu.DetPCIeLink} {
		if !strings.HasPrefix(g.Detectors[det], "insufficient signal") {
			t.Errorf("%s on a vGPU: %q", det, g.Detectors[det])
		}
	}
	// Utilization and memory are readable on the guest: GD1 judges it, coarsely.
	idle := findings(r, gpu.DetIdleAllocation)
	if len(idle) != 1 || idle[0].Note == "" {
		t.Errorf("GD1 on an idle vGPU: %+v", idle)
	}
}

func TestAgentWithoutNVML(t *testing.T) {
	lib := fake.H100Node()
	lib.InitErr = errors.New("open libnvidia-ml.so.1: no such file")
	a, c := newAgent(lib)
	xids := &fakeXIDs{}
	a.XIDs = xids
	a.Pods = &fakePods{err: errors.New("dial unix: no such file")}
	xids.push(gpu.XIDEvent{At: t0, BusID: "0000:07:00", XID: 79, Class: gpu.XIDHardware})
	run(a, c, 2)
	r := a.Report()
	if r.Sources.NVML.State != gpu.SourceUnavailable || !strings.Contains(r.Sources.NVML.Detail, "libnvidia-ml") ||
		r.Sources.PodResources.State != gpu.SourceUnavailable || r.Sources.DCGM.State != gpu.SourceDisabled ||
		len(r.GPUs) != 0 || r.Errors["podresources"] != 2 {
		t.Fatalf("report %+v", r)
	}
	// The kernel log still says the GPU fell off the bus.
	if f := findings(r, gpu.DetHealth); len(f) != 1 || f[0].GPU != "PCI:0000:07:00" {
		t.Errorf("XID without NVML: %+v", f)
	}
	// The driver comes up later: the agent picks it up.
	lib.InitErr = nil
	run(a, c, 1)
	if r := a.Report(); r.Sources.NVML.State != gpu.SourceOK || len(r.GPUs) != 1 {
		t.Errorf("after the driver came up: %+v", r.Sources)
	}
}

func TestMetricsAndHandler(t *testing.T) {
	lib := fake.A100Node()
	a, c := newAgent(lib)
	a.Pods = &fakePods{m: map[string][]gpu.PodRef{lib.Devices[0].UUIDv: {{Namespace: "ml", Name: "nb"}}}}
	xids := &fakeXIDs{}
	a.XIDs = xids
	xids.push(gpu.XIDEvent{At: t0, BusID: "0000:07:00", XID: 13, Class: gpu.XIDApplication})
	run(a, c, 5)

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(gpu.Collector{Agent: a})
	if problems, err := testutil.GatherAndLint(reg); err != nil || len(problems) > 0 {
		t.Fatalf("lint: %v %+v", err, problems)
	}
	for name, want := range map[string]int{
		"hs_skt_gpu_info": 8, "hs_skt_gpu_symptom_active": 8 * len(gpu.Detectors), "hs_skt_gpu_health": 8 * 6,
		"hs_skt_gpu_parameter_value": 8, "hs_skt_gpu_energy_joules_total": 8, "hs_skt_gpu_throttle_reason_active": 8 * 7,
		"hs_skt_gpu_pcie_link": 8 * 4, "hs_skt_gpu_idle_seconds_total": 1, "hs_skt_gpu_xid_errors_total": 1,
		"hs_skt_gpu_agent_info": 1,
	} {
		if n, err := testutil.GatherAndCount(reg, name); err != nil || n != want {
			t.Errorf("%s: %d series, want %d (%v)", name, n, want, err)
		}
	}
	idle := `
# HELP hs_skt_gpu_idle_seconds_total Seconds a GPU allocated to the pod was idle (SM active or utilization below the GD1 threshold).
# TYPE hs_skt_gpu_idle_seconds_total counter
hs_skt_gpu_idle_seconds_total{namespace="ml",node="gpu-node-1",pod="nb"} 50
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(idle), "hs_skt_gpu_idle_seconds_total"); err != nil {
		t.Error(err)
	}

	srv := httptest.NewServer(gpu.Handler(a))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/report")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var rep gpu.Report
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Node != "gpu-node-1" || rep.Mode != "observe" || len(rep.GPUs) != 8 || rep.GPUs[0].Pods[0] != "ml/nb" ||
		len(rep.Findings) != 1 || rep.Findings[0].Class != gpu.XIDApplication {
		t.Errorf("report: %s", body)
	}
	for _, key := range []string{`"capabilities"`, `"detectors"`, `"powerDefaultLimitW": 400`, `"pcieLink"`, `"kernelLog"`} {
		if !strings.Contains(string(body), key) {
			t.Errorf("report JSON lacks %s", key)
		}
	}
	for path, code := range map[string]int{"/healthz": 200, "/metrics": 200} {
		resp, err := http.Get(srv.URL + path)
		if err != nil || resp.StatusCode != code {
			t.Errorf("%s: %v %v", path, resp, err)
		}
		_ = resp.Body.Close()
	}
	fresh, _ := newAgent(fake.L4Node())
	srv2 := httptest.NewServer(gpu.Handler(fresh))
	defer srv2.Close()
	resp, err = http.Get(srv2.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("healthz before the first sample: %v %v", resp, err)
	}
	_ = resp.Body.Close()
}
