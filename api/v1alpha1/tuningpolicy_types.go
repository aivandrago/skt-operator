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

// Policy modes (SPEC §9.1, §12.1).
const (
	ModeObserve = "observe" // detectors and recommendations only; nothing is written
	ModeCanary  = "canary"  // experiments run on canary nodes up to a verdict; never rolled out
	ModeRollout = "rollout" // an improved experiment may be rolled out to the pool
)

// Approval of an experiment.
const (
	ApprovalManual = "manual"
	ApprovalAuto   = "auto"
)

// Bound narrows the built-in safe range of one numeric key. It can never widen the agent's hard limits.
type Bound struct {
	// +optional
	Min *int64 `json:"min,omitempty"`
	// +optional
	Max *int64 `json:"max,omitempty"`
}

// CanarySpec says how large a canary is and how long it is observed.
type CanarySpec struct {
	// nodes in the canary group.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	Nodes int32 `json:"nodes,omitempty"`
	// percent of the pool instead of a node count; at most 10 (SPEC §12.9).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +optional
	Percent int32 `json:"percent,omitempty"`
	// minDuration before a verdict.
	// +kubebuilder:default="1h"
	// +optional
	MinDuration metav1.Duration `json:"minDuration,omitzero"`
	// minRequests on the canary before a verdict (needs slo.requests.query).
	// +kubebuilder:default=10000
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinRequests int64 `json:"minRequests,omitempty"`
}

// PrometheusSpec is where SLO metrics are read.
type PrometheusSpec struct {
	// url of the Prometheus HTTP API, e.g. http://prometheus.monitoring:9090.
	// +kubebuilder:validation:Pattern=`^https?://`
	URL string `json:"url"`
}

// LatencySLO is a latency query that returns one series per node, label `node`.
type LatencySLO struct {
	// query, PromQL, one sample per node (label node), in seconds.
	// +kubebuilder:validation:MinLength=1
	Query string `json:"query"`
	// maxRegressionPercent of canary over control that counts as a bad window.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxRegressionPercent int32 `json:"maxRegressionPercent,omitempty"`
}

// ErrorSLO is an error-ratio query (0..1) that returns one series per node.
type ErrorSLO struct {
	// +kubebuilder:validation:MinLength=1
	Query string `json:"query"`
	// maxIncreasePP: percentage points of error ratio the canary may add over control, as a decimal string.
	// +kubebuilder:default="0.5"
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +optional
	MaxIncreasePP string `json:"maxIncreasePP,omitempty"`
}

// RequestsSLO counts requests per second per node, for canary.minRequests.
type RequestsSLO struct {
	// +kubebuilder:validation:MinLength=1
	Query string `json:"query"`
}

// SLOSpec maps the customer's metrics to latency and errors (measurement.md §5).
type SLOSpec struct {
	Prometheus PrometheusSpec `json:"prometheus"`
	Latency    LatencySLO     `json:"latency"`
	// +optional
	Errors *ErrorSLO `json:"errors,omitempty"`
	// +optional
	Requests *RequestsSLO `json:"requests,omitempty"`
}

// RollbackSpec configures the guard rails (measurement.md §3).
type RollbackSpec struct {
	// consecutiveWindows of a bad SLO before rollback.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +optional
	ConsecutiveWindows int32 `json:"consecutiveWindows,omitempty"`
	// window between guard-rail checks.
	// +kubebuilder:default="30s"
	// +optional
	Window metav1.Duration `json:"window,omitzero"`
}

// Pod sysctl methods.
const (
	// PodSysctlsSetns: the agent enters the pod's network namespace and writes (mode B, works everywhere,
	// not visible in the pod spec).
	PodSysctlsSetns = "setns"
	// PodSysctlsWebhook: additionally, the mutating webhook puts rolled-out values into
	// securityContext.sysctls of new pods (mode A, visible in the pod spec, set before the app starts).
	PodSysctlsWebhook = "webhook"
)

// PodSysctlsSpec chooses mode A or B for pod-scope values.
type PodSysctlsSpec struct {
	// method: setns (default) or webhook. The webhook only adds values of rolled-out experiments (the same
	// on every node of the pool); a canary always uses setns, since a pod's node is unknown at admission.
	// +kubebuilder:validation:Enum=setns;webhook
	// +kubebuilder:default=setns
	// +optional
	Method string `json:"method,omitempty"`
	// kubeletAllowedUnsafe lists the unsafe sysctls the pool's kubelets allow (--allowed-unsafe-sysctls).
	// The webhook adds only safe sysctls and these: a pod with an unsafe sysctl its kubelet does not allow
	// fails with SysctlForbidden.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=128
	KubeletAllowedUnsafe []string `json:"kubeletAllowedUnsafe,omitempty"`
}

