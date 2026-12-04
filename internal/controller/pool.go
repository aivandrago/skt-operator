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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

const (
	// PolicyLabel on a TuningExperiment names its policy.
	PolicyLabel = "skt.hypersurgery.dev/policy"
	// ExperimentFinalizer makes the controller take an experiment's values out of every NodeTuningState
	// before the experiment goes; the agents then restore the originals (SPEC §12.10).
	ExperimentFinalizer = "skt.hypersurgery.dev/experiment"

	backendSysctl = "sysctl"
	scopeNetns    = "netns"
)

// v1Detectors are the detectors the agent has (D1–D6); a policy without `detectors` acts on all of them.
var v1Detectors = []string{"listen-queue", "conntrack", "softnet", "ephemeral-ports", "socket-memory", "retransmits"}

// member is one node of a pool with its NodeTuningState (nil if the agent has not created it yet).
type member struct {
	Node  corev1.Node
	State *sktv1alpha1.NodeTuningState
}

func (m member) ready() bool {
	for _, c := range m.Node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func (m member) symptom(detector string) bool {
	if m.State == nil {
		return false
	}
	for _, s := range m.State.Status.Symptoms {
		if s.Detector == detector && s.Active {
			return true
		}
	}
	return false
}

// pool lists the nodes a policy selects, sorted by name, with their NodeTuningStates.
func pool(ctx context.Context, c client.Client, p *sktv1alpha1.TuningPolicy) ([]member, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.NodeSelector)
	if err != nil {
		return nil, fmt.Errorf("nodeSelector: %w", err)
	}
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, err
	}
	out := make([]member, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		m := member{Node: n}
		nts := &sktv1alpha1.NodeTuningState{}
		err := c.Get(ctx, types.NamespacedName{Name: n.Name}, nts)
		switch {
		case err == nil:
			m.State = nts
		case !apierrors.IsNotFound(err):
			return nil, err
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b member) int { return strings.Compare(a.Node.Name, b.Node.Name) })
	return out, nil
}

func detectorsOf(p *sktv1alpha1.TuningPolicy) []string {
	if len(p.Spec.Detectors) == 0 {
		return v1Detectors
	}
	return p.Spec.Detectors
}

// allowed reports whether the policy's allow-list names backend:key (a plain key means sysctl).
func allowed(p *sktv1alpha1.TuningPolicy, backend, key string) bool {
	for _, a := range p.Spec.Allow {
		b, k, ok := strings.Cut(a, ":")
		if !ok {
			b, k = backendSysctl, a
		}
		if b == backend && k == key {
			return true
		}
	}
	return false
}

// clamp applies the policy's bounds to a single-number value; other values pass unchanged.
func clamp(p *sktv1alpha1.TuningPolicy, backend, key, value string) string {
	b, ok := p.Spec.Bounds[backend+":"+key]
	if !ok {
		b, ok = p.Spec.Bounds[key]
	}
	v, err := strconv.ParseInt(value, 10, 64)
	if !ok || err != nil {
		return value
	}
	if b.Max != nil && v > *b.Max {
		v = *b.Max
	}
	if b.Min != nil && v < *b.Min {
		v = *b.Min
	}
	return strconv.FormatInt(v, 10)
}

// settingsFor turns an experiment's parameters into NodeTuningState settings.
func settingsFor(e *sktv1alpha1.TuningExperiment, p *sktv1alpha1.TuningPolicy) []sktv1alpha1.ParameterSetting {
	out := make([]sktv1alpha1.ParameterSetting, 0, len(e.Spec.Parameters))
	for _, x := range e.Spec.Parameters {
		s := sktv1alpha1.ParameterSetting{Backend: x.Backend, Key: x.Key, Value: x.To, Scope: sktv1alpha1.ScopeNode,
			Experiment: e.Name}
		if s.Backend == "" {
			s.Backend = backendSysctl
		}
		if x.Scope == sktv1alpha1.ScopePod {
			s.Scope = sktv1alpha1.ScopePod
			s.PodSelector = p.Spec.PodSelector.DeepCopy()
		}
		out = append(out, s)
	}
	return out
}

// setParameters replaces the node's settings of one experiment with want (nil removes them).
// Settings of other experiments and hand-written ones stay.
func setParameters(ctx context.Context, c client.Client, node, experiment string,
	want []sktv1alpha1.ParameterSetting) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		nts := &sktv1alpha1.NodeTuningState{}
		if err := c.Get(ctx, types.NamespacedName{Name: node}, nts); err != nil {
			if apierrors.IsNotFound(err) && want == nil {
				return nil
			}
			return err
		}
		keep := slices.DeleteFunc(slices.Clone(nts.Spec.Parameters), func(s sktv1alpha1.ParameterSetting) bool {
			return s.Experiment == experiment
		})
		next := append(keep, want...)
		if equalSettings(next, nts.Spec.Parameters) {
			return nil
		}
		nts.Spec.Parameters = next
		return c.Update(ctx, nts)
	})
}

func equalSettings(a, b []sktv1alpha1.ParameterSetting) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].Value != b[i].Value || a[i].Scope != b[i].Scope ||
			a[i].Experiment != b[i].Experiment || a[i].Backend != b[i].Backend {
			return false
		}
	}
	return true
}

// heldBy reports how the node's agent handles an experiment's keys: every key held (applied), any key
// rejected or in conflict (with the reason), or none of them held any more (restored).
func heldBy(nts *sktv1alpha1.NodeTuningState, e *sktv1alpha1.TuningExperiment) (all, none bool, problem string) {
	if nts == nil {
		return false, true, ""
	}
	held := map[string]bool{}
	for _, a := range nts.Status.Applied {
		if a.Experiment == e.Name {
			held[a.Key] = true
		}
	}
	for _, x := range e.Spec.Parameters {
		for _, r := range nts.Status.Rejected {
			if r.Key == x.Key {
				return false, len(held) == 0, "rejected by the agent: " + r.Reason
			}
		}
		for _, cf := range nts.Status.Conflicts {
			if cf.Key == x.Key {
				return false, len(held) == 0, "conflict: " + cf.Owner + " " + cf.Detail
			}
		}
	}
	all = true
	for _, x := range e.Spec.Parameters {
		if !held[x.Key] {
			all = false
		}
	}
	return all, len(held) == 0, ""
}

// fresh reports whether the agent wrote its status after t (so it has seen a spec change made at t).
func fresh(nts *sktv1alpha1.NodeTuningState, t time.Time) bool {
	return nts != nil && nts.Status.LastSample != nil && !nts.Status.LastSample.Time.Before(t)
}

func names(ms []member) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Node.Name
	}
	return out
}
