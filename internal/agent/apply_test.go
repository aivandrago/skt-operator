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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeKernel holds sysctl values per target ID and key.
type fakeKernel struct {
	vals      map[string]string
	writes    int
	ignore    map[string]bool // keys whose writes are silently dropped (read-back mismatch)
	onWrite   func()
	failWrite error
}

func (k *fakeKernel) read(t Target, key string) (string, error) {
	v, ok := k.vals[t.ID()+"/"+key]
	if !ok {
		return "", os.ErrNotExist
	}
	return v, nil
}

func (k *fakeKernel) write(t Target, key, value string) error {
	if k.onWrite != nil {
		k.onWrite()
	}
	if k.failWrite != nil {
		return k.failWrite
	}
	k.writes++
	if !k.ignore[key] {
		k.vals[t.ID()+"/"+key] = value
	}
	return nil
}

const (
	bigRmem = "4096 262144 16777216"
	keyRmem = "net.ipv4.tcp_rmem"
)

var podT = Target{Name: "pod web/api-0", PID: 4242, Netns: 4026532999}

func newApplier(t *testing.T, k *fakeKernel) *Applier {
	t.Helper()
	st, err := LoadStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return &Applier{Store: st, Mem: 6 << 30, ReadFn: k.read, WriteFn: k.write}
}

func newKernel() *fakeKernel {
	return &fakeKernel{vals: map[string]string{
		"node/net.core.somaxconn":             "4096",
		"node/" + KeyNetdevBacklog:            "1000",
		"node/" + keyRmem:                     "4096\t131072\t6291456",
		"node/net.netfilter.nf_conntrack_max": "131072",
		podT.ID() + "/net.core.somaxconn":     "128",
		podT.ID() + "/net.ipv4.tcp_tw_reuse":  "2",
	}}
}

func live() map[string]Target { return map[string]Target{podT.ID(): podT} }

func TestApplyAndRestore(t *testing.T) {
	k := newKernel()
	a := newApplier(t, k)
	want := []Desired{
		{Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "2000", Target: TargetNode, Experiment: "e1"},
		{Backend: BackendSysctl, Key: keyRmem, Value: bigRmem, Target: TargetNode},
		{Backend: BackendSysctl, Key: KeySomaxconn, Value: "4096", Target: podT},
	}
	// the snapshot must be on disk before any value changes
	k.onWrite = func() {
		b, err := os.ReadFile(a.Store.Path)
		if err != nil || !strings.Contains(string(b), `"original"`) {
			t.Fatalf("write before snapshot: %s %v", b, err)
		}
	}
	res := a.Reconcile(want, live(), "boot1")
	if res.Writes != 3 || len(res.Rejected) != 0 {
		t.Fatalf("apply: %+v", res)
	}
	if k.vals["node/"+keyRmem] != bigRmem || k.vals[podT.ID()+"/net.core.somaxconn"] != "4096" {
		t.Fatalf("values %v", k.vals)
	}
	// second pass: nothing to do
	if res := a.Reconcile(want, live(), "boot1"); res.Writes != 0 {
		t.Fatalf("not idempotent: %+v", res)
	}
	// a restarted agent loads the store and does not write either
	st, err := LoadStore(a.Store.Path)
	if err != nil {
		t.Fatal(err)
	}
	a2 := &Applier{Store: st, Mem: 6 << 30, ReadFn: k.read, WriteFn: k.write}
	if res := a2.Reconcile(want, live(), "boot1"); res.Writes != 0 {
		t.Fatalf("restart wrote: %+v", res)
	}
	// nothing desired: everything back to the original, store empty
	res = a2.Reconcile(nil, live(), "boot1")
	if res.Writes != 3 || len(a2.Store.Entries) != 0 {
		t.Fatalf("restore: %+v %v", res, a2.Store.Entries)
	}
	for key, v := range newKernel().vals {
		if NormalizeValue(k.vals[key]) != NormalizeValue(v) {
			t.Errorf("%s: %q, original %q", key, k.vals[key], v)
		}
	}
}

