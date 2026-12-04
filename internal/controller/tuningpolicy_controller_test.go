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
	"math"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
	"hypersurgery.dev/skt-operator/internal/prom"
)

// names used across the controller tests
const (
	tSoftnet     = "softnet"
	tListenQueue = "listen-queue"
	tPool        = "pool"
	tLat         = "lat"
	tObs         = "obs"
	tSolo        = "solo"
)

// clock is the fake time of a test; the controllers and the fake agent read it.
type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

// fakeProm answers SLO queries from functions of node and time.
type fakeProm struct {
	nodes     []string
	latency   func(node string, t time.Time) float64
	errors    func(node string, t time.Time) float64
	symptom   func(node string, t time.Time) float64
	onApplied func(t time.Time)
}

func (f *fakeProm) value(query string, node string, t time.Time) float64 {
	switch query {
	case tLat:
		return f.latency(node, t)
	case "err":
		return f.errors(node, t)
	case "req":
		return 100 // requests per second
	}
	if f.symptom != nil {
		return f.symptom(node, t) // hs_skt_symptom_rate
	}
	return 0
}

func (f *fakeProm) Instant(_ context.Context, query string, at time.Time) (map[string]float64, error) {
	out := map[string]float64{}
	for _, n := range f.nodes {
		out[n] = f.value(query, n, at)
	}
	return out, nil
}

func (f *fakeProm) Range(_ context.Context, query string, start, end time.Time, step time.Duration) (
	map[string][]float64, error) {
	out := map[string][]float64{}
	for _, n := range f.nodes {
		for t := start; !t.After(end); t = t.Add(step) {
			out[n] = append(out[n], f.value(query, n, t))
		}
	}
	return out, nil
}

// noise is a deterministic ±5% wiggle per node and window.
func noise(node string, t time.Time) float64 {
	return 1 + 0.05*math.Sin(float64(t.Unix()/30)*1.7+float64(len(node))+float64(node[len(node)-1]))
}

func mkNode(name string, labels map[string]string) {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	Expect(k8sClient.Create(ctx, n)).To(Succeed())
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	Expect(k8sClient.Status().Update(ctx, n)).To(Succeed())
}

func mkState(name string, c *clock, symptoms []string, recs []sktv1alpha1.Recommendation) {
	nts := &sktv1alpha1.NodeTuningState{ObjectMeta: metav1.ObjectMeta{Name: name}}
	Expect(k8sClient.Create(ctx, nts)).To(Succeed())
	for _, d := range symptoms {
		nts.Status.Symptoms = append(nts.Status.Symptoms, sktv1alpha1.SymptomStatus{Detector: d, Scope: scopeNetns, Active: true})
	}
	nts.Status.Recommendations = recs
	t := metav1.NewTime(c.now())
	nts.Status.LastSample = &t
	Expect(k8sClient.Status().Update(ctx, nts)).To(Succeed())
}

// agentSync does what the node agent does on one pass: hold exactly what the spec says.
func agentSync(name string, c *clock) {
	nts := &sktv1alpha1.NodeTuningState{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, nts)).To(Succeed())
	nts.Status.Applied = nil
	for _, s := range nts.Spec.Parameters {
		nts.Status.Applied = append(nts.Status.Applied, sktv1alpha1.AppliedValue{Backend: s.Backend, Key: s.Key,
			Target: "pod web/api-0", Value: s.Value, Experiment: s.Experiment, Since: metav1.NewTime(c.now())})
	}
	t := metav1.NewTime(c.now())
	nts.Status.LastSample = &t
	Expect(k8sClient.Status().Update(ctx, nts)).To(Succeed())
}

var _ = Describe("TuningPolicy Controller", func() {
	It("counts symptoms in observe mode and proposes nothing", func() {
		c := &clock{t: time.Now()}
		mkNode("obs-1", map[string]string{tPool: tObs})
		mkNode("obs-2", map[string]string{tPool: tObs})
		mkState("obs-1", c, []string{tSoftnet}, nil)
		p := &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: tObs},
			Spec: sktv1alpha1.TuningPolicySpec{NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{tPool: tObs}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		r := &TuningPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: c.now}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: tObs}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tObs}, p)).To(Succeed())
		Expect(p.Spec.Mode).To(Equal(sktv1alpha1.ModeObserve)) // default
		Expect(p.Status.Nodes).To(BeEquivalentTo(2))
		Expect(p.Status.NodesWithoutAgent).To(BeEquivalentTo(1))
		Expect(p.Status.Symptoms).To(Equal([]sktv1alpha1.PoolSymptom{{Detector: tSoftnet, Nodes: 1}}))
		Expect(p.Status.ActiveExperiment).To(BeEmpty())
	})

	It("refuses tier C keys in allow and canary without slo at admission", func() {
		bad := &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "bad-tierc"},
			Spec: sktv1alpha1.TuningPolicySpec{Allow: []string{"sysctl:net.ipv4.ip_forward"}}}
		Expect(k8sClient.Create(ctx, bad)).NotTo(Succeed())
		bad = &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "bad-rp"},
			Spec: sktv1alpha1.TuningPolicySpec{Allow: []string{"net.ipv4.conf.eth0.rp_filter"}}}
		Expect(k8sClient.Create(ctx, bad)).NotTo(Succeed())
		bad = &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "bad-noslo"},
			Spec: sktv1alpha1.TuningPolicySpec{Mode: sktv1alpha1.ModeCanary}}
		Expect(k8sClient.Create(ctx, bad)).NotTo(Succeed())
	})
})

// for the experiment tests
var _ prom.Querier = &fakeProm{}

var _ = Describe("Samples", func() {
	It("are accepted by the CRDs", func() {
		for _, f := range []string{"skt_v1alpha1_tuningpolicy.yaml", "skt_v1alpha1_tuningexperiment.yaml"} {
			raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", f))
			Expect(err).NotTo(HaveOccurred())
			u := &unstructured.Unstructured{}
			Expect(yaml.Unmarshal(raw, &u.Object)).To(Succeed())
			Expect(k8sClient.Create(ctx, u, client.DryRunAll)).To(Succeed(), f)
		}
	})
})
