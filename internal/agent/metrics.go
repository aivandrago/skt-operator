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

package agent

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	lNode     = "node"
	lDetector = "detector"
)

var (
	descRate = prometheus.NewDesc("hs_skt_symptom_rate",
		"Rate per second of a kernel counter a detector reads, last sample window.",
		[]string{lNode, "netns", "pod", lDetector, "counter"}, nil)
	descActive = prometheus.NewDesc("hs_skt_symptom_active",
		"1 while a detector's symptom is active (threshold crossed for the minimum duration).",
		[]string{lNode, "netns", "pod", lDetector}, nil)
	descActivations = prometheus.NewDesc("hs_skt_symptom_activations_total",
		"Times a detector's symptom became active since the agent started.",
		[]string{lNode, lDetector}, nil)
	descParam = prometheus.NewDesc("hs_skt_parameter_value",
		"Current host value of a catalogue parameter.",
		[]string{lNode, "backend", "scope", "key", "device"}, nil)
	descRec = prometheus.NewDesc("hs_skt_recommendations",
		"Tier A recommendations the agent would propose (observe mode: none applied).",
		[]string{lNode, "tier", "id"}, nil)
	descErrors = prometheus.NewDesc("hs_skt_agent_errors_total",
		"Errors reading kernel counters, per stage.",
		[]string{lNode, "stage"}, nil)
	descConflicts = prometheus.NewDesc("hs_skt_conflicts_total",
		"Values SKT stopped managing or refused because another owner holds them (SPEC §11).",
		[]string{lNode, "backend", "key", "owner"}, nil)
	descInfo = prometheus.NewDesc("hs_skt_agent_info",
		"Agent build and node facts.",
		[]string{lNode, "version", "kernel", "btf", "mode"}, nil)
)

// Collector exposes an Agent's latest sample as Prometheus metrics (SPEC §14).
type Collector struct{ Agent *Agent }

// Describe implements prometheus.Collector.
func (c Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descRate, descActive, descActivations, descParam, descRec, descErrors, descInfo,
		descConflicts} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c Collector) Collect(ch chan<- prometheus.Metric) {
	s := c.Agent.Snapshot()
	r := s.Report
	n := r.Node
	ch <- prometheus.MustNewConstMetric(descInfo, prometheus.GaugeValue, 1,
		n, r.AgentVersion, r.Kernel, strconv.FormatBool(r.BTF), r.Mode)
	for _, v := range s.Series {
		ns := strconv.FormatUint(v.Netns, 10)
		active := 0.0
		if v.Active {
			active = 1
		}
		ch <- prometheus.MustNewConstMetric(descActive, prometheus.GaugeValue, active, n, ns, v.Pod, v.Detector)
		for ctr, rate := range v.Rates {
			ch <- prometheus.MustNewConstMetric(descRate, prometheus.GaugeValue, rate, n, ns, v.Pod, v.Detector, ctr)
		}
	}
	for d, k := range r.Activations {
		ch <- prometheus.MustNewConstMetric(descActivations, prometheus.CounterValue, float64(k), n, d)
	}
	for _, p := range r.Capabilities {
		if v, err := strconv.ParseFloat(p.Value, 64); err == nil {
			ch <- prometheus.MustNewConstMetric(descParam, prometheus.GaugeValue, v, n, p.Backend, string(p.Scope), p.Key, "")
		}
	}
	for _, rec := range r.Recommendations {
		ch <- prometheus.MustNewConstMetric(descRec, prometheus.GaugeValue, 1, n, rec.Tier, RecommendationID(rec))
	}
	for stage, k := range r.Errors {
		ch <- prometheus.MustNewConstMetric(descErrors, prometheus.CounterValue, float64(k), n, stage)
	}
	if c.Agent.Conflicts != nil {
		for k, v := range c.Agent.Conflicts() {
			ch <- prometheus.MustNewConstMetric(descConflicts, prometheus.CounterValue, float64(v), n, k.Backend, k.Key,
				k.Owner)
		}
	}
}

// RecommendationID is "detector/backend:key@target", target = lNode or the pod.
func RecommendationID(r Recommendation) string {
	target := lNode
	if r.Pod != "" {
		target = r.Pod
	}
	return strings.Join([]string{r.Detector, r.Backend + ":" + r.Key + "@" + target}, "/")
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
