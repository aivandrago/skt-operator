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

// Package fake is a pure-Go gpu.Library for tests, with node profiles (A100 SXM 8-GPU, H100, L4, a vGPU
// guest, a faulty node). Tests change a GPU's state between samples through the exported fields.
package fake

import (
	"fmt"
	"sync"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

// Getter names a Device method, for Errs.
type Getter string

// Getters, one per gpu.Device method.
const (
	GUUID                Getter = "UUID"
	GName                Getter = "Name"
	GArchitecture        Getter = "Architecture"
	GMinorNumber         Getter = "MinorNumber"
	GPCIBusID            Getter = "PCIBusID"
	GPersistenceMode     Getter = "PersistenceMode"
	GMIGMode             Getter = "MIGMode"
	GVirtualizationMode  Getter = "VirtualizationMode"
	GPowerUsage          Getter = "PowerUsage"
	GPowerLimit          Getter = "PowerLimit"
	GPowerDefaultLimit   Getter = "PowerDefaultLimit"
	GPowerConstraints    Getter = "PowerLimitConstraints"
	GTotalEnergy         Getter = "TotalEnergy"
	GTemperature         Getter = "Temperature"
	GSlowdownTemperature Getter = "SlowdownTemperature"
	GClockEventReasons   Getter = "ClockEventReasons"
	GSMClock             Getter = "SMClock"
	GSMClockMax          Getter = "SMClockMax"
	GUtilization         Getter = "Utilization"
	GMemory              Getter = "Memory"
	GPCIeLinkGeneration  Getter = "PCIeLinkGeneration"
	GPCIeLinkWidth       Getter = "PCIeLinkWidth"
	GPCIeThroughput      Getter = "PCIeThroughput"
	GPCIeReplayCounter   Getter = "PCIeReplayCounter"
	GRetiredPagesPending Getter = "RetiredPagesPending"
	GRemappedRows        Getter = "RemappedRows"
)

// Library is a fake NVML. InitErr makes Init fail (no driver).
type Library struct {
	mu      sync.Mutex
	Driver  string
	CUDA    int
	Devices []*Device
	InitErr error
	inited  bool
}

// Device is one fake GPU; its fields are what the getters return unless Errs has the getter.
type Device struct {
	mu                  sync.Mutex
	UUIDv, NameV, BusID string
	Arch                gpu.Architecture
	Minor               int
	Persistence         bool
	MIG                 bool
	Virt                gpu.VirtualizationMode
	PowerMW, LimitMW    uint32
	DefaultMW           uint32
	MinMW, MaxMW        uint32
	EnergyMJ            uint64
	TempC, SlowdownC    uint32
	Reasons             uint64
	SMMHz, SMMaxMHz     uint32
	Util                gpu.Utilization
	Mem                 gpu.Memory
	Gen, GenMax         uint32
	Width, WidthMax     uint32
	TXKBps, RXKBps      uint32
	Replays             uint32
	RetiredPending      bool
	Rows                gpu.RemappedRows
	Errs                map[Getter]error
	Calls               map[Getter]int
	callsMu             sync.Mutex
	// StuckLink keeps the PCIe link where it is under load (Busy does not raise it): a downtrained link.
	StuckLink bool
}

// Set changes a device under its lock (tests run the agent loop and the getters concurrently).
func (d *Device) Set(f func(d *Device)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(d)
}

func (d *Device) read(g Getter) error {
	d.callsMu.Lock()
	if d.Calls == nil {
		d.Calls = map[Getter]int{}
	}
	d.Calls[g]++
	d.callsMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Errs[g]
}

// Init implements gpu.Library.
func (l *Library) Init() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.InitErr != nil {
		return l.InitErr
	}
	l.inited = true
	return nil
}

// Shutdown implements gpu.Library.
func (l *Library) Shutdown() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inited = false
	return nil
}

func (l *Library) ready() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.inited {
		return gpu.Error{Code: 1} // NVML_ERROR_UNINITIALIZED
	}
	return nil
}

// DriverVersion implements gpu.Library.
func (l *Library) DriverVersion() (string, error) { return l.Driver, l.ready() }

// CUDADriverVersion implements gpu.Library.
func (l *Library) CUDADriverVersion() (int, error) { return l.CUDA, l.ready() }

// DeviceCount implements gpu.Library.
func (l *Library) DeviceCount() (int, error) { return len(l.Devices), l.ready() }

// DeviceByIndex implements gpu.Library.
func (l *Library) DeviceByIndex(i int) (gpu.Device, error) {
	if err := l.ready(); err != nil {
		return nil, err
	}
	if i < 0 || i >= len(l.Devices) {
		return nil, gpu.ErrNotFound
	}
	return l.Devices[i], nil
}

