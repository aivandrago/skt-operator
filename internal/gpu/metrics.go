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
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	lNode = "node"
	lGPU  = "gpu"
)

// Metrics of docs/gpu.md §12 that apply to G1. The gpu label is the GPU UUID everywhere;
// hs_skt_gpu_info maps it to the index and the product.
var (
	descAgentInfo = prometheus.NewDesc("hs_skt_gpu_agent_info",
		"GPU agent build, driver and data sources (state of nvml, dcgm, podresources, kernel log).",
		[]string{lNode, "version", "mode", "driver", "cuda", "nvml", "dcgm", "podresources", "kernellog"}, nil)
	descInfo = prometheus.NewDesc("hs_skt_gpu_info",
		"One per GPU: index, product, architecture, virtualisation and MIG mode.",
		[]string{lNode, lGPU, "index", "product", "architecture", "virtualization", "mig"}, nil)
	descSymptom = prometheus.NewDesc("hs_skt_gpu_symptom_active",
		"1 while a GPU detector's finding is active on a GPU.",
		[]string{lNode, lGPU, "detector"}, nil)
	descParam = prometheus.NewDesc("hs_skt_gpu_parameter_value",
		"Current value of a GPU parameter of the nvml backend (power_limit in W).",
		[]string{lNode, lGPU, "key"}, nil)
	descDefaultLimit = prometheus.NewDesc("hs_skt_gpu_power_default_limit_watts",
		"Default power limit of the GPU.", []string{lNode, lGPU}, nil)
	descPower = prometheus.NewDesc("hs_skt_gpu_power_watts",
		"Power draw of the GPU.", []string{lNode, lGPU}, nil)
	descEnergy = prometheus.NewDesc("hs_skt_gpu_energy_joules_total",
		"Energy used by the GPU since the driver was loaded.", []string{lNode, lGPU}, nil)
	descTemp = prometheus.NewDesc("hs_skt_gpu_temperature_celsius",
		"GPU temperature.", []string{lNode, lGPU}, nil)
	descSMClock = prometheus.NewDesc("hs_skt_gpu_sm_clock_mhz",
		"Current SM clock.", []string{lNode, lGPU}, nil)
	descUtil = prometheus.NewDesc("hs_skt_gpu_utilization_ratio",
		"NVML utilization (kind=gpu: a kernel ran; kind=memory: memory read or written) and, from the DCGM "+
			"exporter, SM, DRAM and tensor pipe activity.", []string{lNode, lGPU, "kind"}, nil)
	descMem = prometheus.NewDesc("hs_skt_gpu_memory_bytes",
		"Framebuffer memory (state=used|total).", []string{lNode, lGPU, "state"}, nil)
	descReason = prometheus.NewDesc("hs_skt_gpu_throttle_reason_active",
		"1 while a clock event (throttle) reason is active.", []string{lNode, lGPU, "reason"}, nil)
	descLink = prometheus.NewDesc("hs_skt_gpu_pcie_link",
		"PCIe link generation and width, current and maximum.", []string{lNode, lGPU, "kind", "state"}, nil)
	descReplays = prometheus.NewDesc("hs_skt_gpu_pcie_replays_total",
		"PCIe replay counter of the GPU.", []string{lNode, lGPU}, nil)
	descHealth = prometheus.NewDesc("hs_skt_gpu_health",
		"1 while a health condition holds (GD8): xid_hardware, xid_application, xid_unknown, "+
			"retired_pages_pending, row_remap_pending, row_remap_failure.", []string{lNode, lGPU, "reason"}, nil)
	descXIDs = prometheus.NewDesc("hs_skt_gpu_xid_errors_total",
		"XIDs found in the kernel log since the agent started, per class.", []string{lNode, lGPU, "class"}, nil)
	descIdle = prometheus.NewDesc("hs_skt_gpu_idle_seconds_total",
		"Seconds a GPU allocated to the pod was idle (SM active or utilization below the GD1 threshold).",
		[]string{lNode, "namespace", "pod"}, nil)
	descErrors = prometheus.NewDesc("hs_skt_gpu_agent_errors_total",
		"Errors of the GPU agent, per stage.", []string{lNode, "stage"}, nil)
)

// Collector exposes an Agent's latest sample as Prometheus metrics.
type Collector struct{ Agent *Agent }

