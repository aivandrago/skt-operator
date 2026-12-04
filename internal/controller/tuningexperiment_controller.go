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
	"math"
	"slices"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
	"hypersurgery.dev/skt-operator/internal/prom"
	"hypersurgery.dev/skt-operator/internal/verdict"
)

const (
	// ApplyTimeout: the canary agents must report the values held within this time.
	ApplyTimeout = 5 * time.Minute
	// restorePoll is how often a rollback checks that the agents restored the originals.
	restorePoll = 2 * time.Second
	// maxExtend: an inconclusive canary is observed up to this many times canary.minDuration.
	maxExtend = 3
	// symptomWindow: the canary's symptom rate before the change is the mean over this window.
	symptomWindow = 15 * time.Minute
)

// TuningExperimentReconciler drives an experiment through its phases (SPEC §9.2).
type TuningExperimentReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Now      func() time.Time
	// NewQuerier returns the Prometheus client for a URL; tests return a fake.
	NewQuerier func(url string) prom.Querier
}

// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=tuningexperiments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=tuningexperiments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=tuningexperiments/finalizers,verbs=update
// +kubebuilder:rbac:groups=skt.hypersurgery.dev,resources=nodetuningstates,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves the experiment one step.
func (r *TuningExperimentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	e := &sktv1alpha1.TuningExperiment{}
	if err := r.Get(ctx, req.NamespacedName, e); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !e.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, e)
	}
	if !controllerutil.ContainsFinalizer(e, ExperimentFinalizer) {
		patch := client.MergeFrom(e.DeepCopy())
		controllerutil.AddFinalizer(e, ExperimentFinalizer)
		if err := r.Patch(ctx, e, patch); err != nil {
			return ctrl.Result{}, err
		}
	}
	p := &sktv1alpha1.TuningPolicy{}
	if err := r.Get(ctx, types.NamespacedName{Name: e.Spec.Policy}, p); err != nil {
		if apierrors.IsNotFound(err) && !terminal(e.Status.Phase) {
			return r.rollback(ctx, e, RollbackPolicyDeleted, "policy deleted")
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if e.Spec.Abort && !terminal(e.Status.Phase) {
		return r.rollback(ctx, e, RollbackAbort, "aborted by a person (spec.abort)")
	}
	switch e.Status.Phase {
	case "", sktv1alpha1.PhaseProposed:
		next := sktv1alpha1.PhaseAwaitingApproval
		if p.Spec.Approval == sktv1alpha1.ApprovalAuto {
			next = sktv1alpha1.PhaseCanary
		}
		return r.setPhase(ctx, e, next, "Proposed", e.Spec.Hypothesis)
	case sktv1alpha1.PhaseAwaitingApproval:
		if e.Spec.Approved || p.Spec.Approval == sktv1alpha1.ApprovalAuto {
			return r.setPhase(ctx, e, sktv1alpha1.PhaseCanary, "Approved", "canary starts")
		}
		return ctrl.Result{}, nil // a spec change wakes us
	case sktv1alpha1.PhaseCanary:
		return r.canary(ctx, e, p)
	case sktv1alpha1.PhaseEvaluating:
		return r.evaluate(ctx, e, p)
	case sktv1alpha1.PhaseAwaitingRollout:
		if e.Spec.RolloutApproved || p.Spec.Approval == sktv1alpha1.ApprovalAuto {
			return r.setPhase(ctx, e, sktv1alpha1.PhaseRollingOut, "RolloutApproved", "rollout starts")
		}
		return ctrl.Result{}, nil
	case sktv1alpha1.PhaseRollingOut:
		return r.rollout(ctx, e, p)
	case sktv1alpha1.PhaseRolledBack:
		return r.confirmRestored(ctx, e)
	}
	return ctrl.Result{}, nil
}

func (r *TuningExperimentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func window(p *sktv1alpha1.TuningPolicy) time.Duration {
	if p.Spec.Rollback.Window.Duration > 0 {
		return p.Spec.Rollback.Window.Duration
	}
	return 30 * time.Second
}

func (r *TuningExperimentReconciler) event(e *sktv1alpha1.TuningExperiment, warning bool, reason, note string) {
	typ := "Normal"
	if warning {
		typ = "Warning"
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(e, nil, typ, reason, reason, "%s", note)
	}
}

func (r *TuningExperimentReconciler) updateStatus(ctx context.Context, e *sktv1alpha1.TuningExperiment) error {
	return r.Status().Update(ctx, e)
}

func (r *TuningExperimentReconciler) setPhase(ctx context.Context, e *sktv1alpha1.TuningExperiment, phase, reason,
	note string) (ctrl.Result, error) {
	e.Status.Phase = phase
	meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{Type: "Progressing", Status: metav1.ConditionTrue,
		Reason: reason, Message: note, ObservedGeneration: e.Generation})
	if err := r.updateStatus(ctx, e); err != nil {
		return ctrl.Result{}, err
	}
	r.event(e, false, reason, note)
	logf.FromContext(ctx).Info("Moved TuningExperiment to a new phase", "name", e.Name, "phase", phase,
		"reason", reason)
	return ctrl.Result{RequeueAfter: restorePoll}, nil
}

// canary picks the canary and control nodes, writes the values, waits for the agents, and runs the guard
// rails every window until canary.minDuration has passed.
func (r *TuningExperimentReconciler) canary(ctx context.Context, e *sktv1alpha1.TuningExperiment,
	p *sktv1alpha1.TuningPolicy) (ctrl.Result, error) {
	members, err := pool(ctx, r.Client, p)
	if err != nil {
		return ctrl.Result{}, err
	}
	byName := map[string]member{}
	for _, m := range members {
		byName[m.Node.Name] = m
	}
	now := r.now()

	if len(e.Status.CanaryNodes) == 0 {
		canary, control := pickCanary(p, e.Spec.Detector, members)
		if len(control) == 0 {
			e.Status.Verdict, e.Status.Reason = sktv1alpha1.VerdictInconclusive,
				"the pool needs at least 2 Ready nodes with an agent: canary and control"
			return r.setPhase(ctx, e, sktv1alpha1.PhaseInconclusive, "NoControl", e.Status.Reason)
		}
		e.Status.CanaryNodes, e.Status.ControlNodes = canary, control
		if before, ok := r.symptomRate(ctx, p, e.Spec.Detector, canary, now.Add(-symptomWindow), now); ok {
			e.Status.Symptom = &sktv1alpha1.SymptomChange{Metric: e.Spec.Detector + "_events_per_s",
				Before: fmtFloat(before)}
		}
		for _, n := range canary {
			if err := setParameters(ctx, r.Client, n, e.Name, settingsFor(e, p)); err != nil {
				return ctrl.Result{}, err
			}
		}
		t := metav1.NewTime(now)
		e.Status.WindowStart = &t // until the agents confirm; reset at AppliedAt
		if err := r.updateStatus(ctx, e); err != nil {
			return ctrl.Result{}, err
		}
		r.event(e, false, "CanaryStarted", fmt.Sprintf("canary %v, control %v", canary, control))
		return ctrl.Result{RequeueAfter: restorePoll}, nil
	}

	// waiting for the agents to hold the values
	if e.Status.AppliedAt == nil {
		all := true
		for _, n := range e.Status.CanaryNodes {
			held, _, problem := heldBy(byName[n].State, e)
			if problem != "" {
				return r.rollback(ctx, e, RollbackAgent, n+": "+problem)
			}
			all = all && held
		}
		if !all {
			if now.Sub(e.Status.WindowStart.Time) > ApplyTimeout {
				return r.rollback(ctx, e, RollbackApplyTimeout, "the canary agents did not apply the values within "+ApplyTimeout.String())
			}
			return ctrl.Result{RequeueAfter: restorePoll}, nil
		}
		t := metav1.NewTime(now)
		e.Status.AppliedAt, e.Status.WindowStart = &t, &t
		if err := r.updateStatus(ctx, e); err != nil {
			return ctrl.Result{}, err
		}
		r.event(e, false, "CanaryApplied", "the canary agents hold the values; observing")
		return ctrl.Result{RequeueAfter: window(p)}, nil
	}

	if res, done, err := r.guard(ctx, e, p, byName, e.Status.CanaryNodes, e.Status.ControlNodes); done || err != nil {
		return res, err
	}
	if now.Sub(e.Status.WindowStart.Time) >= minDuration(p) {
		return r.setPhase(ctx, e, sktv1alpha1.PhaseEvaluating, "WindowComplete", "canary.minDuration reached")
	}
	return ctrl.Result{RequeueAfter: window(p)}, nil
}

func minDuration(p *sktv1alpha1.TuningPolicy) time.Duration {
	if p.Spec.Canary.MinDuration.Duration > 0 {
		return p.Spec.Canary.MinDuration.Duration
	}
	return time.Hour
}

// pickCanary: Ready nodes with an agent; symptomatic nodes first (the change must have something to fix);
// canary size = canary.nodes, or percent of the pool, never more than max(1, 10%) (SPEC §12.9).
func pickCanary(p *sktv1alpha1.TuningPolicy, detector string, members []member) (canary, control []string) {
	var ready []member
	for _, m := range members {
		if m.ready() && m.State != nil && m.State.Status.LastSample != nil &&
			!m.State.Spec.Disabled && m.Node.Annotations["skt.hypersurgery.dev/disabled"] != "true" {
			ready = append(ready, m)
		}
	}
	if len(ready) < 2 {
		return names(ready), nil
	}
	slices.SortStableFunc(ready, func(a, b member) int {
		sa, sb := a.symptom(detector), b.symptom(detector)
		switch {
		case sa && !sb:
			return -1
		case sb && !sa:
			return 1
		}
		return 0
	})
	limit := max(1, len(ready)/10)
	n := int(p.Spec.Canary.Nodes)
	if p.Spec.Canary.Percent > 0 {
		n = len(ready) * int(p.Spec.Canary.Percent) / 100
	}
	n = min(max(n, 1), limit, len(ready)-1)
	return names(ready[:n]), names(ready[n:])
}

// guard runs one guard-rail check (measurement.md §3). done = the experiment was rolled back.
func (r *TuningExperimentReconciler) guard(ctx context.Context, e *sktv1alpha1.TuningExperiment,
	p *sktv1alpha1.TuningPolicy, byName map[string]member, changed, control []string) (ctrl.Result, bool, error) {
	now := r.now()
	if e.Status.LastCheck != nil && now.Sub(e.Status.LastCheck.Time) < window(p)-time.Second {
		return ctrl.Result{RequeueAfter: window(p) - now.Sub(e.Status.LastCheck.Time)}, true, nil
	}
	for _, n := range changed {
		m, ok := byName[n]
		if !ok {
			continue // left the pool; its NodeTuningState is cleaned up at the end
		}
		if !m.ready() {
			res, err := r.rollback(ctx, e, RollbackNodeNotReady, n+" is NotReady")
			return res, true, err
		}
		if _, _, problem := heldBy(m.State, e); problem != "" {
			res, err := r.rollback(ctx, e, RollbackAgent, n+": "+problem)
			return res, true, err
		}
		for _, d := range v1Detectors {
			if d == e.Spec.Detector || !m.symptom(d) {
				continue
			}
			if !anySymptom(byName, control, d) {
				res, err := r.rollback(ctx, e, RollbackNewSymptom, fmt.Sprintf("new kernel drops on %s: %s active there, not on control", n, d))
				return res, true, err
			}
		}
	}
	bad, why, err := r.sloWindow(ctx, p, changed, control, now)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Could not read SLO metrics", "experiment", e.Name)
		why = "SLO metrics unavailable: " + err.Error()
	}
	t := metav1.NewTime(now)
	e.Status.LastCheck = &t
	if bad {
		e.Status.BadWindows++
		e.Status.Reason = why
	} else {
		e.Status.BadWindows = 0
	}
	limit := p.Spec.Rollback.ConsecutiveWindows
	if limit <= 0 {
		limit = 3
	}
	if e.Status.BadWindows >= limit {
		res, err := r.rollback(ctx, e, RollbackSLO, fmt.Sprintf("%s for %d windows in a row", why, e.Status.BadWindows))
		return res, true, err
	}
	if err := r.updateStatus(ctx, e); err != nil {
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, false, nil
}

func anySymptom(byName map[string]member, nodes []string, detector string) bool {
	for _, n := range nodes {
		if byName[n].symptom(detector) {
			return true
		}
	}
	return false
}

func (r *TuningExperimentReconciler) querier(p *sktv1alpha1.TuningPolicy) prom.Querier {
	if r.NewQuerier != nil {
		return r.NewQuerier(p.Spec.SLO.Prometheus.URL)
	}
	return &prom.Client{URL: p.Spec.SLO.Prometheus.URL}
}

func maxErr(p *sktv1alpha1.TuningPolicy) float64 {
	if p.Spec.SLO.Errors == nil {
		return math.Inf(1)
	}
	v, err := strconv.ParseFloat(p.Spec.SLO.Errors.MaxIncreasePP, 64)
	if err != nil || p.Spec.SLO.Errors.MaxIncreasePP == "" {
		v = 0.5
	}
	return v / 100
}

func maxRegression(p *sktv1alpha1.TuningPolicy) float64 {
	v := p.Spec.SLO.Latency.MaxRegressionPercent
	if v <= 0 {
		v = 10
	}
	return float64(v) / 100
}

// sloWindow compares the latest latency and error ratio of the changed nodes with control.
func (r *TuningExperimentReconciler) sloWindow(ctx context.Context, p *sktv1alpha1.TuningPolicy, changed,
	control []string, now time.Time) (bool, string, error) {
	if p.Spec.SLO == nil || len(control) == 0 {
		return false, "", nil
	}
	q := r.querier(p)
	lat, err := q.Instant(ctx, p.Spec.SLO.Latency.Query, now)
	if err != nil {
		return false, "", err
	}
	ce, ke := math.NaN(), math.NaN()
	if p.Spec.SLO.Errors != nil {
		errs, err := q.Instant(ctx, p.Spec.SLO.Errors.Query, now)
		if err != nil {
			return false, "", err
		}
		ce, ke = prom.MeanAt(errs, changed), prom.MeanAt(errs, control)
	}
	bad, why := verdict.GuardWindow(prom.MeanAt(lat, changed), prom.MeanAt(lat, control), ce, ke, maxRegression(p),
		maxErr(p))
	return bad, why, nil
}

// symptomRate is the mean events/s of a detector on the nodes over [from, to], from the agents' metrics.
func (r *TuningExperimentReconciler) symptomRate(ctx context.Context, p *sktv1alpha1.TuningPolicy, detector string,
	nodes []string, from, to time.Time) (float64, bool) {
	if p.Spec.SLO == nil {
		return 0, false
	}
	d := to.Sub(from).Round(time.Second)
	d = max(d, time.Minute)
	q := fmt.Sprintf(`sum by (node) (avg_over_time(hs_skt_symptom_rate{detector=%q}[%ds]))`, detector, int(d.Seconds()))
	v, err := r.querier(p).Instant(ctx, q, to)
	if err != nil {
		return 0, false
	}
	var sum float64
	for _, n := range nodes {
		if x, ok := v[n]; ok && !math.IsNaN(x) {
			sum += x
		}
	}
	return sum / float64(max(len(nodes), 1)), true
}

// evaluate computes the verdict over the canary window (restart-safe: everything comes from Prometheus).
func (r *TuningExperimentReconciler) evaluate(ctx context.Context, e *sktv1alpha1.TuningExperiment,
	p *sktv1alpha1.TuningPolicy) (ctrl.Result, error) {
	now := r.now()
	start := e.Status.WindowStart.Time
	step := window(p)
	q := r.querier(p)
	canary, control := e.Status.CanaryNodes, e.Status.ControlNodes

	lat, err := q.Range(ctx, p.Spec.SLO.Latency.Query, start, now, step)
	if err != nil {
		return ctrl.Result{RequeueAfter: step}, err
	}
	in := verdict.Input{Latency: verdict.Relative(prom.Mean(lat, canary), prom.Mean(lat, control)),
		SymptomBefore: -1, SymptomAfter: -1, EnoughRequests: true, MaxErrorIncrease: maxErr(p)}
	if p.Spec.SLO.Errors != nil {
		errs, err := q.Range(ctx, p.Spec.SLO.Errors.Query, start, now, step)
		if err != nil {
			return ctrl.Result{RequeueAfter: step}, err
		}
		in.Errors = verdict.Absolute(prom.Mean(errs, canary), prom.Mean(errs, control))
	}
	var served float64
	if p.Spec.SLO.Requests != nil && p.Spec.Canary.MinRequests > 0 {
		reqs, err := q.Range(ctx, p.Spec.SLO.Requests.Query, start, now, step)
		if err != nil {
			return ctrl.Result{RequeueAfter: step}, err
		}
		for _, n := range canary {
			for _, v := range reqs[n] {
				if !math.IsNaN(v) {
					served += v * step.Seconds()
				}
			}
		}
		in.EnoughRequests = served >= float64(p.Spec.Canary.MinRequests)
	}
	if e.Status.Symptom != nil {
		if b, err := strconv.ParseFloat(e.Status.Symptom.Before, 64); err == nil {
			if a, ok := r.symptomRate(ctx, p, e.Spec.Detector, canary, start, now); ok {
				in.SymptomBefore, in.SymptomAfter = b, a
				e.Status.Symptom.After = fmtFloat(a)
			}
		}
	}
	res := verdict.Decide(in)
	e.Status.SLO = []sktv1alpha1.Comparison{comparison("p99_latency_s", in.Latency, true)}
	if in.Errors.N > 0 {
		e.Status.SLO = append(e.Status.SLO, comparison("error_ratio", in.Errors, false))
	}
	t := metav1.NewTime(now)
	e.Status.WindowEnd = &t
	e.Status.Verdict, e.Status.Reason = res.Verdict, res.Reason
	if served > 0 {
		e.Status.Reason += fmt.Sprintf("; canary served %.0f requests", served)
	}

	switch res.Verdict {
	case verdict.Regressed:
		return r.rollback(ctx, e, RollbackVerdict, "verdict regressed: "+res.Reason)
	case verdict.Inconclusive:
		if now.Sub(start) < time.Duration(maxExtend)*minDuration(p) {
			e.Status.Verdict = ""
			e.Status.Phase = sktv1alpha1.PhaseCanary // observe longer
			if err := r.updateStatus(ctx, e); err != nil {
				return ctrl.Result{}, err
			}
			r.event(e, false, "Extended", "not enough data yet: "+res.Reason)
			return ctrl.Result{RequeueAfter: window(p)}, nil
		}
		if err := r.clear(ctx, e, canary); err != nil {
			return ctrl.Result{}, err
		}
		return r.setPhase(ctx, e, sktv1alpha1.PhaseInconclusive, "Inconclusive", res.Reason)
	case verdict.Improved:
		if p.Spec.Mode == sktv1alpha1.ModeRollout {
			next := sktv1alpha1.PhaseAwaitingRollout
			if p.Spec.Approval == sktv1alpha1.ApprovalAuto {
				next = sktv1alpha1.PhaseRollingOut
			}
			return r.setPhase(ctx, e, next, "Improved", res.Reason)
		}
	}
	// neutral, or improved in canary mode: back to the original, keep the pool uniform
	if err := r.clear(ctx, e, canary); err != nil {
		return ctrl.Result{}, err
	}
	return r.setPhase(ctx, e, sktv1alpha1.PhaseDone, "Verdict", res.Verdict+": "+res.Reason)
}

func comparison(name string, x verdict.Effect, relative bool) sktv1alpha1.Comparison {
	c := sktv1alpha1.Comparison{Metric: name, Control: fmtFloat(x.Control), Canary: fmtFloat(x.Canary),
		Samples: int32(x.N)}
	if relative {
		c.Delta = fmt.Sprintf("%+.1f%%", 100*x.Estimate)
		c.CI95 = fmt.Sprintf("[%+.1f%%, %+.1f%%]", 100*x.Low, 100*x.High)
	} else {
		c.Delta = fmt.Sprintf("%+.2fpp", 100*x.Estimate)
		c.CI95 = fmt.Sprintf("[%+.2fpp, %+.2fpp]", 100*x.Low, 100*x.High)
	}
	return c
}

func fmtFloat(f float64) string { return strconv.FormatFloat(f, 'g', 4, 64) }

// rollout adds the values to one more node per window, with the guard rails against the nodes not yet
// changed, until the whole pool holds them.
func (r *TuningExperimentReconciler) rollout(ctx context.Context, e *sktv1alpha1.TuningExperiment,
	p *sktv1alpha1.TuningPolicy) (ctrl.Result, error) {
	members, err := pool(ctx, r.Client, p)
	if err != nil {
		return ctrl.Result{}, err
	}
	byName := map[string]member{}
	for _, m := range members {
		byName[m.Node.Name] = m
	}
	changed := append(slices.Clone(e.Status.CanaryNodes), e.Status.RolledOutNodes...)
	for _, n := range changed {
		held, _, problem := heldBy(byName[n].State, e)
		if problem != "" {
			return r.rollback(ctx, e, RollbackAgent, n+": "+problem)
		}
		if !held {
			return ctrl.Result{RequeueAfter: restorePoll}, nil // the last node is still applying
		}
	}
	var rest []string
	for _, m := range members {
		if !slices.Contains(changed, m.Node.Name) && m.ready() && m.State != nil {
			rest = append(rest, m.Node.Name)
		}
	}
	if res, done, err := r.guard(ctx, e, p, byName, changed, rest); done || err != nil {
		return res, err
	}
	if len(rest) == 0 {
		return r.setPhase(ctx, e, sktv1alpha1.PhaseDone, "RolledOut",
			fmt.Sprintf("%d node(s) hold the values", len(changed)))
	}
	next := rest[0]
	if err := setParameters(ctx, r.Client, next, e.Name, settingsFor(e, p)); err != nil {
		return ctrl.Result{}, err
	}
	e.Status.RolledOutNodes = append(e.Status.RolledOutNodes, next)
	if err := r.updateStatus(ctx, e); err != nil {
		return ctrl.Result{}, err
	}
	r.event(e, false, "RolledOutNode", next)
	return ctrl.Result{RequeueAfter: window(p)}, nil
}

// affected are the nodes that may hold the experiment's values.
func affected(e *sktv1alpha1.TuningExperiment) []string {
	return append(slices.Clone(e.Status.CanaryNodes), e.Status.RolledOutNodes...)
}

func (r *TuningExperimentReconciler) clear(ctx context.Context, e *sktv1alpha1.TuningExperiment, nodes []string) error {
	for _, n := range nodes {
		if err := setParameters(ctx, r.Client, n, e.Name, nil); err != nil {
			return err
		}
	}
	return nil
}

// rollback takes the values out of every affected node at once; the agents restore the originals and the
// experiment ends as RolledBack. confirmRestored then waits for the agents to report it.
func (r *TuningExperimentReconciler) rollback(ctx context.Context, e *sktv1alpha1.TuningExperiment,
	class, reason string) (ctrl.Result, error) {
	if err := r.clear(ctx, e, affected(e)); err != nil {
		return ctrl.Result{}, err
	}
	now := metav1.NewTime(r.now())
	e.Status.Rollback = &sktv1alpha1.RollbackStatus{Reason: reason, TriggeredAt: now}
	if e.Status.Verdict == "" || e.Status.Verdict == sktv1alpha1.VerdictImproved {
		e.Status.Verdict = sktv1alpha1.VerdictRegressed
	}
	e.Status.Reason = reason
	e.Status.Phase = sktv1alpha1.PhaseRolledBack
	meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{Type: "Progressing", Status: metav1.ConditionFalse,
		Reason: "RolledBack", Message: reason, ObservedGeneration: e.Generation})
	if err := r.updateStatus(ctx, e); err != nil {
		return ctrl.Result{}, err
	}
	r.event(e, true, "RolledBack", reason)
	rollbacksTotal.WithLabelValues(class).Inc()
	logf.FromContext(ctx).Info("Rolled back TuningExperiment", "name", e.Name, "reason", reason,
		"nodes", affected(e))
	return ctrl.Result{RequeueAfter: restorePoll}, nil
}

