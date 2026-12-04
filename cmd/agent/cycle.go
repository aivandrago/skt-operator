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

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hypersurgery.dev/skt-operator/internal/agent"
)

type kvList []string

func (k *kvList) String() string     { return strings.Join(*k, ",") }
func (k *kvList) Set(v string) error { *k = append(*k, v); return nil }

// cycle is the M2 exit check "apply/revert 1000 cycles without drift": it applies the given values,
// restores them, N times, with the same Applier the agent uses, then compares every value with the one
// read before the first cycle. Runs on a node as root, outside Kubernetes.
//
//	skt-agent cycle -n 1000 -set net.core.netdev_max_backlog=2000 -pod-pid 1234 -pod-set net.core.somaxconn=8192
func cycle(args []string) int {
	fs := flag.NewFlagSet("cycle", flag.ExitOnError)
	n := fs.Int("n", 1000, "apply/restore cycles")
	proc := fs.String("proc", "/proc", "procfs")
	state := fs.String("state", "/run/skt-cycle/state.json", "snapshot store for this run (not the agent's)")
	podPID := fs.Int("pod-pid", 0, "a process in a pod's network namespace, for -pod-set")
	var nodeSet, podSet kvList
	fs.Var(&nodeSet, "set", "key=value in the host namespace (repeatable)")
	fs.Var(&podSet, "pod-set", "key=value in the namespace of -pod-pid (repeatable)")
	_ = fs.Parse(args)

	_ = os.Remove(*state)
	st, err := agent.LoadStore(*state)
	if err != nil {
		return fail(err)
	}
	mem, _ := readMem(*proc)
	a := &agent.Applier{Proc: *proc, Store: st, Mem: mem}

	pod := agent.Target{Name: fmt.Sprintf("pod pid %d", *podPID), PID: *podPID, Netns: 1}
	live := map[string]agent.Target{pod.ID(): pod}
	var desired []agent.Desired
	for _, set := range []struct {
		kv kvList
		t  agent.Target
	}{{nodeSet, agent.TargetNode}, {podSet, pod}} {
		for _, kv := range set.kv {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fail(fmt.Errorf("want key=value: %q", kv))
			}
			desired = append(desired, agent.Desired{Backend: agent.BackendSysctl, Key: k, Value: v, Target: set.t})
		}
	}
	if len(podSet) > 0 && *podPID == 0 {
		return fail(fmt.Errorf("-pod-set needs -pod-pid"))
	}

	before := map[string]string{}
	for _, d := range desired {
		v, err := readTarget(*proc, d.Target, d.Key)
		if err != nil {
			return fail(err)
		}
		before[d.Target.Name+" "+d.Key] = v
	}
	boot := agent.BootID(*proc)
	start := time.Now()
	writes := 0
	for i := range *n {
		r := a.Reconcile(desired, live, boot)
		if len(r.Rejected) > 0 || r.Writes != len(desired) {
			return fail(fmt.Errorf("cycle %d apply: %d writes, rejected %+v", i, r.Writes, r.Rejected))
		}
		r2 := a.Reconcile(nil, live, boot)
		if r2.Writes != len(desired) || len(st.Entries) != 0 {
			return fail(fmt.Errorf("cycle %d restore: %d writes, %d entries left", i, r2.Writes, len(st.Entries)))
		}
		writes += r.Writes + r2.Writes
	}
	drift := 0
	for _, d := range desired {
		v, err := readTarget(*proc, d.Target, d.Key)
		if err != nil {
			return fail(err)
		}
		id := d.Target.Name + " " + d.Key
		status := "same"
		if v != before[id] {
			status = "DRIFT"
			drift++
		}
		fmt.Printf("%-40s %-28s before %-22q after %-22q %s\n", d.Target.Name, d.Key, before[id], v, status)
	}
	_ = os.RemoveAll(filepath.Dir(*state))
	verdict := "PASS"
	if drift > 0 {
		verdict = "FAIL"
	}
	fmt.Printf("CYCLE %s cycles=%d values=%d writes=%d drift=%d elapsed=%s\n", verdict, *n, len(desired), writes, drift,
		time.Since(start).Round(time.Millisecond))
	if drift > 0 {
		return 1
	}
	return 0
}

func readTarget(proc string, t agent.Target, key string) (string, error) {
	if t.Host {
		b, err := os.ReadFile(proc + "/sys/" + strings.ReplaceAll(key, ".", "/"))
		return agent.NormalizeValue(string(b)), err
	}
	v, err := agent.ReadSysctlIn(proc, t.PID, key)
	return agent.NormalizeValue(v), err
}

func readMem(proc string) (uint64, error) {
	f, err := os.Open(proc + "/meminfo")
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return agent.ParseMemTotal(f)
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "skt-agent cycle:", err)
	return 2
}
