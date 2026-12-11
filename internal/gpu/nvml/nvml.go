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

// Package nvml is a minimal, read-only NVML binding in pure Go: libnvidia-ml.so.1 is opened with dlopen
// through purego, so the agent builds with CGO_ENABLED=0. Only the getters gpu.Device needs are bound;
// no nvmlDeviceSet* or reset symbol is registered, so the agent has no call path that changes a GPU.
//
// The binding is thin on purpose: it cannot be tested without a GPU, so everything above it is tested
// with internal/gpu/fake.
package nvml

import (
	"bytes"
	"fmt"

	"github.com/ebitengine/purego"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

// DefaultPath is the soname the NVIDIA container runtime injects (driver capability "utility").
const DefaultPath = "libnvidia-ml.so.1"

// nvml.h constants.
const (
	success = 0

	driverVersionBufferSize = 80
	deviceUUIDBufferSize    = 96
	deviceNameBufferSize    = 96

	clockSM             = 1 // NVML_CLOCK_SM
	temperatureGPU      = 0 // NVML_TEMPERATURE_GPU
	tempThresholdSlow   = 1 // NVML_TEMPERATURE_THRESHOLD_SLOWDOWN
	pcieUtilTXBytes     = 0 // NVML_PCIE_UTIL_TX_BYTES
	pcieUtilRXBytes     = 1 // NVML_PCIE_UTIL_RX_BYTES
	pagesPendingEnabled = 1 // NVML_FEATURE_ENABLED
)

// nvmlMemory_t.
type cMemory struct {
	Total uint64
	Free  uint64
	Used  uint64
}

// nvmlUtilization_t.
type cUtilization struct {
	GPU    uint32
	Memory uint32
}

// nvmlPciInfo_t (nvmlDeviceGetPciInfo_v3).
type cPciInfo struct {
	BusIDLegacy    [16]byte
	Domain         uint32
	Bus            uint32
	Device         uint32
	PciDeviceID    uint32
	PciSubSystemID uint32
	BusID          [32]byte
}

type device = uintptr // nvmlDevice_t

// Library is gpu.Library over the driver's NVML.
type Library struct {
	Path   string // default DefaultPath
	handle uintptr

	init               func() int32
	shutdown           func() int32
	driverVersion      func(*byte, uint32) int32
	cudaDriverVersion  func(*int32) int32
	deviceCount        func(*uint32) int32
	handleByIndex      func(uint32, *device) int32
	uuid               func(device, *byte, uint32) int32
	name               func(device, *byte, uint32) int32
	architecture       func(device, *uint32) int32
	minorNumber        func(device, *uint32) int32
	pciInfo            func(device, *cPciInfo) int32
	persistenceMode    func(device, *uint32) int32
	migMode            func(device, *uint32, *uint32) int32
	virtualizationMode func(device, *uint32) int32
	powerUsage         func(device, *uint32) int32
	powerLimit         func(device, *uint32) int32
	powerDefaultLimit  func(device, *uint32) int32
	powerConstraints   func(device, *uint32, *uint32) int32
	totalEnergy        func(device, *uint64) int32
	temperature        func(device, uint32, *uint32) int32
	tempThreshold      func(device, uint32, *uint32) int32
	clockEventReasons  func(device, *uint64) int32
	clockInfo          func(device, uint32, *uint32) int32
	maxClockInfo       func(device, uint32, *uint32) int32
	utilization        func(device, *cUtilization) int32
	memoryInfo         func(device, *cMemory) int32
	pcieCurGen         func(device, *uint32) int32
	pcieMaxGen         func(device, *uint32) int32
	pcieCurWidth       func(device, *uint32) int32
	pcieMaxWidth       func(device, *uint32) int32
	pcieThroughput     func(device, uint32, *uint32) int32
	pcieReplay         func(device, *uint32) int32
	retiredPending     func(device, *uint32) int32
	remappedRows       func(device, *uint32, *uint32, *uint32, *uint32) int32
}

// bind registers the first of names the library exports into fptr; it leaves fptr nil if none is found,
// and the getter then returns gpu.ErrFunctionNotFound.
func (l *Library) bind(fptr any, names ...string) {
	for _, n := range names {
		if _, err := purego.Dlsym(l.handle, n); err == nil {
			purego.RegisterLibFunc(fptr, l.handle, n)
			return
		}
	}
}

// Init opens the library, binds the read-only symbols and calls nvmlInit_v2. A missing library is an
// error the agent reports as "nvml unavailable"; it does not panic.
func (l *Library) Init() error {
	path := l.Path
	if path == "" {
		path = DefaultPath
	}
	h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	l.handle = h
	l.bind(&l.init, "nvmlInit_v2", "nvmlInit")
	l.bind(&l.shutdown, "nvmlShutdown")
	if l.init == nil || l.shutdown == nil {
		return fmt.Errorf("%s has no nvmlInit", path)
	}
	l.bind(&l.driverVersion, "nvmlSystemGetDriverVersion")
	l.bind(&l.cudaDriverVersion, "nvmlSystemGetCudaDriverVersion_v2", "nvmlSystemGetCudaDriverVersion")
	l.bind(&l.deviceCount, "nvmlDeviceGetCount_v2", "nvmlDeviceGetCount")
	l.bind(&l.handleByIndex, "nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex")
	l.bind(&l.uuid, "nvmlDeviceGetUUID")
	l.bind(&l.name, "nvmlDeviceGetName")
	l.bind(&l.architecture, "nvmlDeviceGetArchitecture")
	l.bind(&l.minorNumber, "nvmlDeviceGetMinorNumber")
	l.bind(&l.pciInfo, "nvmlDeviceGetPciInfo_v3")
	l.bind(&l.persistenceMode, "nvmlDeviceGetPersistenceMode")
	l.bind(&l.migMode, "nvmlDeviceGetMigMode")
	l.bind(&l.virtualizationMode, "nvmlDeviceGetVirtualizationMode")
	l.bind(&l.powerUsage, "nvmlDeviceGetPowerUsage")
	l.bind(&l.powerLimit, "nvmlDeviceGetPowerManagementLimit")
	l.bind(&l.powerDefaultLimit, "nvmlDeviceGetPowerManagementDefaultLimit")
	l.bind(&l.powerConstraints, "nvmlDeviceGetPowerManagementLimitConstraints")
	l.bind(&l.totalEnergy, "nvmlDeviceGetTotalEnergyConsumption")
	l.bind(&l.temperature, "nvmlDeviceGetTemperature")
	l.bind(&l.tempThreshold, "nvmlDeviceGetTemperatureThreshold")
	l.bind(&l.clockEventReasons, "nvmlDeviceGetCurrentClocksEventReasons", "nvmlDeviceGetCurrentClocksThrottleReasons")
	l.bind(&l.clockInfo, "nvmlDeviceGetClockInfo")
	l.bind(&l.maxClockInfo, "nvmlDeviceGetMaxClockInfo")
	l.bind(&l.utilization, "nvmlDeviceGetUtilizationRates")
	l.bind(&l.memoryInfo, "nvmlDeviceGetMemoryInfo")
	l.bind(&l.pcieCurGen, "nvmlDeviceGetCurrPcieLinkGeneration")
	l.bind(&l.pcieMaxGen, "nvmlDeviceGetMaxPcieLinkGeneration")
	l.bind(&l.pcieCurWidth, "nvmlDeviceGetCurrPcieLinkWidth")
	l.bind(&l.pcieMaxWidth, "nvmlDeviceGetMaxPcieLinkWidth")
	l.bind(&l.pcieThroughput, "nvmlDeviceGetPcieThroughput")
	l.bind(&l.pcieReplay, "nvmlDeviceGetPcieReplayCounter")
	l.bind(&l.retiredPending, "nvmlDeviceGetRetiredPagesPendingStatus")
	l.bind(&l.remappedRows, "nvmlDeviceGetRemappedRows")
	return check(l.init())
}

// Shutdown calls nvmlShutdown. The library stays mapped.
func (l *Library) Shutdown() error {
	if l.shutdown == nil {
		return nil
	}
	return check(l.shutdown())
}

func check(r int32) error {
	if r == success {
		return nil
	}
	return gpu.Error{Code: int(r)}
}

func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

func (l *Library) DriverVersion() (string, error) {
	if l.driverVersion == nil {
		return "", gpu.ErrFunctionNotFound
	}
	buf := make([]byte, driverVersionBufferSize)
	if err := check(l.driverVersion(&buf[0], uint32(len(buf)))); err != nil {
		return "", err
	}
	return cString(buf), nil
}

func (l *Library) CUDADriverVersion() (int, error) {
	if l.cudaDriverVersion == nil {
		return 0, gpu.ErrFunctionNotFound
	}
	var v int32
	err := check(l.cudaDriverVersion(&v))
	return int(v), err
}

func (l *Library) DeviceCount() (int, error) {
	if l.deviceCount == nil {
		return 0, gpu.ErrFunctionNotFound
	}
	var n uint32
	err := check(l.deviceCount(&n))
	return int(n), err
}

func (l *Library) DeviceByIndex(i int) (gpu.Device, error) {
	if l.handleByIndex == nil {
		return nil, gpu.ErrFunctionNotFound
	}
	var d device
	if err := check(l.handleByIndex(uint32(i), &d)); err != nil {
		return nil, err
	}
	return &Device{l: l, h: d}, nil
}

// Device is gpu.Device over an nvmlDevice_t.
type Device struct {
	l *Library
	h device
}

// u32 calls a getter with one unsigned int out-parameter.
func (d *Device) u32(fn func(device, *uint32) int32) (uint32, error) {
	if fn == nil {
		return 0, gpu.ErrFunctionNotFound
	}
	var v uint32
	err := check(fn(d.h, &v))
	return v, err
}

// pair calls a getter for the current and the maximum value of the same quantity.
func (d *Device) pair(cur, maxFn func(device, *uint32) int32) (uint32, uint32, error) {
	c, err := d.u32(cur)
	if err != nil {
		return 0, 0, err
	}
	m, err := d.u32(maxFn)
	return c, m, err
}

func (d *Device) str(fn func(device, *byte, uint32) int32, size int) (string, error) {
	if fn == nil {
		return "", gpu.ErrFunctionNotFound
	}
	buf := make([]byte, size)
	if err := check(fn(d.h, &buf[0], uint32(size))); err != nil {
		return "", err
	}
	return cString(buf), nil
}

func (d *Device) UUID() (string, error) { return d.str(d.l.uuid, deviceUUIDBufferSize) }
func (d *Device) Name() (string, error) { return d.str(d.l.name, deviceNameBufferSize) }

func (d *Device) Architecture() (gpu.Architecture, error) {
	v, err := d.u32(d.l.architecture)
	return gpu.Architecture(v), err
}

func (d *Device) MinorNumber() (int, error) {
	v, err := d.u32(d.l.minorNumber)
	return int(v), err
}

func (d *Device) PCIBusID() (string, error) {
	if d.l.pciInfo == nil {
		return "", gpu.ErrFunctionNotFound
	}
	var p cPciInfo
	if err := check(d.l.pciInfo(d.h, &p)); err != nil {
		return "", err
	}
	return cString(p.BusID[:]), nil
}

func (d *Device) PersistenceMode() (bool, error) {
	v, err := d.u32(d.l.persistenceMode)
	return v == 1, err
}

func (d *Device) MIGMode() (bool, bool, error) {
	if d.l.migMode == nil {
		return false, false, gpu.ErrFunctionNotFound
	}
	var cur, pend uint32
	err := check(d.l.migMode(d.h, &cur, &pend))
	return cur == 1, pend == 1, err
}

func (d *Device) VirtualizationMode() (gpu.VirtualizationMode, error) {
	v, err := d.u32(d.l.virtualizationMode)
	return gpu.VirtualizationMode(v), err
}

func (d *Device) PowerUsage() (uint32, error)        { return d.u32(d.l.powerUsage) }
func (d *Device) PowerLimit() (uint32, error)        { return d.u32(d.l.powerLimit) }
func (d *Device) PowerDefaultLimit() (uint32, error) { return d.u32(d.l.powerDefaultLimit) }

func (d *Device) PowerLimitConstraints() (uint32, uint32, error) {
	if d.l.powerConstraints == nil {
		return 0, 0, gpu.ErrFunctionNotFound
	}
	var lo, hi uint32
	err := check(d.l.powerConstraints(d.h, &lo, &hi))
	return lo, hi, err
}

func (d *Device) TotalEnergy() (uint64, error) {
	if d.l.totalEnergy == nil {
		return 0, gpu.ErrFunctionNotFound
	}
	var v uint64
	err := check(d.l.totalEnergy(d.h, &v))
	return v, err
}

// arg binds a getter's leading enum argument, so it fits u32.
func arg(fn func(device, uint32, *uint32) int32, a uint32) func(device, *uint32) int32 {
	if fn == nil {
		return nil
	}
	return func(h device, v *uint32) int32 { return fn(h, a, v) }
}

func (d *Device) Temperature() (uint32, error) { return d.u32(arg(d.l.temperature, temperatureGPU)) }

func (d *Device) SlowdownTemperature() (uint32, error) {
	return d.u32(arg(d.l.tempThreshold, tempThresholdSlow))
}

func (d *Device) ClockEventReasons() (uint64, error) {
	if d.l.clockEventReasons == nil {
		return 0, gpu.ErrFunctionNotFound
	}
	var v uint64
	err := check(d.l.clockEventReasons(d.h, &v))
	return v, err
}

func (d *Device) SMClock() (uint32, error)    { return d.u32(arg(d.l.clockInfo, clockSM)) }
func (d *Device) SMClockMax() (uint32, error) { return d.u32(arg(d.l.maxClockInfo, clockSM)) }

func (d *Device) Utilization() (gpu.Utilization, error) {
	if d.l.utilization == nil {
		return gpu.Utilization{}, gpu.ErrFunctionNotFound
	}
	var u cUtilization
	err := check(d.l.utilization(d.h, &u))
	return gpu.Utilization{GPU: u.GPU, Memory: u.Memory}, err
}

func (d *Device) Memory() (gpu.Memory, error) {
	if d.l.memoryInfo == nil {
		return gpu.Memory{}, gpu.ErrFunctionNotFound
	}
	var m cMemory
	err := check(d.l.memoryInfo(d.h, &m))
	return gpu.Memory{Total: m.Total, Free: m.Free, Used: m.Used}, err
}

func (d *Device) PCIeLinkGeneration() (uint32, uint32, error) {
	return d.pair(d.l.pcieCurGen, d.l.pcieMaxGen)
}
func (d *Device) PCIeLinkWidth() (uint32, uint32, error) {
	return d.pair(d.l.pcieCurWidth, d.l.pcieMaxWidth)
}

func (d *Device) PCIeThroughput() (uint32, uint32, error) {
	return d.pair(arg(d.l.pcieThroughput, pcieUtilTXBytes), arg(d.l.pcieThroughput, pcieUtilRXBytes))
}

func (d *Device) PCIeReplayCounter() (uint32, error) { return d.u32(d.l.pcieReplay) }

func (d *Device) RetiredPagesPending() (bool, error) {
	v, err := d.u32(d.l.retiredPending)
	return v == pagesPendingEnabled, err
}

func (d *Device) RemappedRows() (gpu.RemappedRows, error) {
	if d.l.remappedRows == nil {
		return gpu.RemappedRows{}, gpu.ErrFunctionNotFound
	}
	var c, u, p, f uint32
	err := check(d.l.remappedRows(d.h, &c, &u, &p, &f))
	return gpu.RemappedRows{Correctable: c, Uncorrectable: u, Pending: p != 0, Failure: f != 0}, err
}

var (
	_ gpu.Library = (*Library)(nil)
	_ gpu.Device  = (*Device)(nil)
)
