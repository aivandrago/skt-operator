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
	"math"
	"strings"
	"testing"
	"time"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

const (
	iv  = 10 * time.Second
	gib = uint64(1) << 30
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// near compares evidence values computed with floating point.
func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// window builds n samples 10 s apart, each from base changed by f(i, &s).
func window(n int, base gpu.Sample, f func(i int, s *gpu.Sample)) []gpu.Sample {
	out := make([]gpu.Sample, n)
	for i := range n {
		s := base
		s.At = t0.Add(time.Duration(i) * iv)
		if f != nil {
			f(i, &s)
		}
		out[i] = s
	}
	return out
}

// busyA100 is an A100 under load at its default limit, link at Gen4 x16.
func busyA100() gpu.Sample {
	return gpu.Sample{
		PowerMW: gpu.Some(uint32(320_000)), LimitMW: gpu.Some(uint32(400_000)), DefaultMW: gpu.Some(uint32(400_000)),
		TempC: gpu.Some(uint32(60)), SlowdownC: gpu.Some(uint32(92)), Reasons: gpu.Some(uint64(0)),
		Util: gpu.Some(gpu.Utilization{GPU: 90, Memory: 40}),
		Mem:  gpu.Some(gpu.Memory{Total: 80 * gib, Used: 30 * gib}),
		Gen:  gpu.Some(uint32(4)), GenMax: gpu.Some(uint32(4)), Width: gpu.Some(uint32(16)), WidthMax: gpu.Some(uint32(16)),
		TXKBps: gpu.Some(uint32(2_000_000)), RXKBps: gpu.Some(uint32(3_000_000)), Replays: gpu.Some(uint32(5)),
	}
}

func idleA100() gpu.Sample {
	s := busyA100()
	s.Util = gpu.Some(gpu.Utilization{GPU: 3})
	s.Reasons = gpu.Some(gpu.ReasonGpuIdle)
	s.Mem = gpu.Some(gpu.Memory{Total: 80 * gib, Used: 6 * gib})
	s.Gen = gpu.Some(uint32(1))
	s.TXKBps, s.RXKBps = gpu.Some(uint32(100)), gpu.Some(uint32(100))
	return s
}

const (
	short = 30  // samples in 5 min
	long  = 360 // samples in 1 h
)

func TestDetectIdle(t *testing.T) {
	idle := window(long, idleA100(), nil)
	r := gpu.DetectIdle(idle, true, iv)
	if !r.Fired || r.Note == "" || !near(r.Evidence["utilizationMean"], 0.03) || !strings.Contains(r.Rec, "6.0 GiB of 80.0 GiB") {
		t.Errorf("coarse idle: %+v", r)
	}
	// DCGM SM active preferred over NVML utilization, and then not coarse.
	dcgm := window(long, idleA100(), func(_ int, s *gpu.Sample) { s.SMActive = gpu.Some(0.04) })
	if r := gpu.DetectIdle(dcgm, true, iv); !r.Fired || r.Note != "" || !near(r.Evidence["smActiveMean"], 0.04) {
		t.Errorf("dcgm idle: %+v", r)
	}
	// Busy by SM active although utilization is low: no finding.
	smBusy := window(long, idleA100(), func(_ int, s *gpu.Sample) { s.SMActive = gpu.Some(0.4) })
	if r := gpu.DetectIdle(smBusy, true, iv); r.Fired {
		t.Errorf("SM active 40%% judged idle: %+v", r)
	}
	if r := gpu.DetectIdle(window(long, busyA100(), nil), true, iv); r.Fired || r.Status != gpu.StatusOK {
		t.Errorf("busy GPU: %+v", r)
	}
	// Memory held above half: not idle (a model resident for low-rate inference still needs the GPU).
	held := window(long, idleA100(), func(_ int, s *gpu.Sample) { s.Mem.V.Used = 50 * gib })
	if r := gpu.DetectIdle(held, true, iv); r.Fired {
		t.Errorf("memory 62%% judged idle: %+v", r)
	}
	if r := gpu.DetectIdle(idle, false, iv); r.Fired {
		t.Error("unallocated GPU judged")
	}
	if r := gpu.DetectIdle(idle[:100], true, iv); r.Fired || r.Status != gpu.StatusWarmingUp {
		t.Errorf("17 min judged: %+v", r)
	}
	none := window(long, idleA100(), func(_ int, s *gpu.Sample) { s.Util = gpu.Opt[gpu.Utilization]{} })
	if r := gpu.DetectIdle(none, true, iv); r.Fired || !strings.HasPrefix(r.Status, "insufficient signal") {
		t.Errorf("no activity signal: %+v", r)
	}
}

func TestDetectPowerThrottle(t *testing.T) {
	capped := func(limit uint32) []gpu.Sample {
		return window(short, busyA100(), func(i int, s *gpu.Sample) {
			s.LimitMW = gpu.Some(limit)
			if i%2 == 0 {
				s.Reasons = gpu.Some(gpu.ReasonSwPowerCap)
			}
		})
	}
	r := gpu.DetectPowerThrottle(capped(240_000), iv)
	if !r.Fired || r.Evidence["swPowerCapShare"] != 0.5 || r.Evidence["powerLimitW"] != 240 ||
		!strings.Contains(r.Rec, "not applied") {
		t.Errorf("capped below default: %+v", r)
	}
	if r := gpu.DetectPowerThrottle(capped(400_000), iv); r.Fired {
		t.Errorf("at the default limit (GD4's business, not GD2): %+v", r)
	}
	// Capped only while idle: not busy time.
	idle := window(short, idleA100(), func(_ int, s *gpu.Sample) {
		s.LimitMW = gpu.Some(uint32(240_000))
		s.Reasons = gpu.Some(gpu.ReasonGpuIdle | gpu.ReasonSwPowerCap)
	})
	if r := gpu.DetectPowerThrottle(idle, iv); r.Fired {
		t.Errorf("idle GPU: %+v", r)
	}
	noLimit := window(short, busyA100(), func(_ int, s *gpu.Sample) { s.LimitMW = gpu.Opt[uint32]{} })
	if r := gpu.DetectPowerThrottle(noLimit, iv); r.Fired || !strings.HasPrefix(r.Status, "insufficient") {
		t.Errorf("no limit: %+v", r)
	}
}

func TestDetectThermal(t *testing.T) {
	hot := window(short, busyA100(), func(i int, s *gpu.Sample) {
		if i%5 == 0 {
			s.Reasons = gpu.Some(gpu.ReasonHwThermalSlowdown | gpu.ReasonHwPowerBrakeSlowdown)
		}
	})
	r := gpu.DetectThermal(hot, iv)
	if !r.Fired || r.Evidence["thermalEventShare"] != 0.2 || !strings.Contains(r.Rec, "power brake") {
		t.Errorf("thermal events: %+v", r)
	}
	near := window(short, busyA100(), func(_ int, s *gpu.Sample) { s.TempC = gpu.Some(uint32(88)) })
	if r := gpu.DetectThermal(near, iv); !r.Fired || r.Evidence["temperatureMaxC"] != 88 {
		t.Errorf("near the threshold: %+v", r)
	}
	if r := gpu.DetectThermal(window(short, busyA100(), nil), iv); r.Fired {
		t.Errorf("cool GPU: %+v", r)
	}
	blind := window(short, busyA100(), func(_ int, s *gpu.Sample) {
		s.Reasons, s.SlowdownC = gpu.Opt[uint64]{}, gpu.Opt[uint32]{}
	})
	if r := gpu.DetectThermal(blind, iv); !strings.HasPrefix(r.Status, "insufficient") {
		t.Errorf("no signal: %+v", r)
	}
}

func TestDetectPCIeLink(t *testing.T) {
	// Idle GPUs train the link down on purpose: no finding.
	if r := gpu.DetectPCIeLink(window(short, idleA100(), nil), iv); r.Fired || r.Status != gpu.StatusOK {
		t.Errorf("downtrained at idle: %+v", r)
	}
	slow := window(short, busyA100(), func(_ int, s *gpu.Sample) { s.Gen, s.Width = gpu.Some(uint32(3)), gpu.Some(uint32(8)) })
	r := gpu.DetectPCIeLink(slow, iv)
	if !r.Fired || r.Evidence["linkWidth"] != 8 || !strings.Contains(r.Rec, "Gen3 x8 under load") {
		t.Errorf("downtrained under load: %+v", r)
	}
	if r := gpu.DetectPCIeLink(window(short, busyA100(), nil), iv); r.Fired {
		t.Errorf("healthy link: %+v", r)
	}
	replays := window(short, busyA100(), func(i int, s *gpu.Sample) { s.Replays = gpu.Some(uint32(5 + 10*i)) })
	if r := gpu.DetectPCIeLink(replays, iv); !r.Fired || !near(r.Evidence["replaysPerMinute"], 60) {
		t.Errorf("replays: %+v", r)
	}
	// A counter reset (driver reload) is not a burst of replays.
	reset := window(short, busyA100(), func(i int, s *gpu.Sample) { s.Replays = gpu.Some(uint32(1000 - i)) })
	if r := gpu.DetectPCIeLink(reset, iv); r.Fired {
		t.Errorf("counter reset: %+v", r)
	}
	vgpu := window(short, busyA100(), func(_ int, s *gpu.Sample) {
		s.Gen, s.GenMax, s.Width, s.WidthMax = gpu.Opt[uint32]{}, gpu.Opt[uint32]{}, gpu.Opt[uint32]{}, gpu.Opt[uint32]{}
		s.TXKBps, s.RXKBps, s.Replays = gpu.Opt[uint32]{}, gpu.Opt[uint32]{}, gpu.Opt[uint32]{}
	})
	if r := gpu.DetectPCIeLink(vgpu, iv); !strings.HasPrefix(r.Status, "insufficient") {
		t.Errorf("no PCIe signal: %+v", r)
	}
}

func TestDetectHealth(t *testing.T) {
	now := t0.Add(48 * time.Hour)
	xids := []gpu.XIDEvent{
		{At: now.Add(-time.Hour), XID: 79, Class: gpu.XIDHardware},
		{At: now.Add(-2 * time.Hour), XID: 79, Class: gpu.XIDHardware},
		{At: now.Add(-30 * time.Hour), XID: 48, Class: gpu.XIDHardware}, // older than 24 h
		{At: now.Add(-10 * time.Minute), XID: 13, Class: gpu.XIDApplication},
		{At: now.Add(-3 * time.Hour), XID: 31, Class: gpu.XIDApplication}, // older than 1 h
		{At: now.Add(-3 * time.Hour), XID: 999, Class: gpu.XIDUnknown},
	}
	last := busyA100()
	last.Rows = gpu.Some(gpu.RemappedRows{Pending: true})
	rs := gpu.DetectHealth(last, xids, now)
	if len(rs) != 3 || rs[0].Class != gpu.XIDHardware || rs[1].Class != gpu.XIDUnknown || rs[2].Class != gpu.XIDApplication {
		t.Fatalf("results %+v", rs)
	}
	hw := rs[0]
	if hw.Evidence["xid79"] != 2 || hw.Evidence["xid48"] != 0 || hw.Evidence["rowRemapPending"] != 1 ||
		!strings.Contains(hw.Rec, "fallen off the bus") {
		t.Errorf("hardware: %+v", hw)
	}
	if rs[2].Evidence["xid13"] != 1 || rs[2].Evidence["xid31"] != 0 {
		t.Errorf("application: %+v", rs[2])
	}
	pending := busyA100()
	pending.RetiredPend = gpu.Some(true)
	if rs := gpu.DetectHealth(pending, nil, now); len(rs) != 1 || rs[0].Evidence["retiredPagesPending"] != 1 {
		t.Errorf("retired pages: %+v", rs)
	}
	if rs := gpu.DetectHealth(busyA100(), nil, now); len(rs) != 0 {
		t.Errorf("healthy GPU: %+v", rs)
	}
}

func TestDetectMemoryHeadroom(t *testing.T) {
	full := window(short, busyA100(), func(_ int, s *gpu.Sample) { s.Mem.V.Used = 79 * gib })
	if r := gpu.DetectMemoryHeadroom(full, iv); !r.Fired || r.Evidence["fullShare"] != 1 {
		t.Errorf("full framebuffer: %+v", r)
	}
	// A short spike is not a lack of headroom.
	spike := window(short, busyA100(), func(i int, s *gpu.Sample) {
		if i < 5 {
			s.Mem.V.Used = 79 * gib
		}
	})
	if r := gpu.DetectMemoryHeadroom(spike, iv); r.Fired {
		t.Errorf("spike: %+v", r)
	}
	if r := gpu.DetectMemoryHeadroom(window(short, busyA100(), nil), iv); r.Fired {
		t.Errorf("38%% used: %+v", r)
	}
}

func TestBusy(t *testing.T) {
	if !busyA100().Busy() || idleA100().Busy() {
		t.Error("utilization")
	}
	s := idleA100()
	s.SMActive = gpu.Some(0.5)
	if !s.Busy() {
		t.Error("DCGM SM active wins over utilization")
	}
	s = gpu.Sample{Reasons: gpu.Some(uint64(0))}
	if !s.Busy() {
		t.Error("reasons without GpuIdle")
	}
	if (gpu.Sample{}).Busy() {
		t.Error("no signal is not busy")
	}
}
