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
	"cmp"
	"time"
)

// Report is what one skt-gpu-agent knows about its node; served as JSON on /report and read by
// `kubectl skt gpu`. It stands in for NodeTuningState status.gpu until G2.
type Report struct {
	Node            string         `json:"node"`
	AgentVersion    string         `json:"agentVersion"`
	Mode            string         `json:"mode"` // always "observe" in G1
	Driver          string         `json:"driver,omitempty"`
	CUDA            string         `json:"cuda,omitempty"`
	Sources         Sources        `json:"sources"`
	Started         time.Time      `json:"started"`
	Updated         time.Time      `json:"updated"`
	IntervalSeconds float64        `json:"intervalSeconds"`
	GPUs            []GPUReport    `json:"gpus"`
	Findings        []Finding      `json:"findings"`
	Errors          map[string]int `json:"errors,omitempty"` // per stage, since the agent started
	LastError       string         `json:"lastError,omitempty"`
}

// Source states.
const (
	SourceOK          = "ok"
	SourceUnavailable = "unavailable"
	SourceDisabled    = "disabled"
)

// SourceState says whether a data source works.
type SourceState struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// Sources are the agent's data sources (docs/gpu.md §6).
type Sources struct {
	NVML         SourceState `json:"nvml"`
	DCGM         SourceState `json:"dcgm"`
	PodResources SourceState `json:"podResources"`
	KernelLog    SourceState `json:"kernelLog"`
}

// GPUReport is one GPU: inventory, capability map, latest reading and detector states.
type GPUReport struct {
	Index          int      `json:"index"`
	UUID           string   `json:"uuid"`
	Name           string   `json:"name"`
	Architecture   string   `json:"architecture,omitempty"`
	MinorNumber    *int     `json:"minorNumber,omitempty"`
	PCIBusID       string   `json:"pciBusId,omitempty"`
	Virtualization string   `json:"virtualization,omitempty"`
	Persistence    *bool    `json:"persistenceMode,omitempty"`
	MIG            *bool    `json:"migMode,omitempty"`
	Pods           []string `json:"pods,omitempty"` // namespace/name the GPU is allocated to
	// Power limits in W, when readable.
	PowerLimitW   float64  `json:"powerLimitW,omitempty"`
	PowerDefaultW float64  `json:"powerDefaultLimitW,omitempty"`
	PowerMinW     float64  `json:"powerMinLimitW,omitempty"`
	PowerMaxW     float64  `json:"powerMaxLimitW,omitempty"`
	Reading       *Reading `json:"reading,omitempty"`
	// Capabilities: getter → ok | not supported | no permission | error: …
	Capabilities map[string]string `json:"capabilities"`
	// Detectors: detector → ok | active | warming up | insufficient signal: …
	Detectors map[string]string `json:"detectors"`
}

// Reading is the latest sample of a GPU, values it does not give omitted.
type Reading struct {
	PowerW          *float64      `json:"powerW,omitempty"`
	EnergyJ         *float64      `json:"energyJ,omitempty"`
	TemperatureC    *uint32       `json:"temperatureC,omitempty"`
	SlowdownC       *uint32       `json:"slowdownC,omitempty"`
	SMClockMHz      *uint32       `json:"smClockMHz,omitempty"`
	SMClockMaxMHz   *uint32       `json:"smClockMaxMHz,omitempty"`
	UtilizationGPU  *uint32       `json:"utilizationGpuPercent,omitempty"`
	UtilizationMem  *uint32       `json:"utilizationMemoryPercent,omitempty"`
	MemoryUsedBytes *uint64       `json:"memoryUsedBytes,omitempty"`
	MemoryTotal     *uint64       `json:"memoryTotalBytes,omitempty"`
	PCIeLink        string        `json:"pcieLink,omitempty"` // "Gen4 x16 (max Gen4 x16)"
	PCIeTXKBps      *uint32       `json:"pcieTxKBps,omitempty"`
	PCIeRXKBps      *uint32       `json:"pcieRxKBps,omitempty"`
	PCIeReplays     *uint32       `json:"pcieReplays,omitempty"`
	ClockReasons    []string      `json:"clockEventReasons,omitempty"`
	SMActive        *float64      `json:"smActive,omitempty"`
	DRAMActive      *float64      `json:"dramActive,omitempty"`
	TensorActive    *float64      `json:"tensorActive,omitempty"`
	RetiredPending  *bool         `json:"retiredPagesPending,omitempty"`
	RowRemap        *RemappedRows `json:"remappedRows,omitempty"`
}

// Finding is a detector's result for one GPU (and the pods on it).
type Finding struct {
	Detector string   `json:"detector"` // GD1…
	Name     string   `json:"name"`     // idle-allocation…
	GPU      string   `json:"gpu"`      // UUID, or "PCI:<bus>" for an XID of a GPU NVML does not list
	Index    int      `json:"index"`    // -1 when the GPU is not known to NVML
	Product  string   `json:"product,omitempty"`
	Pods     []string `json:"pods,omitempty"`
	Tier     string   `json:"tier"`
	// Class: for GD8 hardware | application | unknown; empty for the others.
	Class          string             `json:"class,omitempty"`
	Since          time.Time          `json:"since"`
	Evidence       map[string]float64 `json:"evidence"`
	Note           string             `json:"note,omitempty"`
	Recommendation string             `json:"recommendation"`
}

// Rank orders findings for people: hardware faults first, then idle allocations, then the rest, and
// application XIDs last.
func (f Finding) Rank() int {
	switch {
	case f.Detector == DetHealth && f.Class == XIDHardware:
		return 0
	case f.Detector == DetHealth && f.Class == XIDUnknown:
		return 1
	case f.Detector == DetIdleAllocation:
		return 2
	case f.Detector == DetHealth:
		return 4
	}
	return 3
}

// CompareFindings is the report order: Rank, then detector, then GPU index.
func CompareFindings(a, b Finding) int {
	return cmp.Or(cmp.Compare(a.Rank(), b.Rank()), cmp.Compare(a.Detector, b.Detector), cmp.Compare(a.Index, b.Index),
		cmp.Compare(a.GPU, b.GPU), cmp.Compare(a.Class, b.Class))
}
