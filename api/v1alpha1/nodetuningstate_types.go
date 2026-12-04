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

// Scope values of a parameter setting.
const (
	// ScopeNode applies a parameter in the host's network namespace (node-global keys and the host copy of
	// per-namespace keys).
	ScopeNode = "node"
	// ScopePod applies a per-namespace key inside the network namespaces of selected pods (mode B: setns).
	ScopePod = "pod"
)

// ParameterSetting is one value the agent should hold on this node.
// Tier C keys (SPEC §7) are rejected here, at admission, and again by the agent.
// +kubebuilder:validation:XValidation:rule="!(self.key in ['kernel.panic', 'kernel.panic_on_oops', 'vm.panic_on_oom', 'vm.overcommit_memory', 'kernel.keys.root_maxkeys', 'kernel.keys.root_maxbytes', 'net.ipv4.ip_forward', 'net.ipv6.conf.all.forwarding', 'net.bridge.bridge-nf-call-iptables', 'net.ipv4.conf.all.rp_filter', 'net.ipv4.tcp_syncookies', 'kernel.kptr_restrict', 'kernel.dmesg_restrict', 'kernel.yama.ptrace_scope', 'kernel.unprivileged_bpf_disabled', 'net.core.bpf_jit_harden', 'kernel.randomize_va_space'])",message="tier C key: never managed by SKT (SPEC §7)"
// +kubebuilder:validation:XValidation:rule="!self.key.matches('^net[.]ipv4[.]conf[.].+[.]rp_filter$')",message="tier C key: rp_filter is never managed by SKT (SPEC §7)"
// +kubebuilder:validation:XValidation:rule="self.scope == 'node' || has(self.podSelector)",message="scope pod needs a podSelector"
// +kubebuilder:validation:XValidation:rule="self.scope == 'pod' || !has(self.podSelector)",message="podSelector is only for scope pod"
type ParameterSetting struct {
	// backend that writes the parameter. M2: sysctl only.
	// +kubebuilder:validation:Enum=sysctl
	// +kubebuilder:default=sysctl
	// +optional
	Backend string `json:"backend,omitempty"`

	// key, e.g. net.core.somaxconn.
	// +kubebuilder:validation:Pattern=`^[a-z0-9_-]+(\.[a-z0-9_-]+)+$`
	// +kubebuilder:validation:MaxLength=128
	// +required
	Key string `json:"key"`

	// value as written to /proc/sys; several numbers are separated by spaces (tcp_mem).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +required
	Value string `json:"value"`

	// scope: node or pod.
	// +kubebuilder:validation:Enum=node;pod
	// +kubebuilder:default=node
	// +optional
	Scope string `json:"scope,omitempty"`

	// podSelector selects the pods on this node whose network namespace gets the value (scope pod).
	// +optional
	PodSelector *metav1.LabelSelector `json:"podSelector,omitempty"`

	// namespace limits podSelector to one namespace; empty means all namespaces.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// experiment that asked for this value, for the audit trail.
	// +optional
	Experiment string `json:"experiment,omitempty"`
}

