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

import "time"

// Detectors of G1 (docs/gpu.md §6). GD4, GD5 (experiments) come with the applier in G2; GD7 in G3.
const (
	DetIdleAllocation = "GD1"
	DetPowerThrottle  = "GD2"
	DetThermal        = "GD3"
	DetPCIeLink       = "GD6"
	DetHealth         = "GD8"
	DetMemoryHeadroom = "GD9"
)

// DetectorNames are the spec names of the detectors.
var DetectorNames = map[string]string{
	DetIdleAllocation: "idle-allocation",
	DetPowerThrottle:  "power-throttle",
	DetThermal:        "thermal",
	DetPCIeLink:       "pcie-link",
	DetHealth:         "health",
	DetMemoryHeadroom: "memory-headroom",
}

// Detectors in report order.
var Detectors = []string{DetHealth, DetIdleAllocation, DetPowerThrottle, DetThermal, DetPCIeLink, DetMemoryHeadroom}

// Tiers of a finding (docs/gpu.md §5). TierReport is for health: reported and gated, never tuned.
const (
	TierA      = "A"
	TierB      = "B"
	TierReport = "report"
)

// Thresholds. These are the starting values of docs/gpu.md §6, to be calibrated on real GPUs in G2.
const (
	// DefaultInterval is the sample interval; LongWindow is GD1's window, ShortWindow every other detector's.
	DefaultInterval = 10 * time.Second
	LongWindow      = time.Hour
	ShortWindow     = 5 * time.Minute
	// MinCoverage is the share of a window's expected samples a detector needs before it judges.
	MinCoverage = 0.8

	// A sample is busy when DCGM SM active ≥ BusySMActive, or NVML utilization ≥ BusyUtilization %.
	BusySMActive    = 0.05
	BusyUtilization = 5

	// GD1: an allocated GPU whose mean SM active is below IdleSMActive (DCGM), or mean NVML utilization
	// below IdleUtilization % (coarse: the share of time any kernel ran, an upper bound of SM active), and
	// whose peak framebuffer use stays below IdleMemoryRatio of the total, over LongWindow.
	IdleSMActive    = 0.15
	IdleUtilization = 15
	IdleMemoryRatio = 0.5

	// GD2: SwPowerCap active in more than PowerCapShare of the busy samples, with the limit below the
	// default. MinBusySamples busy samples are needed before the share is judged.
	PowerCapShare  = 0.2
	MinBusySamples = 6

	// GD3: a thermal or power-brake slowdown reason in at least ThermalShare of the samples, or the
	// temperature within ThermalMarginC of the slowdown threshold.
	ThermalShare   = 0.05
	ThermalMarginC = 5

	// GD6: the link is judged only in samples with TX+RX ≥ PCIeLoadKBps (idle GPUs lower the link on
	// purpose). Degraded when below the maximum generation or width in at least PCIeDegradedShare of at
	// least PCIeMinLoaded loaded samples. Replays: PCIeReplaysPerMin or more per minute (DCGM's health
	// watch uses 8/min).
	PCIeLoadKBps      = 500_000
	PCIeMinLoaded     = 3
	PCIeDegradedShare = 0.5
	PCIeReplaysPerMin = 8

	// GD8: a hardware-class XID keeps the GPU in the report (and, from G2, behind the health gate) for
	// HealthWindow; application XIDs for AppXIDWindow.
	HealthWindow = 24 * time.Hour
	AppXIDWindow = time.Hour

	// GD9: framebuffer used above MemoryFullRatio in at least MemoryFullShare of the samples.
	MemoryFullRatio = 0.95
	MemoryFullShare = 0.5
)

// XID classes.
const (
	XIDHardware    = "hardware"
	XIDApplication = "application"
	XIDUnknown     = "unknown"
)

// XIDTable classifies the XIDs G1 knows (NVIDIA's XID catalogue). Hardware/infrastructure XIDs point at
// the GPU, its memory, its link or its firmware; application XIDs at the program that ran. An XID not in
// the table is "unknown": reported, below hardware.
var XIDTable = map[int]struct{ Class, Text string }{
	13:  {XIDApplication, "graphics engine exception"},
	31:  {XIDApplication, "GPU memory page fault"},
	43:  {XIDApplication, "GPU stopped processing (application)"},
	45:  {XIDApplication, "preemptive cleanup after a previous error"},
	48:  {XIDHardware, "double-bit ECC error"},
	63:  {XIDHardware, "ECC page retirement or row remapping recorded"},
	64:  {XIDHardware, "ECC page retirement or row remapping failed"},
	74:  {XIDHardware, "NVLink error"},
	79:  {XIDHardware, "GPU has fallen off the bus"},
	92:  {XIDHardware, "high single-bit ECC error rate"},
	94:  {XIDHardware, "contained ECC error"},
	95:  {XIDHardware, "uncontained ECC error"},
	119: {XIDHardware, "GSP RPC timeout"},
	120: {XIDHardware, "GSP error"},
}

// ClassifyXID returns the class and a short description of an XID.
func ClassifyXID(xid int) (class, text string) {
	if e, ok := XIDTable[xid]; ok {
		return e.Class, e.Text
	}
	return XIDUnknown, "not in the agent's table"
}
