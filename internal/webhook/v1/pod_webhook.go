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

package v1

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
	"hypersurgery.dev/skt-operator/internal/agent"
)

// log is for logging in this package.
var podlog = logf.Log.WithName("pod-sysctls")

// Annotations the webhook sets on a pod it changed, for audit (SPEC §13).
const (
	AnnotationSysctls     = "skt.hypersurgery.dev/sysctls"
	AnnotationExperiments = "skt.hypersurgery.dev/experiments"
)

// safeSince: the kubelet minor version from which a sysctl is safe (allowed without
// --allowed-unsafe-sysctls). SKT supports Kubernetes ≥ 1.28 (SPEC §15).
var safeSince = map[string]int{
	"kernel.shm_rmid_forced":              0,
	"net.ipv4.ip_local_port_range":        0,
	"net.ipv4.ip_local_reserved_ports":    27,
	"net.ipv4.ip_unprivileged_port_start": 0,
	"net.ipv4.ping_group_range":           0,
	"net.ipv4.tcp_syncookies":             0,
	"net.ipv4.tcp_fin_timeout":            29,
	"net.ipv4.tcp_keepalive_intvl":        29,
	"net.ipv4.tcp_keepalive_probes":       29,
	"net.ipv4.tcp_keepalive_time":         29,
	"net.ipv4.tcp_rmem":                   32,
	"net.ipv4.tcp_wmem":                   32,
}

// minSupportedMinor is assumed when the pool's kubelet versions cannot be read.
const minSupportedMinor = 28

// IsSafe: the kubelet of that minor version (1.<minor>) allows the sysctl by default.
func IsSafe(key string, minor int) bool {
	since, ok := safeSince[key]
	return ok && minor >= since
}

// kubeletMinor is the lowest kubelet minor version among the nodes the selector picks; minSupportedMinor
// when there are none or a version does not parse.
func kubeletMinor(nodes []corev1.Node, sel labels.Selector) int {
	lowest := -1
	for _, n := range nodes {
		if !sel.Matches(labels.Set(n.Labels)) {
			continue
		}
		v := strings.TrimPrefix(n.Status.NodeInfo.KubeletVersion, "v")
		parts := strings.SplitN(v, ".", 3)
		if len(parts) < 2 {
			return minSupportedMinor
		}
		m, err := strconv.Atoi(parts[1])
		if err != nil || parts[0] != "1" {
			return minSupportedMinor
		}
		if lowest < 0 || m < lowest {
			lowest = m
		}
	}
	if lowest < 0 {
		return minSupportedMinor
	}
	return lowest
}

// SetupPodWebhookWithManager registers the webhook for Pod in the manager.
func SetupPodWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &corev1.Pod{}).
		WithDefaulter(&PodDefaulter{Reader: mgr.GetClient()}).
		Complete()
}

// Mode A (SPEC §5, §13): new pods that a policy with podSysctls.method=webhook selects get the pool's
// rolled-out pod-scope values in securityContext.sysctls. failurePolicy Ignore: SKT never blocks a pod.
// +kubebuilder:webhook:path=/mutate--v1-pod,mutating=true,failurePolicy=ignore,sideEffects=None,groups="",resources=pods,verbs=create,versions=v1,name=mpod-v1.skt.hypersurgery.dev,admissionReviewVersions=v1,timeoutSeconds=5,reinvocationPolicy=Never

// PodDefaulter adds rolled-out pod-scope sysctls to new pods.
//
// +kubebuilder:object:generate=false
type PodDefaulter struct {
	Reader client.Reader
}