// The getters below implement gpu.Device.

func (d *Device) UUID() (string, error) { return d.UUIDv, d.read(GUUID) }
func (d *Device) Name() (string, error) { return d.NameV, d.read(GName) }
func (d *Device) Architecture() (gpu.Architecture, error) {
	return d.Arch, d.read(GArchitecture)
}
func (d *Device) MinorNumber() (int, error)          { return d.Minor, d.read(GMinorNumber) }
func (d *Device) PCIBusID() (string, error)          { return d.BusID, d.read(GPCIBusID) }
func (d *Device) PersistenceMode() (bool, error)     { return d.Persistence, d.read(GPersistenceMode) }
func (d *Device) MIGMode() (bool, bool, error)       { return d.MIG, d.MIG, d.read(GMIGMode) }
func (d *Device) PowerUsage() (uint32, error)        { return d.get32(GPowerUsage, &d.PowerMW) }
func (d *Device) PowerLimit() (uint32, error)        { return d.get32(GPowerLimit, &d.LimitMW) }
func (d *Device) Temperature() (uint32, error)       { return d.get32(GTemperature, &d.TempC) }
func (d *Device) SMClock() (uint32, error)           { return d.get32(GSMClock, &d.SMMHz) }
func (d *Device) SMClockMax() (uint32, error)        { return d.get32(GSMClockMax, &d.SMMaxMHz) }
func (d *Device) PCIeReplayCounter() (uint32, error) { return d.get32(GPCIeReplayCounter, &d.Replays) }
func (d *Device) PowerDefaultLimit() (uint32, error) {
	return d.get32(GPowerDefaultLimit, &d.DefaultMW)
}
func (d *Device) SlowdownTemperature() (uint32, error) {
	return d.get32(GSlowdownTemperature, &d.SlowdownC)
}
func (d *Device) VirtualizationMode() (gpu.VirtualizationMode, error) {
	return d.Virt, d.read(GVirtualizationMode)
}

func (d *Device) get32(g Getter, v *uint32) (uint32, error) {
	err := d.read(g)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return *v, nil
}

func (d *Device) PowerLimitConstraints() (uint32, uint32, error) {
	err := d.read(GPowerConstraints)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.MinMW, d.MaxMW, err
}

func (d *Device) TotalEnergy() (uint64, error) {
	err := d.read(GTotalEnergy)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.EnergyMJ, err
}

func (d *Device) ClockEventReasons() (uint64, error) {
	err := d.read(GClockEventReasons)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Reasons, err
}

func (d *Device) Utilization() (gpu.Utilization, error) {
	err := d.read(GUtilization)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Util, err
}

func (d *Device) Memory() (gpu.Memory, error) {
	err := d.read(GMemory)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Mem, err
}

func (d *Device) PCIeLinkGeneration() (uint32, uint32, error) {
	err := d.read(GPCIeLinkGeneration)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Gen, d.GenMax, err
}

func (d *Device) PCIeLinkWidth() (uint32, uint32, error) {
	err := d.read(GPCIeLinkWidth)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Width, d.WidthMax, err
}

func (d *Device) PCIeThroughput() (uint32, uint32, error) {
	err := d.read(GPCIeThroughput)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.TXKBps, d.RXKBps, err
}

func (d *Device) RetiredPagesPending() (bool, error) {
	err := d.read(GRetiredPagesPending)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.RetiredPending, err
}

func (d *Device) RemappedRows() (gpu.RemappedRows, error) {
	err := d.read(GRemappedRows)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Rows, err
}

var (
	_ gpu.Library = (*Library)(nil)
	_ gpu.Device  = (*Device)(nil)
)

const (
	gib = uint64(1) << 30
	w   = uint32(1000) // milliwatts per watt
)

// model is the static part of a profile.
type model struct {
	name               string
	arch               gpu.Architecture
	defaultW, minW     uint32
	maxW               uint32
	memGiB             uint64
	smMaxMHz, slowdown uint32
	gen, width         uint32
}

var (
	a100 = model{name: "NVIDIA A100-SXM4-80GB", arch: 7, defaultW: 400, minW: 100, maxW: 400, memGiB: 80,
		smMaxMHz: 1410, slowdown: 92, gen: 4, width: 16}
	h100 = model{name: "NVIDIA H100 80GB HBM3", arch: 9, defaultW: 700, minW: 200, maxW: 700, memGiB: 80,
		smMaxMHz: 1980, slowdown: 90, gen: 5, width: 16}
	l4 = model{name: "NVIDIA L4", arch: 8, defaultW: 72, minW: 40, maxW: 72, memGiB: 23, smMaxMHz: 2040,
		slowdown: 89, gen: 4, width: 16}
)