// keys outside the catalogue (swappiness) and tier C (overcommit), for refusal tests.
const (
	keySwappiness = "vm.swappiness"
	keyOvercommit = "vm.overcommit_memory"
)

func TestRejections(t *testing.T) {
	k := newKernel()
	a := newApplier(t, k)
	a.Owners = Owners{CNI: CNIFlannel}
	cases := map[string]Desired{
		"tier C":             {Backend: BackendSysctl, Key: keyOvercommit, Value: "1", Target: TargetNode},
		"tier C rp_filter":   {Backend: BackendSysctl, Key: "net.ipv4.conf.eth0.rp_filter", Value: "0", Target: TargetNode},
		"not in catalogue":   {Backend: BackendSysctl, Key: keySwappiness, Value: "10", Target: TargetNode},
		"above hard limit":   {Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "100000", Target: TargetNode},
		"conntrack > 2% RAM": {Backend: BackendSysctl, Key: "net.netfilter.nf_conntrack_max", Value: "9000000", Target: TargetNode},
		"bad format":         {Backend: BackendSysctl, Key: keyRmem, Value: "4096 1", Target: TargetNode},
		"node key in pod":    {Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "2000", Target: podT},
		"sysfs not yet":      {Backend: "sysfs", Key: KeyConntrackHash, Value: "1", Target: TargetNode},
	}
	for name, d := range cases {
		res := a.Reconcile([]Desired{d}, live(), "b")
		if res.Writes != 0 || len(res.Rejected) != 1 {
			t.Errorf("%s: %+v", name, res)
		}
	}
	if k.writes != 0 {
		t.Fatalf("%d writes for rejected values", k.writes)
	}
	if o := (Owners{CNI: CNIFlannel}).Owner("net.ipv4.conf.cni0.forwarding"); o != "cni/"+CNIFlannel {
		t.Errorf("owner %q", o)
	}
	if o := (Owners{CNI: CNICilium}).Owner("net.core.bpf_jit_enable"); o != "cni/"+CNICilium {
		t.Errorf("owner %q", o)
	}
	if o := (Owners{}).Owner("kernel.panic"); o != "kubelet" {
		t.Errorf("owner %q", o)
	}
}

func TestVerifyFailureReverts(t *testing.T) {
	k := newKernel()
	k.ignore = map[string]bool{"net.core.netdev_max_backlog": true}
	a := newApplier(t, k)
	res := a.Reconcile([]Desired{{Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "2000", Target: TargetNode}},
		live(), "b")
	if len(res.Rejected) != 1 || len(a.Store.Entries) != 0 || k.vals["node/"+KeyNetdevBacklog] != "1000" {
		t.Fatalf("%+v %v", res, k.vals)
	}
	k.ignore = nil
	k.failWrite = errors.New("EPERM")
	res = a.Reconcile([]Desired{{Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "2000", Target: TargetNode}},
		live(), "b")
	if len(res.Rejected) != 1 || len(a.Store.Entries) != 0 {
		t.Fatalf("write error: %+v", res)
	}
}

func TestForeignWriteIsAConflict(t *testing.T) {
	k := newKernel()
	a := newApplier(t, k)
	d := []Desired{{Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "2000", Target: TargetNode}}
	a.Reconcile(d, live(), "b")
	k.vals["node/"+KeyNetdevBacklog] = "5000" // someone else
	res := a.Reconcile(d, live(), "b")
	if res.Writes != 0 || len(res.Events) != 1 || res.Events[0].Reason != "Conflict" {
		t.Fatalf("%+v", res)
	}
	if res := a.Reconcile(d, live(), "b"); res.Writes != 0 || k.vals["node/"+KeyNetdevBacklog] != "5000" {
		t.Fatal("SKT must keep out of a conflicted key")
	}
	// dropping it from the spec leaves the foreign value
	a.Reconcile(nil, live(), "b")
	if k.vals["node/"+KeyNetdevBacklog] != "5000" || len(a.Store.Entries) != 0 {
		t.Fatal("foreign value must stay")
	}
	want := map[ConflictKey]uint64{{Backend: BackendSysctl, Key: KeyNetdevBacklog, Owner: OwnerForeign}: 1}
	if got := a.Conflicts(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("conflicts %v, want %v", got, want)
	}
}