// Default implements admission.Defaulter. It never returns an error: a pod it cannot judge is left alone.
func (d *PodDefaulter) Default(ctx context.Context, pod *corev1.Pod) error {
	if pod.Spec.HostNetwork { // net.* sysctls are refused in the host's network namespace
		return nil
	}
	want, from, err := d.values(ctx, pod)
	if err != nil {
		podlog.Error(err, "Could not read policies; Pod left unchanged", "namespace", pod.Namespace,
			"generateName", pod.GenerateName)
		return nil
	}
	if len(want) == 0 {
		return nil
	}
	if pod.Spec.SecurityContext == nil {
		pod.Spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	sc := pod.Spec.SecurityContext
	keys := make([]string, 0, len(want))
	for k := range want {
		if slices.ContainsFunc(sc.Sysctls, func(s corev1.Sysctl) bool { return s.Name == k }) {
			continue // the pod's own value wins (SPEC §11: never fight another owner)
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	set := make([]string, 0, len(keys))
	for _, k := range keys {
		sc.Sysctls = append(sc.Sysctls, corev1.Sysctl{Name: k, Value: want[k]})
		set = append(set, k+"="+want[k])
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[AnnotationSysctls] = strings.Join(set, ";")
	pod.Annotations[AnnotationExperiments] = strings.Join(from, ",")
	podlog.Info("Added sysctls to Pod", "namespace", pod.Namespace, "generateName", pod.GenerateName,
		"name", pod.Name, "sysctls", set, "experiments", from)
	return nil
}

// values: per key, the value of the newest rolled-out experiment of every webhook-mode policy that selects
// the pod, limited to namespaced tier A keys the pool's kubelets accept.
func (d *PodDefaulter) values(ctx context.Context, pod *corev1.Pod) (map[string]string, []string, error) {
	var pols sktv1alpha1.TuningPolicyList
	if err := d.Reader.List(ctx, &pols); err != nil {
		return nil, nil, err
	}
	var exps *sktv1alpha1.TuningExperimentList
	var nodes *corev1.NodeList
	want := map[string]string{}
	var from []string
	for _, p := range pols.Items {
		if p.Spec.PodSysctls.Method != sktv1alpha1.PodSysctlsWebhook || p.Spec.PodSelector == nil ||
			p.DeletionTimestamp != nil || p.Spec.Mode == "observe" || p.Spec.Mode == "" {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(p.Spec.PodSelector)
		if err != nil || sel.Empty() || !sel.Matches(labels.Set(pod.Labels)) {
			continue
		}
		if exps == nil {
			exps = &sktv1alpha1.TuningExperimentList{}
			if err := d.Reader.List(ctx, exps); err != nil {
				return nil, nil, err
			}
		}
		if nodes == nil {
			nodes = &corev1.NodeList{}
			if err := d.Reader.List(ctx, nodes); err != nil {
				return nil, nil, err
			}
		}
		minor := minSupportedMinor
		if ns, err := metav1.LabelSelectorAsSelector(&p.Spec.NodeSelector); err == nil {
			minor = kubeletMinor(nodes.Items, ns)
		}
		done := rolledOut(exps.Items, p.Name)
		for _, e := range done {
			used := false
			for _, prm := range e.Spec.Parameters {
				if prm.Scope != sktv1alpha1.ScopePod || !allowed(prm.Key, minor, p.Spec.PodSysctls.KubeletAllowedUnsafe) {
					continue
				}
				if _, seen := want[prm.Key]; seen { // a newer experiment already set it
					continue
				}
				want[prm.Key] = agent.NormalizeValue(prm.To)
				used = true
			}
			if used {
				from = append(from, e.Name)
			}
		}
	}
	return want, from, nil
}

// rolledOut: the policy's experiments in phase Done, newest first.
func rolledOut(all []sktv1alpha1.TuningExperiment, policy string) []sktv1alpha1.TuningExperiment {
	var out []sktv1alpha1.TuningExperiment
	for _, e := range all {
		if e.Spec.Policy == policy && e.Status.Phase == sktv1alpha1.PhaseDone && e.DeletionTimestamp == nil {
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(a, b sktv1alpha1.TuningExperiment) int {
		if c := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); c != 0 {
			return c
		}
		return cmp.Compare(b.Name, a.Name)
	})
	return out
}

// allowed: a namespaced tier A key that the pool's kubelets accept (safe for their version, or in the
// policy's unsafe allow-list).
func allowed(key string, minor int, unsafe []string) bool {
	p, ok := agent.ParamFor(key)
	if !ok || agent.IsTierC(key) || p.Scope != agent.ScopeNetns || p.Backend != agent.BackendSysctl {
		return false
	}
	return IsSafe(key, minor) || slices.Contains(unsafe, key)
}
