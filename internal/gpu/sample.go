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
	"errors"
	"time"
)

// Opt is a value a getter may not give (not supported, no permission, source absent).
type Opt[T any] struct {
	V  T
	OK bool
}

// Some is a present value.
func Some[T any](v T) Opt[T] { return Opt[T]{V: v, OK: true} }

// Capability names: one per getter the collector calls (the keys of GPU.Capabilities in /report).
const (
	CapIdentity       = "identity" // UUID, name; without them a GPU is skipped
	CapArchitecture   = "architecture"
	CapMinorNumber    = "minorNumber"
	CapPCIBusID       = "pciBusId"
	CapPersistence    = "persistenceMode"
	CapMIG            = "migMode"
	CapVirtualization = "virtualizationMode"
	CapPower          = "powerUsage"
	CapPowerLimit     = "powerLimit"
	CapPowerDefault   = "powerDefaultLimit"
	CapPowerRange     = "powerLimitConstraints"
	CapEnergy         = "totalEnergy"
	CapTemperature    = "temperature"
	CapSlowdownTemp   = "slowdownTemperature"
	CapClockReasons   = "clockEventReasons"
	CapSMClock        = "smClock"
	CapSMClockMax     = "smClockMax"
	CapUtilization    = "utilization"
	CapMemory         = "memory"
	CapPCIeGen        = "pcieLinkGeneration"
	CapPCIeWidth      = "pcieLinkWidth"
	CapPCIeThroughput = "pcieThroughput"
	CapPCIeReplays    = "pcieReplayCounter"
	CapRetiredPages   = "retiredPagesPending"
	CapRemappedRows   = "remappedRows"
)

// Capability states.
const (
	CapOK           = "ok"
	CapNotSupported = "not supported"
	CapNoPermission = "no permission"
)

// capState is the capability-map entry for a getter's error.
func capState(err error) string {
	switch {
	case err == nil:
		return CapOK
	case errors.Is(err, ErrNoPermission):
		return CapNoPermission
	case errors.Is(err, ErrNotSupported), errors.Is(err, ErrFunctionNotFound):
		return CapNotSupported
	}
	return "error: " + err.Error()
}

// Inventory is what does not change while the driver is loaded.
type Inventory struct {
	Index          int
	UUID           string
	Name           string
	Architecture   string
	MinorNumber    Opt[int]
	PCIBusID       string
	Virtualization string
}

// Sample is one reading of one GPU. Fields a GPU does not give have OK false.
type Sample struct {
	At           time.Time
	Persistence  Opt[bool]
	MIG          Opt[bool]
	PowerMW      Opt[uint32]
	LimitMW      Opt[uint32]
	DefaultMW    Opt[uint32]
	MinMW, MaxMW Opt[uint32]
	EnergyMJ     Opt[uint64]
	TempC        Opt[uint32]
	SlowdownC    Opt[uint32]
	Reasons      Opt[uint64]
	SMMHz        Opt[uint32]
	SMMaxMHz     Opt[uint32]
	Util         Opt[Utilization]
	Mem          Opt[Memory]
	Gen, GenMax  Opt[uint32]
	Width        Opt[uint32]
	WidthMax     Opt[uint32]
	TXKBps       Opt[uint32]
	RXKBps       Opt[uint32]
	Replays      Opt[uint32]
	RetiredPend  Opt[bool]
	Rows         Opt[RemappedRows]

	// From the DCGM exporter, when it runs on the node (ratios 0–1).
	SMActive     Opt[float64]
	DRAMActive   Opt[float64]
	TensorActive Opt[float64]
}

// ReadInventory reads a device's identity. A GPU without a UUID cannot be tracked and is an error.
func ReadInventory(d Device, index int, caps map[string]string) (Inventory, error) {
	inv := Inventory{Index: index}
	var err error
	if inv.UUID, err = d.UUID(); err != nil {
		caps[CapIdentity] = capState(err)
		return inv, err
	}
	inv.Name, err = d.Name()
	caps[CapIdentity] = capState(err)
	arch, err := d.Architecture()
	if caps[CapArchitecture] = capState(err); err == nil {
		inv.Architecture = arch.String()
	}
	minor, err := d.MinorNumber()
	if caps[CapMinorNumber] = capState(err); err == nil {
		inv.MinorNumber = Some(minor)
	}
	inv.PCIBusID, err = d.PCIBusID()
	caps[CapPCIBusID] = capState(err)
	virt, err := d.VirtualizationMode()
	if caps[CapVirtualization] = capState(err); err == nil {
		inv.Virtualization = virt.String()
	}
	return inv, nil
}

// opt stores a getter's result: the value when err is nil, and the capability state in caps either way.
func opt[T any](caps map[string]string, name string, v T, err error) Opt[T] {
	caps[name] = capState(err)
	if err != nil {
		return Opt[T]{}
	}
	return Some(v)
}