// confirmRestored records when every affected agent reported the originals back (SPEC §12.8: ≤ 60 s).
func (r *TuningExperimentReconciler) confirmRestored(ctx context.Context, e *sktv1alpha1.TuningExperiment) (
	ctrl.Result, error) {
	rb := e.Status.Rollback
	if rb == nil || rb.RestoredAt != nil {
		return ctrl.Result{}, nil
	}
	for _, n := range affected(e) {
		nts := &sktv1alpha1.NodeTuningState{}
		if err := r.Get(ctx, types.NamespacedName{Name: n}, nts); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return ctrl.Result{}, err
		}
		_, none, _ := heldBy(nts, e)
		if !none || !fresh(nts, rb.TriggeredAt.Time) {
			return ctrl.Result{RequeueAfter: restorePoll}, nil
		}
	}
	now := metav1.NewTime(r.now())
	rb.RestoredAt = &now
	rb.Seconds = strconv.FormatFloat(now.Sub(rb.TriggeredAt.Time).Seconds(), 'f', 1, 64)
	if err := r.updateStatus(ctx, e); err != nil {
		return ctrl.Result{}, err
	}
	r.event(e, false, "Restored", fmt.Sprintf("originals back on %d node(s) %ss after the trigger", len(affected(e)),
		rb.Seconds))
	return ctrl.Result{}, nil
}

// finalize removes the experiment's values from every node before the object goes (policy deleted, or the
// experiment deleted by hand): the agents restore the originals.
func (r *TuningExperimentReconciler) finalize(ctx context.Context, e *sktv1alpha1.TuningExperiment) (ctrl.Result,
	error) {
	if !controllerutil.ContainsFinalizer(e, ExperimentFinalizer) {
		return ctrl.Result{}, nil
	}
	var all sktv1alpha1.NodeTuningStateList
	if err := r.List(ctx, &all); err != nil {
		return ctrl.Result{}, err
	}
	for _, nts := range all.Items {
		if slices.ContainsFunc(nts.Spec.Parameters, func(s sktv1alpha1.ParameterSetting) bool {
			return s.Experiment == e.Name
		}) {
			if err := setParameters(ctx, r.Client, nts.Name, e.Name, nil); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	patch := client.MergeFrom(e.DeepCopy())
	controllerutil.RemoveFinalizer(e, ExperimentFinalizer)
	return ctrl.Result{}, r.Patch(ctx, e, patch)
}

// SetupWithManager sets up the controller with the Manager.
func (r *TuningExperimentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sktv1alpha1.TuningExperiment{}).
		Named("tuningexperiment").
		Complete(r)
}
