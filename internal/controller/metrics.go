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

package controller

import (
	"context"
	"regexp"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

// Rollback classes: the reason label of hs_skt_rollbacks_total (the full reason is in status and the Event).
const (
	RollbackSLO           = "slo"
	RollbackVerdict       = "verdict"
	RollbackNodeNotReady  = "node_not_ready"
	RollbackNewSymptom    = "new_symptom"
	RollbackAgent         = "agent"
	RollbackApplyTimeout  = "apply_timeout"
	RollbackAbort         = "abort"
	RollbackPolicyDeleted = "policy_deleted"
)

var rollbacksTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "hs_skt_rollbacks_total",
	Help: "Experiments rolled back, by class of reason.",
}, []string{"reason"})

func init() {
	metrics.Registry.MustRegister(rollbacksTotal)
}

const (
	lExperiment = "experiment"
	lPolicy     = "policy"
	lDetector   = "detector"
)

var (
	descPhase = prometheus.NewDesc("hs_skt_experiment_phase", "1 for the experiment's current phase.",
		[]string{lExperiment, lPolicy, lDetector, "phase"}, nil)
	descVerdict = prometheus.NewDesc("hs_skt_experiment_verdict", "1 for the experiment's verdict, once there is one.",
		[]string{lExperiment, lPolicy, lDetector, "verdict"}, nil)
	descDelta = prometheus.NewDesc("hs_skt_experiment_delta",
		"Canary minus control: relative for latency, absolute (fraction) for the error ratio; the estimate and the "+
			"95% CI bounds.", []string{lExperiment, lPolicy, "metric", "quantile"}, nil)
	descRestore = prometheus.NewDesc("hs_skt_experiment_rollback_seconds",
		"Seconds from a rollback's trigger to the originals confirmed back on every affected node.",
		[]string{lExperiment, lPolicy}, nil)
	descPoolNodes = prometheus.NewDesc("hs_skt_pool_nodes", "Nodes a TuningPolicy selects, and those without an agent.",
		[]string{lPolicy, "agent"}, nil)
	descPoolSymptom = prometheus.NewDesc("hs_skt_pool_symptom_nodes", "Nodes of a pool where a detector is active.",
		[]string{lPolicy, lDetector}, nil)
)

// Metrics exposes policies and experiments from the cache at scrape time (SPEC §14).
type Metrics struct {
	Reader client.Reader
}

// Describe implements prometheus.Collector.
func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descPhase, descVerdict, descDelta, descRestore, descPoolNodes, descPoolSymptom} {
		ch <- d
	}
}

// Collect implements prometheus.Collector. Before the cache is ready it yields nothing.
func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pols sktv1alpha1.TuningPolicyList
	if err := m.Reader.List(ctx, &pols); err == nil {
		for _, p := range pols.Items {
			s := p.Status
			ch <- prometheus.MustNewConstMetric(descPoolNodes, prometheus.GaugeValue,
				float64(s.Nodes-s.NodesWithoutAgent), p.Name, "yes")
			ch <- prometheus.MustNewConstMetric(descPoolNodes, prometheus.GaugeValue, float64(s.NodesWithoutAgent),
				p.Name, "no")
			for _, sym := range s.Symptoms {
				ch <- prometheus.MustNewConstMetric(descPoolSymptom, prometheus.GaugeValue, float64(sym.Nodes), p.Name,
					sym.Detector)
			}
		}
	}
	var exps sktv1alpha1.TuningExperimentList
	if err := m.Reader.List(ctx, &exps); err != nil {
		return
	}
	for _, e := range exps.Items {
		phase := e.Status.Phase
		if phase == "" {
			phase = sktv1alpha1.PhaseProposed
		}
		ch <- prometheus.MustNewConstMetric(descPhase, prometheus.GaugeValue, 1, e.Name, e.Spec.Policy, e.Spec.Detector,
			phase)
		if e.Status.Verdict != "" {
			ch <- prometheus.MustNewConstMetric(descVerdict, prometheus.GaugeValue, 1, e.Name, e.Spec.Policy,
				e.Spec.Detector, e.Status.Verdict)
		}
		for _, c := range e.Status.SLO {
			est, ok1 := parsePercent(c.Delta)
			lo, hi, ok2 := parseCI(c.CI95)
			if !ok1 || !ok2 {
				continue
			}
			for q, v := range map[string]float64{"estimate": est, "low": lo, "high": hi} {
				ch <- prometheus.MustNewConstMetric(descDelta, prometheus.GaugeValue, v, e.Name, e.Spec.Policy, c.Metric, q)
			}
		}
		if rb := e.Status.Rollback; rb != nil && rb.Seconds != "" {
			if v, err := strconv.ParseFloat(rb.Seconds, 64); err == nil {
				ch <- prometheus.MustNewConstMetric(descRestore, prometheus.GaugeValue, v, e.Name, e.Spec.Policy)
			}
		}
	}
}

var numRe = regexp.MustCompile(`[-+]?[0-9]*\.?[0-9]+`)

// parsePercent reads "+15.3%" or "-0.20pp" (status strings) back as a fraction: 0.153, -0.002.
func parsePercent(s string) (float64, bool) {
	n := numRe.FindString(s)
	if n == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(n, 64)
	return v / 100, err == nil
}

// parseCI reads "[-18.9%, -11.5%]" as two fractions.
func parseCI(s string) (float64, float64, bool) {
	n := numRe.FindAllString(s, 2)
	if len(n) != 2 {
		return 0, 0, false
	}
	lo, err1 := strconv.ParseFloat(n[0], 64)
	hi, err2 := strconv.ParseFloat(n[1], 64)
	return lo / 100, hi / 100, err1 == nil && err2 == nil
}
