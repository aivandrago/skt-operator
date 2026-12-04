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
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

// RenderExperiments prints a table of experiments, newest first, with what each one waits for.
func RenderExperiments(w io.Writer, items []sktv1alpha1.TuningExperiment, now time.Time) error {
	p := &printer{w: w}
	if len(items) == 0 {
		p.f("No TuningExperiments. Policies in canary or rollout mode propose them when a symptom is active.\n")
		return p.err
	}
	items = slices.Clone(items)
	slices.SortFunc(items, func(a, b sktv1alpha1.TuningExperiment) int {
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	tp := &printer{w: tw}
	tp.f("NAME\tPOLICY\tPHASE\tVERDICT\tAGE\tNEXT\n")
	for _, e := range items {
		tp.f("%s\t%s\t%s\t%s\t%s\t%s\n", e.Name, e.Spec.Policy, dash(e.Status.Phase), dash(e.Status.Verdict),
			age(now, e.CreationTimestamp.Time), next(e))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if tp.err != nil {
		return tp.err
	}
	return p.err
}

// RenderExperiment prints one experiment in full.
func RenderExperiment(w io.Writer, e *sktv1alpha1.TuningExperiment) error {
	p := &printer{w: w}
	s := e.Status
	p.f("%s  (policy %s, detector %s)\n", e.Name, e.Spec.Policy, e.Spec.Detector)
	p.f("  hypothesis  %s\n", e.Spec.Hypothesis)
	for _, x := range e.Spec.Parameters {
		p.f("  change      %s:%s  %s -> %s  (scope %s)\n", dash(x.Backend), x.Key, dash(x.From), x.To, dash(x.Scope))
	}
	p.f("  phase       %s    verdict %s\n", dash(s.Phase), dash(s.Verdict))
	if len(s.CanaryNodes) > 0 {
		p.f("  canary      %s\n  control     %s\n", strings.Join(s.CanaryNodes, ", "), strings.Join(s.ControlNodes, ", "))
	}
	if len(s.RolledOutNodes) > 0 {
		p.f("  rolled out  %s\n", strings.Join(s.RolledOutNodes, ", "))
	}
	if s.Symptom != nil {
		p.f("  symptom     %s: before %s, after %s\n", s.Symptom.Metric, dash(s.Symptom.Before), dash(s.Symptom.After))
	}
	for _, c := range s.SLO {
		p.f("  %-11s control %s, canary %s, delta %s, 95%% CI %s (%d windows)\n", c.Metric, c.Control, c.Canary,
			c.Delta, c.CI95, c.Samples)
	}
	if s.Reason != "" {
		p.f("  reason      %s\n", s.Reason)
	}
	if rb := s.Rollback; rb != nil {
		restored := "not yet confirmed by the agents"
		if rb.RestoredAt != nil {
			restored = rb.Seconds + " s after the trigger"
		}
		p.f("  rollback    %s; originals restored %s\n", rb.Reason, restored)
	}
	if n := next(*e); n != "-" {
		p.f("  next        %s\n", n)
	}
	return p.err
}

func next(e sktv1alpha1.TuningExperiment) string {
	switch e.Status.Phase {
	case sktv1alpha1.PhaseAwaitingApproval:
		return "kubectl skt approve " + e.Name
	case sktv1alpha1.PhaseAwaitingRollout:
		return "kubectl skt approve --rollout " + e.Name
	case sktv1alpha1.PhaseCanary:
		if e.Status.AppliedAt == nil {
			return "waiting for the canary agents"
		}
		return "observing canary vs control"
	}
	return "-"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