// Describe implements prometheus.Collector.
func (c Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descAgentInfo, descInfo, descSymptom, descParam, descDefaultLimit, descPower,
		descEnergy, descTemp, descSMClock, descUtil, descMem, descReason, descLink, descReplays, descHealth, descXIDs,
		descIdle, descErrors} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c Collector) Collect(ch chan<- prometheus.Metric) {
	snap := c.Agent.snapshot()
	r := snap.report
	n := r.Node
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, append([]string{n}, labels...)...)
	}
	counter := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v, append([]string{n}, labels...)...)
	}
	s := r.Sources
	gauge(descAgentInfo, 1, r.AgentVersion, r.Mode, r.Driver, r.CUDA, s.NVML.State, s.DCGM.State, s.PodResources.State,
		s.KernelLog.State)
	active := map[[2]string]bool{}
	health := map[[2]string]bool{}
	for _, f := range r.Findings {
		active[[2]string{f.GPU, f.Detector}] = true
		if f.Detector == DetHealth {
			if f.Class != "" && hasXID(f.Evidence) {
				health[[2]string{f.GPU, "xid_" + f.Class}] = true
			}
			for k, reason := range map[string]string{"retiredPagesPending": "retired_pages_pending",
				"rowRemapPending": "row_remap_pending", "rowRemapFailure": "row_remap_failure"} {
				if f.Evidence[k] > 0 {
					health[[2]string{f.GPU, reason}] = true
				}
			}
		}
	}
	for _, g := range r.GPUs {
		id := g.UUID
		mig := ""
		if g.MIG != nil {
			mig = strconv.FormatBool(*g.MIG)
		}
		gauge(descInfo, 1, id, strconv.Itoa(g.Index), g.Name, g.Architecture, g.Virtualization, mig)
		for _, det := range Detectors {
			gauge(descSymptom, b2f(active[[2]string{id, det}]), id, det)
		}
		for _, reason := range []string{"xid_hardware", "xid_application", "xid_unknown", "retired_pages_pending",
			"row_remap_pending", "row_remap_failure"} {
			gauge(descHealth, b2f(health[[2]string{id, reason}]), id, reason)
		}
		smp, ok := snap.samples[id]
		if !ok {
			continue
		}
		sampleMetrics(smp, id, gauge, counter)
	}
	for k, v := range snap.xidTotals {
		counter(descXIDs, float64(v), k[0], k[1])
	}
	for p, secs := range snap.idle {
		counter(descIdle, secs, p.Namespace, p.Name)
	}
	for stage, k := range r.Errors {
		counter(descErrors, float64(k), stage)
	}
}

type emit func(d *prometheus.Desc, v float64, labels ...string)

func sampleMetrics(s Sample, id string, gauge, counter emit) {
	if s.LimitMW.OK {
		gauge(descParam, watts(s.LimitMW.V), id, "power_limit")
	}
	if s.DefaultMW.OK {
		gauge(descDefaultLimit, watts(s.DefaultMW.V), id)
	}
	if s.PowerMW.OK {
		gauge(descPower, watts(s.PowerMW.V), id)
	}
	if s.EnergyMJ.OK {
		counter(descEnergy, float64(s.EnergyMJ.V)/1000, id)
	}
	if s.TempC.OK {
		gauge(descTemp, float64(s.TempC.V), id)
	}
	if s.SMMHz.OK {
		gauge(descSMClock, float64(s.SMMHz.V), id)
	}
	if s.Util.OK {
		gauge(descUtil, float64(s.Util.V.GPU)/100, id, "gpu")
		gauge(descUtil, float64(s.Util.V.Memory)/100, id, "memory")
	}
	for kind, v := range map[string]Opt[float64]{"sm_active": s.SMActive, "dram_active": s.DRAMActive,
		"tensor_active": s.TensorActive} {
		if v.OK {
			gauge(descUtil, v.V, id, kind)
		}
	}
	if s.Mem.OK {
		gauge(descMem, float64(s.Mem.V.Used), id, "used")
		gauge(descMem, float64(s.Mem.V.Total), id, "total")
	}
	if s.Reasons.OK {
		for _, rn := range ReasonNames {
			gauge(descReason, b2f(s.Reasons.V&rn.Bit != 0), id, rn.Name)
		}
	}
	if s.Gen.OK {
		gauge(descLink, float64(s.Gen.V), id, "generation", "current")
		gauge(descLink, float64(s.GenMax.V), id, "generation", "max")
	}
	if s.Width.OK {
		gauge(descLink, float64(s.Width.V), id, "width", "current")
		gauge(descLink, float64(s.WidthMax.V), id, "width", "max")
	}
	if s.Replays.OK {
		counter(descReplays, float64(s.Replays.V), id)
	}
}

func hasXID(ev map[string]float64) bool {
	for k := range ev {
		if len(k) > 3 && k[:3] == "xid" {
			return true
		}
	}
	return false
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// Handler serves /metrics, /report (JSON) and /healthz.
func Handler(a *Agent) http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(Collector{Agent: a})
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/report", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(a.Report())
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if a.Report().Updated.IsZero() {
			http.Error(w, "no sample yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}
