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
	"bytes"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

func TestRenderExperiments(t *testing.T) {
	now := time.Now()
	restored := metav1.NewTime(now)
	items := []sktv1alpha1.TuningExperiment{
		{ObjectMeta: metav1.ObjectMeta{Name: "api-listen-queue-1", CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour))},
			Spec:   sktv1alpha1.TuningExperimentSpec{Policy: "api", Detector: "listen-queue"},
			Status: sktv1alpha1.TuningExperimentStatus{Phase: sktv1alpha1.PhaseAwaitingRollout, Verdict: "improved"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "api-softnet-2", CreationTimestamp: metav1.NewTime(now.Add(-time.Minute))},
			Spec: sktv1alpha1.TuningExperimentSpec{Policy: "api", Detector: "softnet", Hypothesis: "softnet on 1 of 4",
				Parameters: []sktv1alpha1.ExperimentParameter{{Backend: "sysctl", Key: "net.core.netdev_max_backlog",
					From: "1000", To: "2000", Scope: "node"}}},
			Status: sktv1alpha1.TuningExperimentStatus{Phase: sktv1alpha1.PhaseRolledBack, Verdict: "regressed",
				CanaryNodes: []string{"n1"}, ControlNodes: []string{"n2", "n3"},
				SLO: []sktv1alpha1.Comparison{{Metric: "p99_latency_s", Control: "0.05", Canary: "0.075", Delta: "+50.0%",
					CI95: "[+40.0%, +60.0%]", Samples: 3}},
				Rollback: &sktv1alpha1.RollbackStatus{Reason: "p99 +50%", TriggeredAt: restored, RestoredAt: &restored,
					Seconds: "7.3"}}},
	}
	var b bytes.Buffer
	if err := RenderExperiments(&b, items, now); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	t.Log("\n" + out)
	if strings.Index(out, "api-softnet-2") > strings.Index(out, "api-listen-queue-1") {
		t.Error("newest first")
	}
	if !strings.Contains(out, "kubectl skt approve --rollout api-listen-queue-1") {
		t.Error("next step missing")
	}
	b.Reset()
	if err := RenderExperiment(&b, &items[1]); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + b.String())
	for _, want := range []string{"canary      n1", "control     n2, n3", "+50.0%", "restored 7.3 s after the trigger",
		"sysctl:net.core.netdev_max_backlog  1000 -> 2000"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}
