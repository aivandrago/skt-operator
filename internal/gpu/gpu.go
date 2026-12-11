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

// Package gpu is the observe-only GPU node agent of SKT (docs/gpu.md, milestone G1): a narrow read-only
// view of NVML, the collector that samples it, the detectors GD1–GD3, GD6, GD8 and GD9, and the agent's
// /metrics and /report. The NVML binding lives in internal/gpu/nvml, a fake for tests in internal/gpu/fake.
//
// There are no write calls in the Library and Device interfaces: tier C (and, in G1, tier A) has no call path.
package gpu

import (
	"errors"
	"fmt"
)

// Error is an NVML return code other than success (nvmlReturn_t).
type Error struct{ Code int }

func (e Error) Error() string {
	switch e.Code {
	case 3:
		return "not supported"
	case 4:
		return "no permission"
	case 6:
		return "not found"
	case 9:
		return "driver not loaded"
	case 12:
		return "library not found"
	case 13:
		return "function not found"
	case 15:
		return "GPU is lost"
	}
	return fmt.Sprintf("nvml error %d", e.Code)
}

// Errors every getter may return. Callers treat ErrNotSupported and ErrNoPermission as "this GPU does not
// give the value" (a capability), not as a failure.
var (
	ErrNotSupported = Error{Code: 3}
	ErrNoPermission = Error{Code: 4}
	ErrNotFound     = Error{Code: 6}
	// ErrFunctionNotFound: the driver's NVML has no such symbol (an older driver).
	ErrFunctionNotFound = Error{Code: 13}
)

// Unsupported reports whether err means the GPU (or its driver, or a vGPU guest) does not give a value.
func Unsupported(err error) bool {
	return errors.Is(err, ErrNotSupported) || errors.Is(err, ErrNoPermission) || errors.Is(err, ErrFunctionNotFound)
}

// Library is the part of NVML the G1 agent reads. Implementations: nvml.Library (the driver's
// libnvidia-ml.so.1 through purego) and fake.Library.
type Library interface {
	Init() error
	Shutdown() error
	DriverVersion() (string, error)
	// CUDADriverVersion is the CUDA version the driver supports, e.g. 12040 for 12.4.
	CUDADriverVersion() (int, error)
	DeviceCount() (int, error)
	DeviceByIndex(i int) (Device, error)
}

// Device is one GPU. Every getter may return ErrNotSupported or ErrNoPermission.
type Device interface {
	UUID() (string, error)
	Name() (string, error)
	Architecture() (Architecture, error)
	MinorNumber() (int, error)
	PCIBusID() (string, error)
	PersistenceMode() (bool, error)
	// MIGMode is the current and the pending MIG mode.
	MIGMode() (current, pending bool, err error)
	VirtualizationMode() (VirtualizationMode, error)

	// PowerUsage, PowerLimit, PowerDefaultLimit and the constraints are in milliwatts.
	PowerUsage() (uint32, error)
	PowerLimit() (uint32, error)
	PowerDefaultLimit() (uint32, error)
	PowerLimitConstraints() (minimum, maximum uint32, err error)
	// TotalEnergy is the energy since the driver was loaded, in millijoules.
	TotalEnergy() (uint64, error)
	// Temperature and SlowdownTemperature are in °C (GPU sensor; slowdown threshold).
	Temperature() (uint32, error)
	SlowdownTemperature() (uint32, error)
	// ClockEventReasons is the bit mask of nvmlClocksEventReason* (formerly throttle reasons).
	ClockEventReasons() (uint64, error)
	// SMClock and SMClockMax are in MHz.
	SMClock() (uint32, error)
	SMClockMax() (uint32, error)
	Utilization() (Utilization, error)
	Memory() (Memory, error)
	PCIeLinkGeneration() (current, maximum uint32, err error)
	PCIeLinkWidth() (current, maximum uint32, err error)
	// PCIeThroughput is TX and RX in KB/s, sampled by the driver over a short interval.
	PCIeThroughput() (tx, rx uint32, err error)
	PCIeReplayCounter() (uint32, error)
	RetiredPagesPending() (bool, error)
	RemappedRows() (RemappedRows, error)
}

// Utilization is nvmlUtilization_t: percent of time a kernel ran / device memory was read or written.
type Utilization struct {
	GPU    uint32 `json:"gpu"`
	Memory uint32 `json:"memory"`
}

// Memory is nvmlMemory_t (framebuffer), in bytes.
type Memory struct {
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
	Used  uint64 `json:"used"`
}

// RemappedRows is the result of nvmlDeviceGetRemappedRows (Ampere and newer).
type RemappedRows struct {
	Correctable   uint32 `json:"correctable"`
	Uncorrectable uint32 `json:"uncorrectable"`
	Pending       bool   `json:"pending"`
	Failure       bool   `json:"failure"`
}

// Architecture is nvmlDeviceArchitecture_t.
type Architecture uint32

func (a Architecture) String() string {
	switch a {
	case 2:
		return "Kepler"
	case 3:
		return "Maxwell"
	case 4:
		return "Pascal"
	case 5:
		return "Volta"
	case 6:
		return "Turing"
	case 7:
		return "Ampere"
	case 8:
		return "Ada"
	case 9:
		return "Hopper"
	case 10:
		return "Blackwell"
	}
	return fmt.Sprintf("unknown(%d)", uint32(a))
}

// VirtualizationMode is nvmlGpuVirtualizationMode_t.
type VirtualizationMode uint32

// Virtualization modes.
const (
	VirtNone        VirtualizationMode = 0
	VirtPassthrough VirtualizationMode = 1
	VirtVGPU        VirtualizationMode = 2
	VirtHostVGPU    VirtualizationMode = 3
	VirtHostVSGA    VirtualizationMode = 4
)

func (v VirtualizationMode) String() string {
	switch v {
	case VirtNone:
		return "none"
	case VirtPassthrough:
		return "passthrough"
	case VirtVGPU:
		return "vgpu"
	case VirtHostVGPU:
		return "host-vgpu"
	case VirtHostVSGA:
		return "host-vsga"
	}
	return fmt.Sprintf("unknown(%d)", uint32(v))
}

// Clock event reasons (nvmlClocksEventReason*, nvml.h).
const (
	ReasonGpuIdle              uint64 = 0x1
	ReasonApplicationsClocks   uint64 = 0x2
	ReasonSwPowerCap           uint64 = 0x4
	ReasonHwSlowdown           uint64 = 0x8
	ReasonSyncBoost            uint64 = 0x10
	ReasonSwThermalSlowdown    uint64 = 0x20
	ReasonHwThermalSlowdown    uint64 = 0x40
	ReasonHwPowerBrakeSlowdown uint64 = 0x80
	ReasonDisplayClockSetting  uint64 = 0x100
)

// ReasonNames are the reasons exported as hs_skt_gpu_throttle_reason_active{reason}.
var ReasonNames = []struct {
	Bit  uint64
	Name string
}{
	{ReasonGpuIdle, "gpu_idle"},
	{ReasonSwPowerCap, "sw_power_cap"},
	{ReasonHwSlowdown, "hw_slowdown"},
	{ReasonSyncBoost, "sync_boost"},
	{ReasonSwThermalSlowdown, "sw_thermal_slowdown"},
	{ReasonHwThermalSlowdown, "hw_thermal_slowdown"},
	{ReasonHwPowerBrakeSlowdown, "hw_power_brake_slowdown"},
}
