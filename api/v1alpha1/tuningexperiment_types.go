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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Experiment phases (SPEC §9.2). WaitingForWindow comes with disruptive keys (M7).
const (
	PhaseProposed         = "Proposed"
	PhaseAwaitingApproval = "AwaitingApproval"
	PhaseCanary           = "Canary"
	PhaseEvaluating       = "Evaluating"
	PhaseAwaitingRollout  = "AwaitingRollout"
	PhaseRollingOut       = "RollingOut"
	PhaseDone             = "Done"
	PhaseRolledBack       = "RolledBack"
	PhaseInconclusive     = "Inconclusive"
)

// Verdicts (measurement.md §2).
const (
	VerdictImproved     = "improved"
	VerdictNeutral      = "neutral"
	VerdictRegressed    = "regressed"
	VerdictInconclusive = "inconclusive"
)

// ExperimentParameter is one value the experiment changes.
type ExperimentParameter struct {
	// +kubebuilder:validation:Enum=sysctl
	// +kubebuilder:default=sysctl
	// +optional
	Backend string `json:"backend,omitempty"`
	// +kubebuilder:validation:MaxLength=128
	Key string `json:"key"`
	// from is the value the agent saw when it proposed the change (informational; the agent keeps the real
	// original per node).
	// +optional
	From string `json:"from,omitempty"`
	// +kubebuilder:validation:MinLength=1
	To string `json:"to"`
	// +kubebuilder:validation:Enum=node;pod
	// +kubebuilder:default=node
	// +optional
	Scope string `json:"scope,omitempty"`
}

// TuningExperimentSpec is one change set for one pool. The controller writes it; people approve it.
type TuningExperimentSpec struct {
	// policy that owns the experiment.
	Policy string `json:"policy"`
	// detector whose symptom the change addresses: one detector's parameter group per experiment.
	Detector string `json:"detector"`
	// hypothesis in words, e.g. "ListenOverflows on 3 nodes; somaxconn 4096 -> 8192".
	// +optional
	Hypothesis string `json:"hypothesis,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	Parameters []ExperimentParameter `json:"parameters"`
	// approved starts the canary (approval: manual).
	// +optional
	Approved bool `json:"approved,omitempty"`
	// rolloutApproved starts the rollout after "improved" (approval: manual, mode: rollout).
	// +optional
	RolloutApproved bool `json:"rolloutApproved,omitempty"`
	// abort restores every node and ends the experiment as RolledBack.
	// +optional
	Abort bool `json:"abort,omitempty"`
}

// Comparison is canary against control for one metric.
type Comparison struct {
	Metric string `json:"metric"`
	// +optional
	Control string `json:"control,omitempty"`
	// +optional
	Canary string `json:"canary,omitempty"`
	// delta of canary against control, e.g. "-17.5%" or "+0.20pp".
	// +optional
	Delta string `json:"delta,omitempty"`
	// ci95 of the delta, e.g. "[-21.0%, -13.9%]".
	// +optional
	CI95 string `json:"ci95,omitempty"`
	// +optional
	Samples int32 `json:"samples,omitempty"`
}

// SymptomChange is the canary's symptom rate before and during the experiment.
type SymptomChange struct {
	Metric string `json:"metric"`
	// +optional
	Before string `json:"before,omitempty"`
	// +optional
	After string `json:"after,omitempty"`
}

// RollbackStatus records a guard-rail rollback.
type RollbackStatus struct {
	Reason      string      `json:"reason"`
	TriggeredAt metav1.Time `json:"triggeredAt"`
	// restoredAt: every affected node's agent reported the originals back (NodeTuningState status).
	// +optional
	RestoredAt *metav1.Time `json:"restoredAt,omitempty"`
	// seconds from trigger to restored; the target is ≤ 60 (SPEC §12.8).
	// +optional
	Seconds string `json:"seconds,omitempty"`
}

// TuningExperimentStatus is written by the controller.
type TuningExperimentStatus struct {
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	CanaryNodes []string `json:"canaryNodes,omitempty"`
	// +optional
	ControlNodes []string `json:"controlNodes,omitempty"`
	// appliedAt: the canary agents reported every value held.
	// +optional
	AppliedAt *metav1.Time `json:"appliedAt,omitempty"`
	// +optional
	WindowStart *metav1.Time `json:"windowStart,omitempty"`
	// +optional
	WindowEnd *metav1.Time `json:"windowEnd,omitempty"`
	// lastCheck of the guard rails.
	// +optional
	LastCheck *metav1.Time `json:"lastCheck,omitempty"`
	// badWindows in a row, for the rollback trigger.
	// +optional
	BadWindows int32 `json:"badWindows,omitempty"`
	// +optional
	Symptom *SymptomChange `json:"symptom,omitempty"`
	// +optional
	SLO []Comparison `json:"slo,omitempty"`
	// +optional
	Verdict string `json:"verdict,omitempty"`
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Rollback *RollbackStatus `json:"rollback,omitempty"`
	// rolledOutNodes hold the values after the rollout.
	// +optional
	RolledOutNodes []string `json:"rolledOutNodes,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=tx
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=".spec.policy"
// +kubebuilder:printcolumn:name="Detector",type=string,JSONPath=".spec.detector"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Verdict",type=string,JSONPath=".status.verdict"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// TuningExperiment is one measured change: canary against control, a verdict, rollout or rollback.
type TuningExperiment struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of TuningExperiment
	// +required
	Spec TuningExperimentSpec `json:"spec"`

	// status defines the observed state of TuningExperiment
	// +optional
	Status TuningExperimentStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// TuningExperimentList contains a list of TuningExperiment
type TuningExperimentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []TuningExperiment `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &TuningExperiment{}, &TuningExperimentList{})
		return nil
	})
}