// NodeTuningStateSpec is the desired state of one node. The object's name is the node's name.
type NodeTuningStateSpec struct {
	// parameters the agent applies and keeps. A parameter removed from this list is restored to its
	// snapshot value. Empty: observe only.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Parameters []ParameterSetting `json:"parameters,omitempty"`

	// disabled is the kill switch: restore every snapshot value and write nothing.
	// The node annotation skt.hypersurgery.dev/disabled=true does the same.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// Capability is one catalogue parameter as found on the node.
type Capability struct {
	Backend string `json:"backend"`
	Key     string `json:"key"`
	Scope   string `json:"scope"`
	Exists  bool   `json:"exists"`
	// +optional
	Value string `json:"value,omitempty"`
	// +optional
	Owner string `json:"owner,omitempty"`
}

// SnapshotEntry is the value a parameter had before SKT first wrote it, per target.
type SnapshotEntry struct {
	Backend string `json:"backend"`
	Key     string `json:"key"`
	// target is "node" or "pod <namespace>/<name>".
	Target   string      `json:"target"`
	Original string      `json:"original"`
	Taken    metav1.Time `json:"taken"`
}

// AppliedValue is a value SKT wrote and holds.
type AppliedValue struct {
	Backend string `json:"backend"`
	Key     string `json:"key"`
	Target  string `json:"target"`
	Value   string `json:"value"`
	// +optional
	Experiment string      `json:"experiment,omitempty"`
	Since      metav1.Time `json:"since"`
}

// Conflict is a parameter SKT stopped managing because someone else owns or changed it (SPEC §11).
type Conflict struct {
	Backend string `json:"backend"`
	Key     string `json:"key"`
	Target  string `json:"target"`
	// owner: kubelet, cni/<type>, or foreign-write.
	Owner  string      `json:"owner"`
	Detail string      `json:"detail"`
	Since  metav1.Time `json:"since"`
}

// RejectedSetting is a setting from the spec the agent refused to apply.
type RejectedSetting struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// SymptomStatus is a detector reading.
type SymptomStatus struct {
	Detector string `json:"detector"`
	Scope    string `json:"scope"`
	// +optional
	Pod    string `json:"pod,omitempty"`
	Active bool   `json:"active"`
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
}

// Recommendation is a tier A change the agent would propose.
type Recommendation struct {
	Detector string `json:"detector"`
	Backend  string `json:"backend"`
	Key      string `json:"key"`
	Scope    string `json:"scope"`
	// +optional
	Pod    string `json:"pod,omitempty"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// NodeTuningStateStatus is written by the agent on the node.
type NodeTuningStateStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	AgentVersion string `json:"agentVersion,omitempty"`
	// +optional
	Kernel string `json:"kernel,omitempty"`
	// +optional
	BTF bool `json:"btf,omitempty"`
	// cni detected on the node (from its CNI config), used for owner checks.
	// +optional
	CNI string `json:"cni,omitempty"`
	// +listType=atomic
	// +optional
	Capabilities []Capability `json:"capabilities,omitempty"`
	// snapshot of original values, also kept on the host in /var/lib/skt.
	// +listType=atomic
	// +optional
	Snapshot []SnapshotEntry `json:"snapshot,omitempty"`
	// +listType=atomic
	// +optional
	Applied []AppliedValue `json:"applied,omitempty"`
	// +listType=atomic
	// +optional
	Conflicts []Conflict `json:"conflicts,omitempty"`
	// +listType=atomic
	// +optional
	Rejected []RejectedSetting `json:"rejected,omitempty"`
	// +listType=atomic
	// +optional
	Symptoms []SymptomStatus `json:"symptoms,omitempty"`
	// +listType=atomic
	// +optional
	Recommendations []Recommendation `json:"recommendations,omitempty"`
	// lastSample is when the agent last read the node.
	// +optional
	LastSample *metav1.Time `json:"lastSample,omitempty"`

	// conditions: Applied (every spec parameter holds), Degraded (rejected, conflicts or write errors).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=nts
// +kubebuilder:printcolumn:name="Kernel",type=string,JSONPath=".status.kernel"
// +kubebuilder:printcolumn:name="CNI",type=string,JSONPath=".status.cni"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.conditions[?(@.type=='Applied')].status"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// NodeTuningState is one node's tuning state (SPEC §9.3): desired parameters in spec, everything the
// agent found and did in status. Cluster-scoped, named after the node.
type NodeTuningState struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of NodeTuningState
	// +optional
	Spec NodeTuningStateSpec `json:"spec,omitzero"`

	// status defines the observed state of NodeTuningState
	// +optional
	Status NodeTuningStateStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// NodeTuningStateList contains a list of NodeTuningState
type NodeTuningStateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []NodeTuningState `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &NodeTuningState{}, &NodeTuningStateList{})
		return nil
	})
}
