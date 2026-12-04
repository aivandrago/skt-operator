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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

const (
	// Retry is how long a detector waits for a new experiment after one that did not improve (no churn).
	Retry = 24 * time.Hour
	// Settle is the pause after any experiment ends, so the agents' readings reflect the new values
	// before the next proposal.
	Settle = 10 * time.Minute
)

// TuningPolicyReconciler keeps a policy's pool status and proposes one experiment at a time.
type TuningPolicyReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Now      func() time.Time
	// Resync is how often a policy is re-read without a change (symptoms live in NodeTuningStates).
	Resync time.Duration
}

// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=tuningpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=tuningpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=tuningpolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=nodetuningstates,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile updates the pool status and, in canary or rollout mode, proposes an experiment for the
// strongest symptom when none is running.
func (r *TuningPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	p := &sktv1alpha1.TuningPolicy{}
	if err := r.Get(ctx, req.NamespacedName, p); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	members, err := pool(ctx, r.Client, p)
	if err != nil {
		return ctrl.Result{}, err
	}
	var exps sktv1alpha1.TuningExperimentList
	if err := r.List(ctx, &exps, client.MatchingLabels{PolicyLabel: p.Name}); err != nil {
		return ctrl.Result{}, err
	}
	active, last := r.experiments(exps.Items)

	st := sktv1alpha1.TuningPolicyStatus{ObservedGeneration: p.Generation, Nodes: int32(len(members)),
		Conditions: p.Status.Conditions}
	for _, m := range members {
		if m.State == nil || m.State.Status.LastSample == nil {
			st.NodesWithoutAgent++
		}
	}
	for _, d := range detectorsOf(p) {
		var n int32
		for _, m := range members {
			if m.symptom(d) {
				n++
			}
		}
		if n > 0 {
			st.Symptoms = append(st.Symptoms, sktv1alpha1.PoolSymptom{Detector: d, Nodes: n})
		}
	}
	if active != nil {
		st.ActiveExperiment = active.Name
	}
	if last != nil {
		st.LastVerdict = last.Status.Verdict
	}

	cond := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Observing",
		Message: fmt.Sprintf("%d node(s), %d with a symptom", len(members), len(st.Symptoms)), ObservedGeneration: p.Generation}
	settling := last != nil && r.now().Sub(ended(last)) < Settle
	if p.Spec.Mode != sktv1alpha1.ModeObserve && active == nil && settling {
		cond.Reason, cond.Message = "Settling", "waiting "+Settle.String()+" after "+last.Name
	}
	if p.Spec.Mode != sktv1alpha1.ModeObserve && active == nil && !settling {
		e, why := r.propose(p, members, exps.Items)
		switch {
		case e != nil:
			if err := controllerutil.SetControllerReference(p, e, r.Scheme); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.Create(ctx, e); err != nil && !apierrors.IsAlreadyExists(err) {
				return ctrl.Result{}, err
			}
			st.ActiveExperiment = e.Name
			log.Info("Created TuningExperiment", "name", e.Name, "hypothesis", e.Spec.Hypothesis)
			if r.Recorder != nil {
				r.Recorder.Eventf(p, e, "Normal", "Proposed", "Propose", "%s", e.Spec.Hypothesis)
			}
			cond.Reason, cond.Message = "Experimenting", e.Spec.Hypothesis
		case why != "":
			cond.Reason, cond.Message = "NothingToTry", why
		}
	} else if active != nil {
		cond.Reason, cond.Message = "Experimenting", active.Spec.Hypothesis
	}
	meta.SetStatusCondition(&st.Conditions, cond)

	if !equalStatus(p.Status, st) {
		p.Status = st
		if err := r.Status().Update(ctx, p); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: r.resync()}, nil
}

func (r *TuningPolicyReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *TuningPolicyReconciler) resync() time.Duration {
	if r.Resync > 0 {
		return r.Resync
	}
	return 30 * time.Second
}

func terminal(phase string) bool {
	return phase == sktv1alpha1.PhaseDone || phase == sktv1alpha1.PhaseRolledBack || phase == sktv1alpha1.PhaseInconclusive
}

// experiments returns the running experiment (one per pool) and the latest finished one.
func (r *TuningPolicyReconciler) experiments(items []sktv1alpha1.TuningExperiment) (active,
	last *sktv1alpha1.TuningExperiment) {
	for i := range items {
		e := &items[i]
		if !terminal(e.Status.Phase) && e.DeletionTimestamp.IsZero() {
			active = e
			continue
		}
		if last == nil || e.CreationTimestamp.After(last.CreationTimestamp.Time) {
			last = e
		}
	}
	return active, last
}

