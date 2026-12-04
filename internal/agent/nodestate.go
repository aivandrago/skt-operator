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
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

const (
	// Finalizer makes the agent restore the snapshot before its NodeTuningState goes away (SPEC §8).
	Finalizer = "skt.hypersurgery.dev/restore"
	// DisabledAnnotation on a Node is the kill switch (SPEC §12.10).
	DisabledAnnotation = "skt.hypersurgery.dev/disabled"
)

// NodeState keeps the node's NodeTuningState in step: it applies spec.parameters with the Applier and
// writes everything the agent knows into status.
type NodeState struct {
	Client   client.Client
	Recorder record.EventRecorder
	Node     string
	Proc     string
	Agent    *Agent
	Applier  *Applier
	Pods     *NodePods
	Log      logr.Logger
}

// Run syncs every interval until ctx is done.
func (n *NodeState) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := n.Sync(ctx); err != nil {
			n.Log.Error(err, "Could not sync NodeTuningState", "node", n.Node)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sync runs one pass.
func (n *NodeState) Sync(ctx context.Context) error {
	var node corev1.Node
	if err := n.Client.Get(ctx, types.NamespacedName{Name: n.Node}, &node); err != nil {
		return fmt.Errorf("get Node: %w", err)
	}
	nts, err := n.getOrCreate(ctx, &node)
	if err != nil {
		return err
	}
	deleting := !nts.DeletionTimestamp.IsZero()
	killed := node.Annotations[DisabledAnnotation] == "true" || nts.Spec.Disabled

	live, byUID := n.podTargets()
	var desired []Desired
	if !deleting && !killed {
		desired = n.desired(nts.Spec.Parameters, byUID)
	}
	res := n.Applier.Reconcile(desired, live, BootID(n.Proc))
	for _, e := range res.Events {
		typ := corev1.EventTypeNormal
		if e.Warning {
			typ = corev1.EventTypeWarning
		}
		n.Recorder.Event(nts, typ, e.Reason, e.Message)
		n.Log.Info("Changed kernel parameter state", "reason", e.Reason, "message", e.Message)
	}

	if deleting {
		if len(n.Applier.Store.Entries) > 0 {
			return nil // restore is not complete yet: keep the finalizer, try again next pass
		}
		patch := client.MergeFrom(nts.DeepCopy())
		controllerutil.RemoveFinalizer(nts, Finalizer)
		return n.Client.Patch(ctx, nts, patch)
	}
	return n.writeStatus(ctx, nts.Generation, res, killed)
}

func (n *NodeState) getOrCreate(ctx context.Context, node *corev1.Node) (*sktv1alpha1.NodeTuningState, error) {
	nts := &sktv1alpha1.NodeTuningState{}
	err := n.Client.Get(ctx, types.NamespacedName{Name: n.Node}, nts)
	if apierrors.IsNotFound(err) {
		nts = &sktv1alpha1.NodeTuningState{ObjectMeta: metav1.ObjectMeta{
			Name:            n.Node,
			Finalizers:      []string{Finalizer},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID}},
		}}
		if err := n.Client.Create(ctx, nts); err != nil {
			return nil, fmt.Errorf("create NodeTuningState: %w", err)
		}
		n.Log.Info("Created NodeTuningState", "name", n.Node)
		return nts, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get NodeTuningState: %w", err)
	}
	if nts.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(nts, Finalizer) {
		patch := client.MergeFrom(nts.DeepCopy())
		controllerutil.AddFinalizer(nts, Finalizer)
		if err := n.Client.Patch(ctx, nts, patch); err != nil {
			return nil, fmt.Errorf("add finalizer: %w", err)
		}
	}
	return nts, nil
}

// podTargets maps every pod on the node with a known network namespace to a Target.
func (n *NodeState) podTargets() (map[string]Target, map[string]Target) {
	live := map[string]Target{}
	byUID := map[string]Target{}
	nss, err := ListNetns(n.Proc)
	if err != nil || n.Pods == nil {
		return live, byUID
	}
	for _, ns := range nss {
		if ns.Host || ns.PodUID == "" {
			continue
		}
		p, ok := n.Pods.Pod(ns.PodUID)
		if !ok {
			continue
		}
		t := Target{Name: "pod " + p.String(), PID: ns.PID, Netns: ns.Inode}
		live[t.ID()] = t
		byUID[ns.PodUID] = t
	}
	return live, byUID
}

