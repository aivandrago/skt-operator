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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
)

// startEnv starts a real API server with the CRDs (envtest). Skipped when the binaries are not set up:
// `make test` sets KUBEBUILDER_ASSETS.
func startEnv(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run with make test")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sktv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTierCRejectedAtAdmission(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()
	for i, key := range append(append([]string{}, tierC...), "net.ipv4.conf.eth0.rp_filter") {
		nts := &sktv1alpha1.NodeTuningState{
			ObjectMeta: metav1.ObjectMeta{Name: "tierc-" + string(rune('a'+i))},
			Spec: sktv1alpha1.NodeTuningStateSpec{Parameters: []sktv1alpha1.ParameterSetting{
				{Key: key, Value: "1"},
			}},
		}
		err := c.Create(ctx, nts)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "tier C") {
			t.Errorf("%s: want a tier C rejection, got %v", key, err)
		}
	}
	ok := &sktv1alpha1.NodeTuningState{
		ObjectMeta: metav1.ObjectMeta{Name: "tierc-ok"},
		Spec: sktv1alpha1.NodeTuningStateSpec{Parameters: []sktv1alpha1.ParameterSetting{
			{Key: KeyNetdevBacklog, Value: "2000"},
		}},
	}
	if err := c.Create(ctx, ok); err != nil {
		t.Fatalf("tier A key rejected: %v", err)
	}
	bad := &sktv1alpha1.NodeTuningState{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-no-selector"},
		Spec: sktv1alpha1.NodeTuningStateSpec{Parameters: []sktv1alpha1.ParameterSetting{
			{Key: KeySomaxconn, Value: "8192", Scope: sktv1alpha1.ScopePod},
		}},
	}
	if err := c.Create(ctx, bad); !apierrors.IsInvalid(err) {
		t.Errorf("scope pod without podSelector: %v", err)
	}
}

func TestNodeStateLifecycle(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()
	f := newFakeNode(t)
	k := &fakeKernel{vals: map[string]string{"node/" + KeyNetdevBacklog: "1000"}}
	st, err := LoadStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	a := &Agent{Proc: f.proc, Sys: f.sys, Node: "n1", Interval: 10 * time.Second, Log: logr.Discard()}
	a.Sample(time.Now())
	rec := record.NewFakeRecorder(100)
	ns := &NodeState{Client: c, Recorder: rec, Node: "n1", Proc: f.proc, Agent: a, Log: logr.Discard(),
		Applier: &Applier{Store: st, Mem: 6 << 30, ReadFn: k.read, WriteFn: k.write, Owners: Owners{CNI: CNIFlannel}}}
	get := func() *sktv1alpha1.NodeTuningState {
		t.Helper()
		nts := &sktv1alpha1.NodeTuningState{}
		if err := c.Get(ctx, types.NamespacedName{Name: "n1"}, nts); err != nil {
			t.Fatal(err)
		}
		return nts
	}
	sync := func() {
		t.Helper()
		if err := ns.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// 1. the agent creates its NodeTuningState with the finalizer; observe only
	sync()
	nts := get()
	if len(nts.Finalizers) != 1 || nts.Status.Kernel != "6.12.0-test" || nts.Status.CNI != CNIFlannel {
		t.Fatalf("created: %+v", nts)
	}

	// 2. a value in spec is applied and reported
	nts.Spec.Parameters = []sktv1alpha1.ParameterSetting{
		{Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "2000", Scope: "node", Experiment: "e1"},
		{Backend: BackendSysctl, Key: "vm.swappiness", Value: "10", Scope: "node"},
	}
	if err := c.Update(ctx, nts); err != nil {
		t.Fatal(err)
	}
	sync()
	nts = get()
	if k.vals["node/"+KeyNetdevBacklog] != "2000" || len(nts.Status.Applied) != 1 || nts.Status.Applied[0].Experiment != "e1" {
		t.Fatalf("apply: %v %+v", k.vals, nts.Status.Applied)
	}
	if len(nts.Status.Snapshot) != 1 || nts.Status.Snapshot[0].Original != "1000" {
		t.Fatalf("snapshot: %+v", nts.Status.Snapshot)
	}
	if len(nts.Status.Rejected) != 1 || !strings.Contains(nts.Status.Rejected[0].Reason, "catalogue") {
		t.Fatalf("rejected: %+v", nts.Status.Rejected)
	}
	if cond := findCond(nts, "Degraded"); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Degraded: %+v", nts.Status.Conditions)
	}

	// 3. kill switch on the node restores the original
	node.Annotations = map[string]string{DisabledAnnotation: "true"}
	if err := c.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	sync()
	if k.vals["node/"+KeyNetdevBacklog] != "1000" || len(get().Status.Applied) != 0 {
		t.Fatalf("kill switch: %v", k.vals)
	}
	node.Annotations = nil
	if err := c.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	sync()
	if k.vals["node/"+KeyNetdevBacklog] != "2000" {
		t.Fatal("not re-applied after the kill switch was lifted")
	}

	// 4. deleting the object restores, then the finalizer goes and the object is gone
	if err := c.Delete(ctx, get()); err != nil {
		t.Fatal(err)
	}
	sync()
	if k.vals["node/"+KeyNetdevBacklog] != "1000" {
		t.Fatalf("delete did not restore: %v", k.vals)
	}
	err = c.Get(ctx, types.NamespacedName{Name: "n1"}, &sktv1alpha1.NodeTuningState{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("object still there: %v", err)
	}
	close(rec.Events)
	var reasons []string
	for e := range rec.Events {
		reasons = append(reasons, strings.Fields(e)[1])
	}
	if !strings.Contains(strings.Join(reasons, " "), "Applied Restored Applied Restored") {
		t.Errorf("events %v", reasons)
	}
}

func findCond(nts *sktv1alpha1.NodeTuningState, typ string) *metav1.Condition {
	for i := range nts.Status.Conditions {
		if nts.Status.Conditions[i].Type == typ {
			return &nts.Status.Conditions[i]
		}
	}
	return nil
}