// TuningPolicySpec is one policy per node pool (SPEC §9.1). v1 covers the network stack and the sysctl backend.
// +kubebuilder:validation:XValidation:rule="self.mode == 'observe' || has(self.slo)",message="canary and rollout need slo: a change is judged by the SLO"
type TuningPolicySpec struct {
	// nodeSelector picks the pool.
	NodeSelector metav1.LabelSelector `json:"nodeSelector"`
	// podSelector picks the pods for pod-scope (network namespace) parameters.
	// +optional
	PodSelector *metav1.LabelSelector `json:"podSelector,omitempty"`
	// podSysctls: how pod-scope values reach the pods (SPEC §5, Q1).
	// +optional
	PodSysctls PodSysctlsSpec `json:"podSysctls,omitzero"`
	// mode: observe (default), canary or rollout.
	// +kubebuilder:validation:Enum=observe;canary;rollout
	// +kubebuilder:default=observe
	// +optional
	Mode string `json:"mode,omitempty"`
	// detectors to act on; empty = every v1 detector.
	// +optional
	// +listType=set
	Detectors []string `json:"detectors,omitempty"`
	// allow is the explicit allow-list of tier A parameters, `backend:key` or a plain sysctl key.
	// Anything else stays recommend-only.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=160
	// +kubebuilder:validation:items:XValidation:rule="!(self.replace('sysctl:', '') in ['kernel.panic', 'kernel.panic_on_oops', 'vm.panic_on_oom', 'vm.overcommit_memory', 'kernel.keys.root_maxkeys', 'kernel.keys.root_maxbytes', 'net.ipv4.ip_forward', 'net.ipv6.conf.all.forwarding', 'net.bridge.bridge-nf-call-iptables', 'net.ipv4.conf.all.rp_filter', 'net.ipv4.tcp_syncookies', 'kernel.kptr_restrict', 'kernel.dmesg_restrict', 'kernel.yama.ptrace_scope', 'kernel.unprivileged_bpf_disabled', 'net.core.bpf_jit_harden', 'kernel.randomize_va_space'])",message="tier C key: never managed by SKT (SPEC §7)"
	// +kubebuilder:validation:items:XValidation:rule="!self.matches('^(sysctl:)?net[.]ipv4[.]conf[.].+[.]rp_filter$')",message="tier C key: rp_filter is never managed by SKT (SPEC §7)"
	Allow []string `json:"allow,omitempty"`
	// bounds narrow the safe range of numeric keys (`backend:key` → min/max).
	// +optional
	Bounds map[string]Bound `json:"bounds,omitempty"`
	// +optional
	Canary CanarySpec `json:"canary,omitzero"`
	// slo is required for canary and rollout.
	// +optional
	SLO *SLOSpec `json:"slo,omitempty"`
	// +optional
	Rollback RollbackSpec `json:"rollback,omitzero"`
	// approval: manual (default) or auto. Manual: a person approves the canary and the rollout
	// (kubectl skt approve). Auto: the controller starts canaries and rolls out on "improved".
	// +kubebuilder:validation:Enum=manual;auto
	// +kubebuilder:default=manual
	// +optional
	Approval string `json:"approval,omitempty"`
}

// PoolSymptom counts the nodes of the pool where a detector is active.
type PoolSymptom struct {
	Detector string `json:"detector"`
	Nodes    int32  `json:"nodes"`
}

// TuningPolicyStatus is written by the controller.
type TuningPolicyStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// nodes in the pool.
	// +optional
	Nodes int32 `json:"nodes,omitempty"`
	// nodes whose agent has not reported (no NodeTuningState status yet).
	// +optional
	NodesWithoutAgent int32 `json:"nodesWithoutAgent,omitempty"`
	// +optional
	Symptoms []PoolSymptom `json:"symptoms,omitempty"`
	// activeExperiment is the one experiment running in this pool (SPEC §12.9).
	// +optional
	ActiveExperiment string `json:"activeExperiment,omitempty"`
	// +optional
	LastVerdict string `json:"lastVerdict,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=tp
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=".spec.mode"
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=".status.nodes"
// +kubebuilder:printcolumn:name="Experiment",type=string,JSONPath=".status.activeExperiment"
// +kubebuilder:printcolumn:name="Verdict",type=string,JSONPath=".status.lastVerdict"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// TuningPolicy says which nodes may be tuned, which parameters, and how a change is judged.
type TuningPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of TuningPolicy
	// +required
	Spec TuningPolicySpec `json:"spec"`

	// status defines the observed state of TuningPolicy
	// +optional
	Status TuningPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// TuningPolicyList contains a list of TuningPolicy
type TuningPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []TuningPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &TuningPolicy{}, &TuningPolicyList{})
		return nil
	})
}