// two stores a getter that returns two values of one capability.
func two[T any](caps map[string]string, name string, a, b T, err error) (Opt[T], Opt[T]) {
	x := opt(caps, name, a, err)
	if !x.OK {
		return x, x
	}
	return x, Some(b)
}

// ReadSample reads every per-sample getter. Unsupported getters leave their field empty and are recorded
// in caps; nothing here fails the sample.
func ReadSample(d Device, at time.Time, caps map[string]string) Sample {
	s := Sample{At: at}
	p, err := d.PersistenceMode()
	s.Persistence = opt(caps, CapPersistence, p, err)
	mig, _, err := d.MIGMode()
	s.MIG = opt(caps, CapMIG, mig, err)
	v32, err := d.PowerUsage()
	s.PowerMW = opt(caps, CapPower, v32, err)
	v32, err = d.PowerLimit()
	s.LimitMW = opt(caps, CapPowerLimit, v32, err)
	v32, err = d.PowerDefaultLimit()
	s.DefaultMW = opt(caps, CapPowerDefault, v32, err)
	lo, hi, err := d.PowerLimitConstraints()
	s.MinMW, s.MaxMW = two(caps, CapPowerRange, lo, hi, err)
	e, err := d.TotalEnergy()
	s.EnergyMJ = opt(caps, CapEnergy, e, err)
	v32, err = d.Temperature()
	s.TempC = opt(caps, CapTemperature, v32, err)
	v32, err = d.SlowdownTemperature()
	s.SlowdownC = opt(caps, CapSlowdownTemp, v32, err)
	r, err := d.ClockEventReasons()
	s.Reasons = opt(caps, CapClockReasons, r, err)
	v32, err = d.SMClock()
	s.SMMHz = opt(caps, CapSMClock, v32, err)
	v32, err = d.SMClockMax()
	s.SMMaxMHz = opt(caps, CapSMClockMax, v32, err)
	u, err := d.Utilization()
	s.Util = opt(caps, CapUtilization, u, err)
	m, err := d.Memory()
	s.Mem = opt(caps, CapMemory, m, err)
	cur, mx, err := d.PCIeLinkGeneration()
	s.Gen, s.GenMax = two(caps, CapPCIeGen, cur, mx, err)
	cur, mx, err = d.PCIeLinkWidth()
	s.Width, s.WidthMax = two(caps, CapPCIeWidth, cur, mx, err)
	tx, rx, err := d.PCIeThroughput()
	s.TXKBps, s.RXKBps = two(caps, CapPCIeThroughput, tx, rx, err)
	v32, err = d.PCIeReplayCounter()
	s.Replays = opt(caps, CapPCIeReplays, v32, err)
	b, err := d.RetiredPagesPending()
	s.RetiredPend = opt(caps, CapRetiredPages, b, err)
	rows, err := d.RemappedRows()
	s.Rows = opt(caps, CapRemappedRows, rows, err)
	return s
}

// Busy reports whether the GPU was doing work in this sample: a kernel ran in ≥ BusyUtilization% of the
// time, or (without utilization) the driver did not report it idle.
func (s Sample) Busy() bool {
	if s.SMActive.OK {
		return s.SMActive.V >= BusySMActive
	}
	if s.Util.OK {
		return s.Util.V.GPU >= BusyUtilization
	}
	if s.Reasons.OK {
		return s.Reasons.V&ReasonGpuIdle == 0
	}
	return false
}

// ring is a fixed-size buffer of a GPU's samples, oldest first.
type ring struct {
	buf   []Sample
	start int
	n     int
}

func newRing(size int) *ring { return &ring{buf: make([]Sample, max(size, 2))} }

func (r *ring) push(s Sample) {
	if r.n < len(r.buf) {
		r.buf[(r.start+r.n)%len(r.buf)] = s
		r.n++
		return
	}
	r.buf[r.start] = s
	r.start = (r.start + 1) % len(r.buf)
}

// since returns the samples taken at or after t, oldest first.
func (r *ring) since(t time.Time) []Sample {
	out := make([]Sample, 0, r.n)
	for i := range r.n {
		s := r.buf[(r.start+i)%len(r.buf)]
		if !s.At.Before(t) {
			out = append(out, s)
		}
	}
	return out
}

// oldest is the time of the oldest sample kept.
func (r *ring) oldest() time.Time {
	if r.n == 0 {
		return time.Time{}
	}
	return r.buf[r.start].At
}

// last is the newest sample.
func (r *ring) last() (Sample, bool) {
	if r.n == 0 {
		return Sample{}, false
	}
	return r.buf[(r.start+r.n-1)%len(r.buf)], true
}
