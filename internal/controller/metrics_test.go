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
	"math"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

func TestParseDeltas(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	if v, ok := parsePercent("-17.5%"); !ok || !near(v, -0.175) {
		t.Errorf("percent %v %v", v, ok)
	}
	if v, ok := parsePercent("+0.20pp"); !ok || !near(v, 0.002) {
		t.Errorf("pp %v %v", v, ok)
	}
	if _, ok := parsePercent("n/a"); ok {
		t.Error("n/a parsed")
	}
	if lo, hi, ok := parseCI("[-21.0%, -13.9%]"); !ok || !near(lo, -0.21) || !near(hi, -0.139) {
		t.Errorf("ci %v %v %v", lo, hi, ok)
	}
	if _, _, ok := parseCI("[-21.0%]"); ok {
		t.Error("half a CI parsed")
	}
}

func TestMetricsCollector(t *testing.T) {
	sch := runtime.NewScheme()
	if err := sktv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	pol := &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Status: sktv1alpha1.TuningPolicyStatus{Nodes: 5, NodesWithoutAgent: 1,
			Symptoms: []sktv1alpha1.PoolSymptom{{Detector: "softnet", Nodes: 3}}}}
	exp := &sktv1alpha1.TuningExperiment{ObjectMeta: metav1.ObjectMeta{Name: "web-softnet-1"},
		Spec: sktv1alpha1.TuningExperimentSpec{Policy: "web", Detector: "softnet"},
		Status: sktv1alpha1.TuningExperimentStatus{Phase: sktv1alpha1.PhaseRolledBack, Verdict: sktv1alpha1.VerdictRegressed,
			SLO:      []sktv1alpha1.Comparison{{Metric: "latency_p99", Delta: "+12.0%", CI95: "[+8.0%, +16.0%]"}},
			Rollback: &sktv1alpha1.RollbackStatus{Reason: "slo", Seconds: "7.3"}}}
	c := fake.NewClientBuilder().WithScheme(sch).WithObjects(pol, exp).Build()
	want := `
# HELP hs_skt_experiment_delta Canary minus control: relative for latency, absolute (fraction) for the error ratio; the estimate and the 95% CI bounds.
# TYPE hs_skt_experiment_delta gauge
hs_skt_experiment_delta{experiment="web-softnet-1",metric="latency_p99",policy="web",quantile="estimate"} 0.12
hs_skt_experiment_delta{experiment="web-softnet-1",metric="latency_p99",policy="web",quantile="high"} 0.16
hs_skt_experiment_delta{experiment="web-softnet-1",metric="latency_p99",policy="web",quantile="low"} 0.08
# HELP hs_skt_experiment_phase 1 for the experiment's current phase.
# TYPE hs_skt_experiment_phase gauge
hs_skt_experiment_phase{detector="softnet",experiment="web-softnet-1",phase="RolledBack",policy="web"} 1
# HELP hs_skt_experiment_rollback_seconds Seconds from a rollback's trigger to the originals confirmed back on every affected node.
# TYPE hs_skt_experiment_rollback_seconds gauge
hs_skt_experiment_rollback_seconds{experiment="web-softnet-1",policy="web"} 7.3
# HELP hs_skt_experiment_verdict 1 for the experiment's verdict, once there is one.
# TYPE hs_skt_experiment_verdict gauge
hs_skt_experiment_verdict{detector="softnet",experiment="web-softnet-1",policy="web",verdict="regressed"} 1
# HELP hs_skt_pool_nodes Nodes a TuningPolicy selects, and those without an agent.
# TYPE hs_skt_pool_nodes gauge
hs_skt_pool_nodes{agent="no",policy="web"} 1
hs_skt_pool_nodes{agent="yes",policy="web"} 4
# HELP hs_skt_pool_symptom_nodes Nodes of a pool where a detector is active.
# TYPE hs_skt_pool_symptom_nodes gauge
hs_skt_pool_symptom_nodes{detector="softnet",policy="web"} 3
`
	if err := testutil.CollectAndCompare(&Metrics{Reader: c}, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}
