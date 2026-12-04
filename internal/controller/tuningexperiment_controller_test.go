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
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
	"hypersurgery.dev/skt-operator/internal/prom"
)

// testbed is one pool of four nodes; node <pool>-1 has the listen-queue symptom.
type testbed struct {
	pool  string
	nodes []string
	c     *clock
	fp    *fakeProm
	pr    *TuningPolicyReconciler
	er    *TuningExperimentReconciler
}

func newTestbed(pool string, canaryFactor float64) *testbed {
	tb := &testbed{pool: pool, c: &clock{t: time.Now()}}
	for i := 1; i <= 4; i++ {
		tb.nodes = append(tb.nodes, pool+"-"+strconv.Itoa(i))
	}
	var applied time.Time
	tb.fp = &fakeProm{nodes: tb.nodes,
		latency: func(node string, t time.Time) float64 {
			v := 0.050 * noise(node, t)
			if node == tb.nodes[0] && !applied.IsZero() && !t.Before(applied) {
				v *= canaryFactor
			}
			return v
		},
		errors: func(string, time.Time) float64 { return 0.001 },
	}
	tb.fp.symptom = func(node string, t time.Time) float64 {
		if node == tb.nodes[0] && (applied.IsZero() || t.Before(applied)) {
			return 40 // listen queue overflows per second before the change
		}
		return 0
	}
	tb.fp.onApplied = func(t time.Time) { applied = t }
	recs := []sktv1alpha1.Recommendation{
		{Detector: tListenQueue, Backend: backendSysctl, Key: "net.core.somaxconn", Scope: scopeNetns, Pod: "web/api-0",
			From: "4096", To: "8192", Reason: "overflows 40/s"},
		{Detector: tListenQueue, Backend: backendSysctl, Key: "net.ipv4.tcp_max_syn_backlog", Scope: scopeNetns,
			Pod: "web/api-0", From: "512", To: "4096", Reason: "overflows 40/s"},
	}
	for i, n := range tb.nodes {
		mkNode(n, map[string]string{tPool: pool})
		if i == 0 {
			mkState(n, tb.c, []string{tListenQueue}, recs)
		} else {
			mkState(n, tb.c, nil, nil)
		}
	}
	p := &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: pool},
		Spec: sktv1alpha1.TuningPolicySpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{tPool: pool}},
			PodSelector:  &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Mode:         sktv1alpha1.ModeRollout,
			Allow:        []string{"sysctl:net.core.somaxconn", "net.ipv4.tcp_max_syn_backlog"},
			Bounds:       map[string]sktv1alpha1.Bound{"sysctl:net.ipv4.tcp_max_syn_backlog": {Max: new(int64(2048))}},
			Canary:       sktv1alpha1.CanarySpec{Nodes: 1, MinDuration: metav1.Duration{Duration: 10 * time.Minute}, MinRequests: 1000},
			SLO: &sktv1alpha1.SLOSpec{Prometheus: sktv1alpha1.PrometheusSpec{URL: "http://prometheus:9090"},
				Latency:  sktv1alpha1.LatencySLO{Query: tLat},
				Errors:   &sktv1alpha1.ErrorSLO{Query: "err"},
				Requests: &sktv1alpha1.RequestsSLO{Query: "req"}},
		}}
	Expect(k8sClient.Create(ctx, p)).To(Succeed())
	tb.pr = &TuningPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: tb.c.now}
	tb.er = &TuningExperimentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: tb.c.now,
		NewQuerier: func(string) prom.Querier { return tb.fp }}
	return tb
}

func (tb *testbed) policy() *sktv1alpha1.TuningPolicy {
	p := &sktv1alpha1.TuningPolicy{}
	_, err := tb.pr.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: tb.pool}})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tb.pool}, p)).To(Succeed())
	return p
}

func (tb *testbed) exp(name string) *sktv1alpha1.TuningExperiment {
	_, err := tb.er.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	Expect(err).NotTo(HaveOccurred())
	e := &sktv1alpha1.TuningExperiment{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, e)).To(Succeed())
	return e
}

func (tb *testbed) agents() {
	for _, n := range tb.nodes {
		agentSync(n, tb.c)
	}
}

func (tb *testbed) state(node string) *sktv1alpha1.NodeTuningState {
	nts := &sktv1alpha1.NodeTuningState{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: node}, nts)).To(Succeed())
	return nts
}