func (n *NodeState) desired(params []sktv1alpha1.ParameterSetting, byUID map[string]Target) []Desired {
	var out []Desired
	for _, p := range params {
		backend := p.Backend
		if backend == "" {
			backend = BackendSysctl
		}
		base := Desired{Backend: backend, Key: p.Key, Value: p.Value, Experiment: p.Experiment}
		if p.Scope != sktv1alpha1.ScopePod {
			base.Target = TargetNode
			out = append(out, base)
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(p.PodSelector)
		if err != nil {
			continue // admission keeps invalid selectors out
		}
		for _, pod := range n.Pods.All() {
			t, ok := byUID[pod.UID]
			if !ok || (p.Namespace != "" && pod.Namespace != p.Namespace) || !sel.Matches(labels.Set(pod.Labels)) {
				continue
			}
			d := base
			d.Target = t
			out = append(out, d)
		}
	}
	return out
}

func (n *NodeState) writeStatus(ctx context.Context, generation int64, res Result, killed bool) error {
	rep := n.Agent.Report()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		nts := &sktv1alpha1.NodeTuningState{}
		if err := n.Client.Get(ctx, types.NamespacedName{Name: n.Node}, nts); err != nil {
			return err
		}
		st := &nts.Status
		st.ObservedGeneration = generation
		st.AgentVersion, st.Kernel, st.BTF = rep.AgentVersion, rep.Kernel, rep.BTF
		st.CNI = n.Applier.Owners.CNI
		now := metav1.Now()
		st.LastSample = &now
		st.Capabilities = st.Capabilities[:0]
		for _, c := range rep.Capabilities {
			st.Capabilities = append(st.Capabilities, sktv1alpha1.Capability{Backend: c.Backend, Key: c.Key,
				Scope: string(c.Scope), Exists: c.Exists, Value: c.Value, Owner: n.Applier.Owners.Owner(c.Key)})
		}
		st.Snapshot, st.Applied, st.Conflicts = nil, nil, nil
		for _, e := range n.Applier.Store.SortedEntries() {
			st.Snapshot = append(st.Snapshot, sktv1alpha1.SnapshotEntry{Backend: e.Backend, Key: e.Key, Target: e.Target,
				Original: e.Original, Taken: metav1.NewTime(e.Taken)})
			if e.Conflict != "" {
				st.Conflicts = append(st.Conflicts, sktv1alpha1.Conflict{Backend: e.Backend, Key: e.Key, Target: e.Target,
					Owner: e.Conflict, Detail: e.ConflictDetail, Since: metav1.NewTime(e.ConflictSince)})
				continue
			}
			st.Applied = append(st.Applied, sktv1alpha1.AppliedValue{Backend: e.Backend, Key: e.Key, Target: e.Target,
				Value: e.Applied, Experiment: e.Experiment, Since: metav1.NewTime(e.Since)})
		}
		st.Rejected = nil
		for _, r := range res.Rejected {
			st.Rejected = append(st.Rejected, sktv1alpha1.RejectedSetting{Key: r.Key, Reason: r.Target + ": " + r.Reason})
		}
		st.Symptoms, st.Recommendations = nil, nil
		for _, s := range rep.Symptoms {
			ss := sktv1alpha1.SymptomStatus{Detector: s.Detector, Scope: string(s.Scope), Pod: s.Pod, Active: s.Active}
			if s.Since != nil {
				t := metav1.NewTime(*s.Since)
				ss.Since = &t
			}
			st.Symptoms = append(st.Symptoms, ss)
		}
		for _, r := range rep.Recommendations {
			st.Recommendations = append(st.Recommendations, sktv1alpha1.Recommendation{Detector: r.Detector,
				Backend: r.Backend, Key: r.Key, Scope: string(r.Scope), Pod: r.Pod, From: r.From, To: r.To, Reason: r.Reason})
		}
		setConditions(st, generation, res, killed)
		return n.Client.Status().Update(ctx, nts)
	})
}

func setConditions(st *sktv1alpha1.NodeTuningStateStatus, gen int64, res Result, killed bool) {
	applied := metav1.Condition{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AllHeld",
		Message: fmt.Sprintf("%d value(s) held", len(st.Applied)), ObservedGeneration: gen}
	switch {
	case killed:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionFalse, "Disabled",
			"kill switch: snapshot restored, nothing written"
	case len(res.Rejected) > 0 || len(st.Conflicts) > 0:
		applied.Status, applied.Reason = metav1.ConditionFalse, "NotAllHeld"
		applied.Message = fmt.Sprintf("%d held, %d rejected, %d in conflict", len(st.Applied), len(res.Rejected),
			len(st.Conflicts))
	}
	meta.SetStatusCondition(&st.Conditions, applied)
	degraded := metav1.Condition{Type: "Degraded", Status: metav1.ConditionFalse, Reason: "OK", ObservedGeneration: gen}
	if len(res.Rejected) > 0 || len(st.Conflicts) > 0 {
		degraded.Status, degraded.Reason = metav1.ConditionTrue, "RejectedOrConflict"
		degraded.Message = applied.Message
	}
	meta.SetStatusCondition(&st.Conditions, degraded)
}