// newDevice is an idle GPU of model m at index i: link down-trained (idle GPUs lower it), default limit.
func newDevice(m model, i int) *Device {
	return &Device{
		UUIDv:       fmt.Sprintf("GPU-%08x-0000-4000-8000-%012x", 0xa0+i, i),
		NameV:       m.name,
		BusID:       fmt.Sprintf("00000000:%02X:00.0", 0x07+0x10*i),
		Arch:        m.arch,
		Minor:       i,
		Persistence: true,
		PowerMW:     m.defaultW * w / 6, LimitMW: m.defaultW * w, DefaultMW: m.defaultW * w,
		MinMW: m.minW * w, MaxMW: m.maxW * w,
		EnergyMJ: 1_000_000,
		TempC:    35, SlowdownC: m.slowdown,
		Reasons: gpu.ReasonGpuIdle,
		SMMHz:   210, SMMaxMHz: m.smMaxMHz,
		Mem: gpu.Memory{Total: m.memGiB * gib, Free: m.memGiB*gib - gib/2, Used: gib / 2},
		Gen: 1, GenMax: m.gen,
		Width: m.width, WidthMax: m.width,
	}
}

func node(m model, n int) *Library {
	l := &Library{Driver: "550.127.05", CUDA: 12040}
	for i := range n {
		l.Devices = append(l.Devices, newDevice(m, i))
	}
	return l
}

// A100Node is an 8-GPU A100 SXM node (DGX/HGX A100 80GB), every GPU idle.
func A100Node() *Library { return node(a100, 8) }

// H100Node is a 1-GPU H100 node.
func H100Node() *Library { return node(h100, 1) }

// L4Node is a 1-GPU L4 node (Ada; no row remapping, no NVLink).
func L4Node() *Library {
	l := node(l4, 1)
	l.Devices[0].Errs = map[Getter]error{GRemappedRows: gpu.ErrNotSupported}
	return l
}

// VGPUGuest is a VM with one vGPU: identity, utilization and memory are readable; power, clocks reasons,
// PCIe, energy and health counters are denied or not supported.
func VGPUGuest() *Library {
	l := node(a100, 1)
	d := l.Devices[0]
	d.NameV = "GRID A100-40C"
	d.Virt = gpu.VirtVGPU
	d.Errs = map[Getter]error{
		GPersistenceMode:     gpu.ErrNoPermission,
		GMIGMode:             gpu.ErrNotSupported,
		GPowerUsage:          gpu.ErrNotSupported,
		GPowerLimit:          gpu.ErrNoPermission,
		GPowerDefaultLimit:   gpu.ErrNoPermission,
		GPowerConstraints:    gpu.ErrNoPermission,
		GTotalEnergy:         gpu.ErrNotSupported,
		GSlowdownTemperature: gpu.ErrNoPermission,
		GClockEventReasons:   gpu.ErrNotSupported,
		GPCIeLinkGeneration:  gpu.ErrNotSupported,
		GPCIeLinkWidth:       gpu.ErrNotSupported,
		GPCIeThroughput:      gpu.ErrNotSupported,
		GPCIeReplayCounter:   gpu.ErrNoPermission,
		GRetiredPagesPending: gpu.ErrNotSupported,
		GRemappedRows:        gpu.ErrNoPermission,
		GSMClockMax:          gpu.ErrNoPermission,
	}
	return l
}

// FaultyNode is a 2-GPU A100 node: GPU 0 has a pending row remap and pending retired pages, GPU 1 a link
// trained at Gen3 x8 that stays there under load, and a growing replay counter.
func FaultyNode() *Library {
	l := node(a100, 2)
	l.Devices[0].Rows = gpu.RemappedRows{Correctable: 2, Uncorrectable: 1, Pending: true}
	l.Devices[0].RetiredPending = true
	d := l.Devices[1]
	d.GenMax, d.Gen, d.Width = 4, 3, 8
	d.StuckLink = true
	d.Replays = 100
	return l
}

// Busy puts a device under load: utilization u%, link at its maximum, traffic, boost clocks, no reasons.
func Busy(d *Device, u uint32) {
	d.Set(func(d *Device) {
		d.Util = gpu.Utilization{GPU: u, Memory: u / 2}
		d.Reasons = 0
		d.SMMHz = d.SMMaxMHz
		d.PowerMW = d.DefaultMW * 4 / 5
		d.TempC = 60
		if !d.StuckLink {
			d.Gen, d.Width = d.GenMax, d.WidthMax
		}
		d.TXKBps, d.RXKBps = 4_000_000, 6_000_000
	})
}