func (tb *testbed) approve(name string, rollout bool) {
	e := &sktv1alpha1.TuningExperiment{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, e)).To(Succeed())
	if rollout {
		e.Spec.RolloutApproved = true
	} else {
		e.Spec.Approved = true
	}
	Expect(k8sClient.Update(ctx, e)).To(Succeed())
}

// startCanary runs the policy and the experiment up to "the canary agents hold the values".
func (tb *testbed) startCanary() string {
	p := tb.policy()
	Expect(p.Status.ActiveExperiment).NotTo(BeEmpty())
	name := p.Status.ActiveExperiment
	e := tb.exp(name)
	Expect(e.Status.Phase).To(Equal(sktv1alpha1.PhaseAwaitingApproval))
	Expect(e.Spec.Detector).To(Equal(tListenQueue))
	Expect(e.Spec.Parameters).To(HaveLen(2))
	Expect(e.Spec.Parameters[1].To).To(Equal("2048"), "clamped by the policy bound")
	Expect(tb.exp(name).Status.Phase).To(Equal(sktv1alpha1.PhaseAwaitingApproval), "waits for a person")

	tb.approve(name, false)
	Expect(tb.exp(name).Status.Phase).To(Equal(sktv1alpha1.PhaseCanary))
	e = tb.exp(name)
	Expect(e.Status.CanaryNodes).To(Equal([]string{tb.nodes[0]}), "the node with the symptom")
	Expect(e.Status.ControlNodes).To(Equal(tb.nodes[1:]))
	Expect(e.Status.Symptom).NotTo(BeNil())
	Expect(e.Status.Symptom.Before).To(Equal("40"))
	nts := tb.state(tb.nodes[0])
	Expect(nts.Spec.Parameters).To(HaveLen(2))
	Expect(nts.Spec.Parameters[0].Scope).To(Equal(sktv1alpha1.ScopePod))
	Expect(nts.Spec.Parameters[0].PodSelector.MatchLabels).To(HaveKeyWithValue("app", "api"))
	Expect(tb.state(tb.nodes[1]).Spec.Parameters).To(BeEmpty(), "control stays untouched")

	Expect(tb.exp(name).Status.AppliedAt).To(BeNil(), "the agent has not applied yet")
	tb.c.advance(3 * time.Second)
	tb.agents()
	e = tb.exp(name)
	Expect(e.Status.AppliedAt).NotTo(BeNil())
	tb.fp.onApplied(e.Status.AppliedAt.Time)
	return name
}

