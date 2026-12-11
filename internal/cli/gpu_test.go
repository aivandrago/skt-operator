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

package cli

import (
	"errors"
	"strings"
	"testing"
	"time"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

const podNB = "ml/nb"

func TestRenderGPU(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pw, temp, used, total := 312.4, uint32(61), uint64(6<<30), uint64(80<<30)
	sm := 0.03
	rep := &gpu.Report{
		Node: "gpu-a", Driver: "550.127.05", CUDA: "12.4", Mode: "observe", Updated: now.Add(-4 * time.Second),
		Sources: gpu.Sources{NVML: gpu.SourceState{State: gpu.SourceOK}, DCGM: gpu.SourceState{State: gpu.SourceOK},
			PodResources: gpu.SourceState{State: gpu.SourceOK}, KernelLog: gpu.SourceState{State: "ok", Detail: "syslog"}},
		GPUs: []gpu.GPUReport{{
			Index: 0, UUID: "GPU-a0", Name: "NVIDIA A100-SXM4-80GB", Architecture: "Ampere", Pods: []string{podNB},
			PowerLimitW: 400, PowerDefaultW: 400,
			Reading: &gpu.Reading{PowerW: &pw, TemperatureC: &temp, MemoryUsedBytes: &used, MemoryTotal: &total,
				SMActive: &sm, PCIeLink: "Gen4 x16 (max Gen4 x16)"},
			Capabilities: map[string]string{gpu.CapPower: gpu.CapOK, gpu.CapRemappedRows: gpu.CapNotSupported},
		}},
		Findings: []gpu.Finding{
			{Detector: gpu.DetPCIeLink, Name: "pcie-link", GPU: "GPU-a1", Index: 1, Tier: gpu.TierB, Since: now.Add(-time.Minute),
				Recommendation: "link at Gen3 x8 under load"},
			{Detector: gpu.DetIdleAllocation, Name: "idle-allocation", GPU: "GPU-a0", Index: 0, Tier: gpu.TierB,
				Pods: []string{podNB}, Since: now.Add(-2 * time.Hour), Recommendation: "allocated GPU nearly idle",
				Note: "coarse: NVML utilization"},
			{Detector: gpu.DetHealth, Name: "health", GPU: "GPU-a2", Index: 2, Tier: gpu.TierReport, Class: gpu.XIDApplication,
				Since: now, Recommendation: "XID 13"},
		},
		Errors: map[string]int{"dcgm": 2}, LastError: "dcgm: timeout",
	}
	other := &gpu.Report{Node: "gpu-b", Updated: now, Findings: []gpu.Finding{
		{Detector: gpu.DetHealth, Name: "health", GPU: "PCI:0000:3b:00", Index: -1, Tier: gpu.TierReport,
			Class: gpu.XIDHardware, Since: now.Add(-3 * time.Hour), Recommendation: "XID 79 ×1 (GPU has fallen off the bus)"},
	}, Sources: gpu.Sources{NVML: gpu.SourceState{State: gpu.SourceUnavailable}}}
	var b strings.Builder
	err := RenderGPU(&b, []GPUNodeResult{{Node: "gpu-a", Report: rep}, {Node: "gpu-b", Report: other},
		{Node: "gpu-c", Err: errors.New("boom")}}, now)
	if err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, s := range []string{
		"550.127.05", "12.4", "4s ago", "error: boom", "unavailable",
		"NVIDIA A100-SXM4-80GB", "Ampere", "ml/nb", "312 W", "400/400 W", "61 °C", "SM 3%", "6.0/80 GiB",
		"Gen4 x16 (max Gen4 x16)", "remappedRows",
		"GD1 idle-allocation", "[coarse: NVML utilization]", "2h00m",
		"GD8 health (hardware)", "PCI:0000:3b:00", "gpu-a agent errors: dcgm 2; last: dcgm: timeout",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q in:\n%s", s, out)
		}
	}
	// Hardware faults first, then idle allocations, then the rest, application XIDs last.
	order := []string{"GD8 health (hardware)", "GD1 idle-allocation", "GD6 pcie-link", "GD8 health (application)"}
	last := -1
	for _, s := range order {
		i := strings.Index(out, s)
		if i < last {
			t.Errorf("%q out of order in:\n%s", s, out)
		}
		last = i
	}
}
