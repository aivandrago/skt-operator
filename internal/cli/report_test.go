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

	"hypersurgery.dev/skt-operator/internal/agent"
)

func TestRender(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	since := now.Add(-2 * time.Minute)
	rep := &agent.Report{
		Node: "skt-lab", Kernel: "6.12.0", Mode: "observe", CountersOnly: true, Namespaces: 9, Updated: now.Add(-5 * time.Second),
		Symptoms: []agent.Symptom{
			{Detector: agent.DetListenQueue, Scope: agent.ScopeNetns, Pod: "skt-bench-s1/server", Active: true, Since: &since,
				LastAbove: now, Rates: map[string]float64{agent.CtrListenOverflows: 540, agent.CtrListenDrops: 540}},
			{Detector: agent.DetSoftnet, Scope: agent.ScopeNode, LastAbove: now.Add(-3 * time.Minute),
				Rates: map[string]float64{agent.CtrSoftnetDropped: 0, agent.CtrTimeSqueeze: 0}},
		},
		Recommendations: []agent.Recommendation{{Detector: agent.DetListenQueue, Tier: "A", Backend: "sysctl",
			Key: agent.KeySomaxconn, Scope: agent.ScopeNetns, Pod: "skt-bench-s1/server", From: "128", To: "4096",
			Reason: "listen queue overflows 540/s, drops 540/s"}},
	}
	var b strings.Builder
	err := Render(&b, []NodeResult{{Node: "skt-lab", Report: rep}, {Node: "n2", Err: errors.New("boom")}}, now)
	if err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, s := range []string{
		"observe (counters)", "1 active", "5s ago", "n2", "error: boom",
		"listen-queue", "pod skt-bench-s1/server", "active 2m", "ListenOverflows 540",
		"cleared, last 3m ago",
		"sysctl:net.core.somaxconn", "128 → 4096",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q in:\n%s", s, out)
		}
	}
}