var _ = Describe("TuningExperiment Controller", func() {
	It("runs an improving change from proposal through canary and verdict to a node-by-node rollout", func() {
		tb := newTestbed("good", 0.85) // the change makes the canary 15% faster
		name := tb.startCanary()

		var e *sktv1alpha1.TuningExperiment
		for range 40 {
			tb.c.advance(30 * time.Second)
			tb.agents()
			e = tb.exp(name)
			if e.Status.Phase != sktv1alpha1.PhaseCanary {
				break
			}
		}
		Expect(e.Status.Phase).To(Equal(sktv1alpha1.PhaseEvaluating))
		e = tb.exp(name)
		Expect(e.Status.Verdict).To(Equal(sktv1alpha1.VerdictImproved), e.Status.Reason)
		Expect(e.Status.Phase).To(Equal(sktv1alpha1.PhaseAwaitingRollout))
		Expect(e.Status.Symptom.After).To(Equal("0"))
		Expect(e.Status.SLO[0].Metric).To(Equal("p99_latency_s"))
		GinkgoWriter.Printf("verdict %s: %s; SLO %+v\n", e.Status.Verdict, e.Status.Reason, e.Status.SLO)

		tb.approve(name, true)
		for i := 0; i < 20 && e.Status.Phase != sktv1alpha1.PhaseDone; i++ {
			tb.c.advance(30 * time.Second)
			e = tb.exp(name)
			tb.agents()
		}
		Expect(e.Status.Phase).To(Equal(sktv1alpha1.PhaseDone))
		Expect(e.Status.RolledOutNodes).To(Equal(tb.nodes[1:]))
		for _, n := range tb.nodes {
			Expect(tb.state(n).Spec.Parameters).To(HaveLen(2), n)
		}
		p := tb.policy()
		Expect(p.Status.ActiveExperiment).To(BeEmpty())
		Expect(p.Status.LastVerdict).To(Equal(sktv1alpha1.VerdictImproved))

		By("deleting the experiment takes its values off every node")
		Expect(k8sClient.Delete(ctx, e)).To(Succeed())
		_, err := tb.er.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		for _, n := range tb.nodes {
			Expect(tb.state(n).Spec.Parameters).To(BeEmpty(), n)
		}
		Expect(client.IgnoreNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name}, e))).To(Succeed())
	})

	It("rolls back a forced regression within 60 s of the trigger", func() {
		tb := newTestbed("bad", 1.5) // the change makes the canary 50% slower
		name := tb.startCanary()
		sloRollbacks := testutil.ToFloat64(rollbacksTotal.WithLabelValues(RollbackSLO))

		var e *sktv1alpha1.TuningExperiment
		windows := 0
		for windows < 10 {
			tb.c.advance(30 * time.Second)
			windows++
			e = tb.exp(name)
			if e.Status.Phase == sktv1alpha1.PhaseRolledBack {
				break
			}
			Expect(e.Status.Phase).To(Equal(sktv1alpha1.PhaseCanary))
		}
		Expect(e.Status.Phase).To(Equal(sktv1alpha1.PhaseRolledBack))
		Expect(windows).To(Equal(3), "consecutiveWindows: 3")
		Expect(e.Status.Verdict).To(Equal(sktv1alpha1.VerdictRegressed))
		Expect(e.Status.Rollback.Reason).To(ContainSubstring("p99"))
		Expect(testutil.ToFloat64(rollbacksTotal.WithLabelValues(RollbackSLO))).To(Equal(sloRollbacks + 1))
		Expect(tb.state(tb.nodes[0]).Spec.Parameters).To(BeEmpty(), "values taken out of the spec at once")

		Expect(tb.exp(name).Status.Rollback.RestoredAt).To(BeNil(), "agent has not restored yet")
		tb.c.advance(7 * time.Second) // the agent's next pass (interval 10 s)
		tb.agents()
		e = tb.exp(name)
		Expect(e.Status.Rollback.RestoredAt).NotTo(BeNil())
		secs, _ := strconv.ParseFloat(e.Status.Rollback.Seconds, 64)
		Expect(secs).To(BeNumerically("<=", 60))
		GinkgoWriter.Printf("rollback: %s; restored after %ss\n", e.Status.Rollback.Reason, e.Status.Rollback.Seconds)

		p := tb.policy()
		Expect(p.Status.LastVerdict).To(Equal(sktv1alpha1.VerdictRegressed))
		Expect(p.Status.ActiveExperiment).To(BeEmpty(), "the same detector waits 24 h after a regression")
	})

	It("needs a control group: a one-node pool ends inconclusive and writes nothing", func() {
		c := &clock{t: time.Now()}
		mkNode("solo-1", map[string]string{tPool: tSolo})
		mkState("solo-1", c, []string{tSoftnet}, []sktv1alpha1.Recommendation{{Detector: tSoftnet, Backend: backendSysctl,
			Key: "net.core.netdev_max_backlog", Scope: "node", From: "1000", To: "2000"}})
		p := &sktv1alpha1.TuningPolicy{ObjectMeta: metav1.ObjectMeta{Name: tSolo}, Spec: sktv1alpha1.TuningPolicySpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{tPool: tSolo}},
			Mode:         sktv1alpha1.ModeCanary, Approval: sktv1alpha1.ApprovalAuto,
			Allow: []string{"net.core.netdev_max_backlog"},
			SLO: &sktv1alpha1.SLOSpec{Prometheus: sktv1alpha1.PrometheusSpec{URL: "http://p:9090"},
				Latency: sktv1alpha1.LatencySLO{Query: tLat}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		pr := &TuningPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: c.now}
		er := &TuningExperimentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: c.now}
		_, err := pr.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: tSolo}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tSolo}, p)).To(Succeed())
		name := p.Status.ActiveExperiment
		Expect(name).NotTo(BeEmpty())
		e := &sktv1alpha1.TuningExperiment{}
		for range 4 {
			_, err := er.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, e)).To(Succeed())
		Expect(e.Status.Phase).To(Equal(sktv1alpha1.PhaseInconclusive))
		nts := &sktv1alpha1.NodeTuningState{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "solo-1"}, nts)).To(Succeed())
		Expect(nts.Spec.Parameters).To(BeEmpty())
	})
})