// propose builds the next experiment: the detector active on most nodes, its recommendations that the
// allow-list permits, each value the largest any node recommends (one ×2 step), clamped by bounds.
func (r *TuningPolicyReconciler) propose(p *sktv1alpha1.TuningPolicy, members []member,
	past []sktv1alpha1.TuningExperiment) (*sktv1alpha1.TuningExperiment, string) {
	if p.Spec.SLO == nil {
		return nil, "mode " + p.Spec.Mode + " needs slo"
	}
	type cand struct {
		detector string
		nodes    int
		params   map[string]sktv1alpha1.ExperimentParameter
	}
	var best *cand
	var skipped []string
	for _, d := range detectorsOf(p) {
		if r.recentlyTried(d, past) {
			skipped = append(skipped, d+" (tried in the last 24 h)")
			continue
		}
		c := cand{detector: d, params: map[string]sktv1alpha1.ExperimentParameter{}}
		for _, m := range members {
			if !m.symptom(d) {
				continue
			}
			c.nodes++
			for _, rec := range m.State.Status.Recommendations {
				if rec.Detector != d || rec.Backend != backendSysctl || !allowed(p, rec.Backend, rec.Key) ||
					stale(m.State, rec) {
					continue
				}
				scope := sktv1alpha1.ScopeNode
				if rec.Scope == scopeNetns {
					if p.Spec.PodSelector == nil {
						continue // a pod-namespace key needs podSelector; on the host it would change nothing
					}
					scope = sktv1alpha1.ScopePod
				}
				to := clamp(p, rec.Backend, rec.Key, rec.To)
				if to == rec.From {
					continue // the bound leaves no room
				}
				old, ok := c.params[rec.Key]
				if !ok || bigger(to, old.To) {
					c.params[rec.Key] = sktv1alpha1.ExperimentParameter{Backend: rec.Backend, Key: rec.Key, From: rec.From,
						To: to, Scope: scope}
				}
			}
		}
		if c.nodes > 0 && len(c.params) > 0 && (best == nil || c.nodes > best.nodes) {
			best = &c
		}
	}
	if best == nil {
		if len(skipped) > 0 {
			return nil, "waiting: " + strings.Join(skipped, ", ")
		}
		return nil, "no active symptom with an allowed parameter"
	}
	keys := make([]string, 0, len(best.params))
	for k := range best.params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	e := &sktv1alpha1.TuningExperiment{
		ObjectMeta: metav1.ObjectMeta{
			Name:   fmt.Sprintf("%s-%s-%d", p.Name, best.detector, r.now().Unix()),
			Labels: map[string]string{PolicyLabel: p.Name},
		},
		Spec: sktv1alpha1.TuningExperimentSpec{Policy: p.Name, Detector: best.detector},
	}
	var changes []string
	for _, k := range keys {
		x := best.params[k]
		e.Spec.Parameters = append(e.Spec.Parameters, x)
		changes = append(changes, fmt.Sprintf("%s %s -> %s", k, x.From, x.To))
	}
	e.Spec.Hypothesis = fmt.Sprintf("%s on %d of %d node(s); %s", best.detector, best.nodes, len(members),
		strings.Join(changes, ", "))
	return e, ""
}

func (r *TuningPolicyReconciler) recentlyTried(detector string, past []sktv1alpha1.TuningExperiment) bool {
	for _, e := range past {
		if e.Spec.Detector != detector || e.Status.Verdict == sktv1alpha1.VerdictImproved {
			continue
		}
		if r.now().Sub(e.CreationTimestamp.Time) < Retry {
			return true
		}
	}
	return false
}

// ended is when an experiment reached its final phase.
func ended(e *sktv1alpha1.TuningExperiment) time.Time {
	if c := meta.FindStatusCondition(e.Status.Conditions, "Progressing"); c != nil {
		return c.LastTransitionTime.Time
	}
	return e.CreationTimestamp.Time
}

// stale: the agent proposed the change from a value the node no longer has (it holds an experiment's value).
func stale(nts *sktv1alpha1.NodeTuningState, rec sktv1alpha1.Recommendation) bool {
	for _, a := range nts.Status.Applied {
		if a.Key == rec.Key && a.Value != rec.From {
			return true
		}
	}
	return false
}

// bigger compares two proposed values by their last number: the value itself, the max of
// "min default max" (tcp_rmem, tcp_mem) or the upper end of a port range; on a tie the first proposal stays. Words (bbr) are never bigger.
func bigger(a, b string) bool {
	last := func(s string) (uint64, error) {
		f := strings.Fields(s)
		if len(f) == 0 {
			return 0, strconv.ErrSyntax
		}
		return strconv.ParseUint(f[len(f)-1], 10, 64)
	}
	x, err1 := last(a)
	y, err2 := last(b)
	return err1 == nil && err2 == nil && x > y
}

func equalStatus(a, b sktv1alpha1.TuningPolicyStatus) bool {
	if a.ObservedGeneration != b.ObservedGeneration || a.Nodes != b.Nodes || a.NodesWithoutAgent != b.NodesWithoutAgent ||
		a.ActiveExperiment != b.ActiveExperiment || a.LastVerdict != b.LastVerdict ||
		!slices.Equal(a.Symptoms, b.Symptoms) || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason || x.Message != y.Message {
			return false
		}
	}
	return true
}

// SetupWithManager sets up the controller with the Manager.
func (r *TuningPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sktv1alpha1.TuningPolicy{}).
		Owns(&sktv1alpha1.TuningExperiment{}).
		Named("tuningpolicy").
		Complete(r)
}
