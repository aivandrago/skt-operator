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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

const (
	keyPortRange = "net.ipv4.ip_local_port_range" // safe
	keySomaxconn = "net.core.somaxconn"           // namespaced, unsafe
	keyBacklog   = "net.core.netdev_max_backlog"  // node-global
	keyRmem      = "net.ipv4.tcp_rmem"            // safe since 1.32
	appLabel     = "app"
	poolLabel    = "pool"
)

// These specs go through the API server: envtest installs config/webhook and calls the webhook server.
var _ = Describe("Pod webhook (mode A)", Ordered, func() {
	policy := func(name, method string, unsafe ...string) *sktv1alpha1.TuningPolicy {
		return &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: sktv1alpha1.TuningPolicySpec{
				Mode:         "rollout",
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{poolLabel: name}},
				PodSelector:  &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: name}},
				PodSysctls:   sktv1alpha1.PodSysctlsSpec{Method: method, KubeletAllowedUnsafe: unsafe},
				SLO: &sktv1alpha1.SLOSpec{Prometheus: sktv1alpha1.PrometheusSpec{URL: "http://p:9090"},
					Latency: sktv1alpha1.LatencySLO{Query: "lat"}}}}
	}
	experiment := func(name, pol, phase string, params ...sktv1alpha1.ExperimentParameter) {
		e := &sktv1alpha1.TuningExperiment{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: sktv1alpha1.TuningExperimentSpec{Policy: pol, Detector: "listen-queue", Parameters: params}}
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		e.Status.Phase = phase
		Expect(k8sClient.Status().Update(ctx, e)).To(Succeed())
		time.Sleep(1100 * time.Millisecond) // creationTimestamp has second precision: keep the order visible
	}
	pod := func(app string, own ...corev1.Sysctl) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: app + "-", Namespace: "default",
			Labels: map[string]string{appLabel: app}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		if len(own) > 0 {
			p.Spec.SecurityContext = &corev1.PodSecurityContext{Sysctls: own}
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		return p
	}
	sysctls := func(p *corev1.Pod) map[string]string {
		out := map[string]string{}
		if p.Spec.SecurityContext != nil {
			for _, s := range p.Spec.SecurityContext.Sysctls {
				out[s.Name] = s.Value
			}
		}
		return out
	}
	pp := func(key, to, scope string) sktv1alpha1.ExperimentParameter {
		return sktv1alpha1.ExperimentParameter{Key: key, To: to, Scope: scope}
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, policy("web", sktv1alpha1.PodSysctlsWebhook))).To(Succeed())
		Expect(k8sClient.Create(ctx, policy("api", sktv1alpha1.PodSysctlsWebhook, keySomaxconn))).To(Succeed())
		Expect(k8sClient.Create(ctx, policy("db", sktv1alpha1.PodSysctlsSetns))).To(Succeed())
		experiment("web-old", "web", sktv1alpha1.PhaseDone, pp(keyPortRange, "16384 60999", "pod"))
		experiment("web-new", "web", sktv1alpha1.PhaseDone, pp(keyPortRange, "9072 65535", "pod"),
			pp(keySomaxconn, "8192", "pod"), pp(keyBacklog, "2000", "node"))
		experiment("web-canary", "web", sktv1alpha1.PhaseCanary, pp("net.ipv4.tcp_fin_timeout", "30", "pod"))
		experiment("api-1", "api", sktv1alpha1.PhaseDone, pp(keySomaxconn, "8192", "pod"))
		experiment("db-1", "db", sktv1alpha1.PhaseDone, pp(keyPortRange, "9072 65535", "pod"))
	})

	It("adds the newest rolled-out safe value, nothing from a canary, unsafe or node keys", func() {
		p := pod("web")
		Expect(sysctls(p)).To(Equal(map[string]string{keyPortRange: "9072 65535"}))
		Expect(p.Annotations).To(HaveKeyWithValue(AnnotationSysctls, keyPortRange+"=9072 65535"))
		Expect(p.Annotations).To(HaveKeyWithValue(AnnotationExperiments, "web-new"))
	})

	It("adds an unsafe key only when the policy says the kubelets allow it", func() {
		Expect(sysctls(pod("api"))).To(Equal(map[string]string{keySomaxconn: "8192"}))
	})

	It("keeps the pod's own value", func() {
		p := pod("web", corev1.Sysctl{Name: keyPortRange, Value: "20000 30000"})
		Expect(sysctls(p)).To(Equal(map[string]string{keyPortRange: "20000 30000"}))
		Expect(p.Annotations).NotTo(HaveKey(AnnotationSysctls))
	})

	It("adds tcp_rmem only when every kubelet of the pool is 1.32 or newer", func() {
		node := func(name, version string) *corev1.Node {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{poolLabel: "buf"}}}
			Expect(k8sClient.Create(ctx, n)).To(Succeed())
			n.Status.NodeInfo.KubeletVersion = version
			Expect(k8sClient.Status().Update(ctx, n)).To(Succeed())
			return n
		}
		Expect(k8sClient.Create(ctx, policy("buf", sktv1alpha1.PodSysctlsWebhook))).To(Succeed())
		experiment("buf-1", "buf", sktv1alpha1.PhaseDone, pp(keyRmem, "4096 131072 8388608", "pod"))
		node("buf-a", "v1.32.4")
		old := node("buf-b", "v1.31.9")
		Expect(sysctls(pod("buf"))).To(BeEmpty(), "a 1.31 kubelet would refuse the pod")
		Expect(k8sClient.Delete(ctx, old)).To(Succeed())
		Eventually(func() map[string]string { return sysctls(pod("buf")) }).
			Should(Equal(map[string]string{keyRmem: "4096 131072 8388608"}))
	})

	It("leaves setns policies, unselected and host-network pods alone", func() {
		Expect(sysctls(pod("db"))).To(BeEmpty())
		Expect(sysctls(pod("other"))).To(BeEmpty())
		h := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "h-", Namespace: "default",
			Labels: map[string]string{appLabel: "web"}},
			Spec: corev1.PodSpec{HostNetwork: true, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		Expect(k8sClient.Create(ctx, h)).To(Succeed())
		Expect(sysctls(h)).To(BeEmpty())
	})
})

var _ = Describe("Safe sysctls by kubelet version", func() {
	It("knows when a key became safe", func() {
		Expect(IsSafe(keyPortRange, 28)).To(BeTrue())
		Expect(IsSafe("net.ipv4.tcp_keepalive_time", 28)).To(BeFalse())
		Expect(IsSafe("net.ipv4.tcp_keepalive_time", 29)).To(BeTrue())
		Expect(IsSafe(keyRmem, 31)).To(BeFalse())
		Expect(IsSafe(keyRmem, 32)).To(BeTrue())
		Expect(IsSafe(keySomaxconn, 99)).To(BeFalse())
	})
	It("takes the lowest kubelet of the pool, and 1.28 when unknown", func() {
		n := func(pool, v string) corev1.Node {
			return corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{poolLabel: pool}},
				Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: v}}}
		}
		sel := labels.SelectorFromSet(labels.Set{poolLabel: "a"})
		Expect(kubeletMinor([]corev1.Node{n("a", "v1.33.1"), n("a", "v1.30.2-eks-1"), n("b", "v1.20.0")}, sel)).
			To(Equal(30))
		Expect(kubeletMinor(nil, sel)).To(Equal(minSupportedMinor))
		Expect(kubeletMinor([]corev1.Node{n("a", "garbage")}, sel)).To(Equal(minSupportedMinor))
	})
})