func TestOwnerConflictsCountedOnce(t *testing.T) {
	a := newApplier(t, newKernel())
	a.Owners = Owners{CNI: CNIFlannel}
	d := []Desired{
		{Backend: BackendSysctl, Key: keyOvercommit, Value: "1", Target: TargetNode},
		{Backend: BackendSysctl, Key: "net.ipv4.conf.cni0.forwarding", Value: "0", Target: TargetNode},
		{Backend: BackendSysctl, Key: keySwappiness, Value: "10", Target: TargetNode}, // refused, no owner
	}
	a.Reconcile(d, live(), "b")
	a.Reconcile(d, live(), "b")
	got := a.Conflicts()
	if len(got) != 2 || got[ConflictKey{BackendSysctl, keyOvercommit, "kubelet"}] != 1 ||
		got[ConflictKey{BackendSysctl, "net.ipv4.conf.cni0.forwarding", "cni/" + CNIFlannel}] != 1 {
		t.Errorf("conflicts %v", got)
	}
}

func TestRebootReapplies(t *testing.T) {
	k := newKernel()
	a := newApplier(t, k)
	d := []Desired{{Backend: BackendSysctl, Key: KeyNetdevBacklog, Value: "2000", Target: TargetNode}}
	a.Reconcile(d, live(), "boot1")
	k.vals["node/"+KeyNetdevBacklog] = "1000" // reboot resets runtime values
	res := a.Reconcile(d, map[string]Target{}, "boot2")
	if res.Writes != 1 || k.vals["node/"+KeyNetdevBacklog] != "2000" {
		t.Fatalf("not re-applied: %+v", res)
	}
	// the node image now boots with 1500: that becomes the original
	k.vals["node/"+KeyNetdevBacklog] = "1500"
	a.Reconcile(d, map[string]Target{}, "boot3")
	a.Reconcile(nil, map[string]Target{}, "boot3")
	if k.vals["node/"+KeyNetdevBacklog] != "1500" {
		t.Fatalf("restored %q, want the image value 1500", k.vals["node/"+KeyNetdevBacklog])
	}
}

func TestGonePodIsDropped(t *testing.T) {
	k := newKernel()
	a := newApplier(t, k)
	a.Reconcile([]Desired{{Backend: BackendSysctl, Key: KeySomaxconn, Value: "4096", Target: podT}}, live(), "b")
	res := a.Reconcile(nil, map[string]Target{}, "b")
	if res.Writes != 0 || len(a.Store.Entries) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestThousandCyclesNoDrift(t *testing.T) {
	k := newKernel()
	a := newApplier(t, k)
	d := []Desired{
		{Backend: BackendSysctl, Key: KeySomaxconn, Value: "8192", Target: TargetNode},
		{Backend: BackendSysctl, Key: keyRmem, Value: bigRmem, Target: TargetNode},
		{Backend: BackendSysctl, Key: "net.ipv4.tcp_tw_reuse", Value: "1", Target: podT},
	}
	for i := range 1000 {
		if r := a.Reconcile(d, live(), "b"); r.Writes != 3 {
			t.Fatalf("cycle %d apply: %+v", i, r)
		}
		if r := a.Reconcile(nil, live(), "b"); r.Writes != 3 {
			t.Fatalf("cycle %d restore: %+v", i, r)
		}
	}
	for key, v := range newKernel().vals {
		if NormalizeValue(k.vals[key]) != NormalizeValue(v) {
			t.Errorf("drift %s: %q, original %q", key, k.vals[key], v)
		}
	}
}
