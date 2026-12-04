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

// Package agent is the SKT node agent of M1: counters-only detectors D1–D3, a capability probe and
// recommendations in observe mode. It reads /proc and /sys and never writes a kernel parameter.
package agent

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

// PodRef names a pod.
type PodRef struct {
	Namespace, Name, UID string
	Labels               map[string]string
}

func (p PodRef) String() string { return p.Namespace + "/" + p.Name }

// PodResolver maps a pod UID to its name; nil means pods are shown by UID only.
type PodResolver interface {
	Pod(uid string) (PodRef, bool)
}

// Agent samples the node every Interval and keeps the latest Report.
type Agent struct {
	Proc     string // host procfs as the agent sees it (hostPID), normally /proc
	Sys      string // sysfs, normally /sys
	Node     string
	Version  string
	Interval time.Duration
	Pods     PodResolver
	Log      logr.Logger

	mu          sync.Mutex
	series      map[string]*Series
	meta        map[string]seriesMeta
	activations map[string]int
	errors      map[string]int
	lastErr     string
	started     time.Time
	report      Report
}

type seriesMeta struct {
	ns   Netns
	host bool
}

func (a *Agent) init() {
	if a.series == nil {
		a.series = map[string]*Series{}
		a.meta = map[string]seriesMeta{}
		a.activations = map[string]int{}
		a.errors = map[string]int{}
		a.started = time.Now()
	}
}

// Run samples until ctx is done.
func (a *Agent) Run(ctx context.Context) {
	t := time.NewTicker(a.Interval)
	defer t.Stop()
	for {
		a.Sample(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Report returns a copy of the latest report.
func (a *Agent) Report() Report {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.report
}

func (a *Agent) fail(stage string, err error) {
	a.errors[stage]++
	a.lastErr = stage + ": " + err.Error()
	if a.errors[stage] <= 3 || a.errors[stage]%100 == 0 {
		a.Log.Error(err, "Could not read kernel counters", "stage", stage, "count", a.errors[stage])
	}
}

func (a *Agent) feed(at time.Time, key, detector string, m seriesMeta, counters map[string]uint64,
	gauges map[string]float64) {
	s := a.series[key]
	if s == nil {
		s = &Series{Detector: detector}
		a.series[key] = s
	}
	a.meta[key] = m
	if s.Observe(at, counters, gauges) {
		a.activations[detector]++
		a.Log.Info("Detected kernel symptom", "detector", detector, "netns", m.ns.Inode, "pod", a.podName(m.ns.PodUID),
			"rates", s.Rates)
	}
}

// Sample reads all counters once and rebuilds the report.
func (a *Agent) Sample(at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.init()
	seen := map[string]bool{}

	nss, err := ListNetns(a.Proc)
	if err != nil {
		a.fail("netns", err)
	}
	var host Netns
	for _, ns := range nss {
		if ns.Host {
			host = ns
		}
		ctr, err := readFileWith(fmt.Sprintf("%s/%d/net/netstat", a.Proc, ns.PID), ParseNetstat)
		if err != nil {
			continue // the process exited between listing and reading
		}
		key := DetListenQueue + "/" + strconv.FormatUint(ns.Inode, 10)
		seen[key] = true
		a.feed(at, key, DetListenQueue, seriesMeta{ns: ns, host: ns.Host}, ctr, nil)
	}
	hostMeta := seriesMeta{ns: host, host: true}

	if ct, err := readFileWith(a.Proc+"/1/net/stat/nf_conntrack", ParseConntrackStat); err == nil {
		g := map[string]float64{}
		count, err1 := readUint(sysctlPath(a.Proc, "net.netfilter.nf_conntrack_count"))
		limit, err2 := readUint(sysctlPath(a.Proc, KeyConntrackMax))
		if err1 == nil && err2 == nil && limit > 0 {
			g[GaugeCtFill] = float64(count) / float64(limit)
		}
		seen[DetConntrack] = true
		a.feed(at, DetConntrack, DetConntrack, hostMeta, ct, g)
	} else if !os.IsNotExist(err) {
		a.fail("conntrack", err)
	}

	if sn, err := readFileWith(a.Proc+"/1/net/softnet_stat", ParseSoftnet); err == nil {
		seen[DetSoftnet] = true
		a.feed(at, DetSoftnet, DetSoftnet,
			hostMeta, map[string]uint64{CtrSoftnetDropped: sn.Dropped, CtrTimeSqueeze: sn.TimeSqueeze}, nil)
	} else {
		a.fail("softnet", err)
	}

	for k := range a.series {
		if !seen[k] {
			delete(a.series, k)
			delete(a.meta, k)
		}
	}
	a.report = a.build(at, len(nss))
}

func (a *Agent) podName(uid string) string {
	if uid == "" {
		return ""
	}
	if a.Pods != nil {
		if p, ok := a.Pods.Pod(uid); ok {
			return p.String()
		}
	}
	return "uid:" + uid
}

func (a *Agent) build(at time.Time, namespaces int) Report {
	kernel, _ := readString(a.Proc + "/sys/kernel/osrelease")
	_, btfErr := os.Stat(a.Sys + "/kernel/btf/vmlinux")
	r := Report{
		Node: a.Node, AgentVersion: a.Version, Mode: "observe", Kernel: kernel, BTF: btfErr == nil,
		CountersOnly: true, Started: a.started, Updated: at, IntervalSeconds: a.Interval.Seconds(),
		Namespaces: namespaces, Activations: map[string]int{}, Errors: map[string]int{}, LastError: a.lastErr,
		Capabilities: a.probe(),
	}
	for d := range Rules {
		r.Activations[d] = a.activations[d]
	}
	maps.Copy(r.Errors, a.errors)
	keys := make([]string, 0, len(a.series))
	for k := range a.series {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		s, m := a.series[k], a.meta[k]
		if !s.Active && (s.LastAbove.IsZero() || at.Sub(s.LastAbove) > RecentWindow) {
			continue
		}
		sym := Symptom{
			Detector: s.Detector, Scope: ScopeNode, Netns: m.ns.Inode, Active: s.Active, LastAbove: s.LastAbove,
			Rates: s.Rates, Gauges: s.Gauges,
		}
		if !m.host {
			sym.Scope, sym.Pod = ScopeNetns, a.podName(m.ns.PodUID)
		}
		if s.Active {
			since := s.Since
			sym.Since = &since
			r.Recommendations = append(r.Recommendations, a.recommend(s, m, sym.Pod)...)
		}
		r.Symptoms = append(r.Symptoms, sym)
	}
	return r
}

// probe is the M1 capability map: does each catalogue parameter exist, and its host value.
func (a *Agent) probe() []Capability {
	out := make([]Capability, 0, len(Catalogue))
	for _, p := range Catalogue {
		c := Capability{Backend: p.Backend, Key: p.Key, Scope: p.Scope}
		path := sysctlPath(a.Proc, p.Key)
		if p.Backend == BackendSysfs {
			path = a.Sys + "/" + p.Key
		}
		if v, err := readString(path); err == nil {
			c.Exists, c.Value = true, v
		}
		switch {
		case !c.Exists && p.Detector == DetConntrack:
			c.Note = "nf_conntrack not loaded"
		case p.Scope == ScopeNetns:
			c.Note = "one value per pod network namespace; host value shown"
		}
		out = append(out, c)
	}
	return out
}

func (a *Agent) currentValue(p Param, m seriesMeta) (uint64, error) {
	if p.Backend == BackendSysfs {
		return readUint(a.Sys + "/" + p.Key)
	}
	if p.Scope == ScopeNetns && !m.host {
		v, err := ReadSysctlIn(a.Proc, m.ns.PID, p.Key)
		if err != nil {
			return 0, err
		}
		return strconv.ParseUint(v, 10, 64)
	}
	return readUint(sysctlPath(a.Proc, p.Key))
}

func (a *Agent) step(p Param, m seriesMeta, pod, reason string, hi uint64) (Recommendation, bool) {
	cur, err := a.currentValue(p, m)
	if err != nil {
		a.fail("recommend", fmt.Errorf("%s: %w", p.Key, err))
		return Recommendation{}, false
	}
	if hi == 0 {
		hi = p.Max
	}
	to, ok := NextStep(cur, p.Min, hi)
	if !ok {
		return Recommendation{}, false
	}
	scope := p.Scope
	if m.host {
		scope, pod = ScopeNode, ""
	}
	return Recommendation{
		Detector: p.Detector, Tier: "A", Backend: p.Backend, Key: p.Key, Scope: scope, Pod: pod,
		From: strconv.FormatUint(cur, 10), To: strconv.FormatUint(to, 10), Reason: reason,
	}, true
}

func (a *Agent) recommend(s *Series, m seriesMeta, pod string) []Recommendation {
	var out []Recommendation
	add := func(key, reason string, hi uint64) {
		p, _ := ParamFor(key)
		if r, ok := a.step(p, m, pod, reason, hi); ok {
			out = append(out, r)
		}
	}
	r := s.Rates
	switch s.Detector {
	case DetListenQueue:
		why := fmt.Sprintf("listen queue overflows %.0f/s, drops %.0f/s", r[CtrListenOverflows], r[CtrListenDrops])
		add(KeySomaxconn, why, 0)
		add(KeySynBacklog, why, 0)
	case DetConntrack:
		mem, err := readFileWith(a.Proc+"/meminfo", ParseMemTotal)
		if err != nil {
			a.fail("recommend", err)
			return nil
		}
		limit := ConntrackCap(mem)
		why := fmt.Sprintf("conntrack drops %.0f/s, table %.0f%% full",
			r[CtrCtDrop]+r[CtrCtEarlyDrop]+r[CtrCtInsertFailed], 100*s.Gauges[GaugeCtFill])
		before := len(out)
		add(KeyConntrackMax, why, limit)
		if len(out) > before {
			newMax, _ := strconv.ParseUint(out[len(out)-1].To, 10, 64)
			add(KeyConntrackHash, "hash buckets = nf_conntrack_max / 4", newMax/4)
		}
	case DetSoftnet:
		if r[CtrSoftnetDropped] >= 1 {
			add(KeyNetdevBacklog, fmt.Sprintf("backlog drops %.0f/s", r[CtrSoftnetDropped]), 0)
		}
		if r[CtrTimeSqueeze] >= 50 {
			add(KeyNetdevBudget, fmt.Sprintf("NAPI budget ran out %.0f/s", r[CtrTimeSqueeze]), 0)
		}
	}
	return out
}

// Snapshot is what the metrics collector reads.
type Snapshot struct {
	Report Report
	Series []SeriesView
}

// SeriesView is one series for metrics.
type SeriesView struct {
	Detector string
	Netns    uint64
	Pod      string
	Active   bool
	Rates    map[string]float64
}

// Snapshot returns the report and all series, including quiet ones, for metrics.
func (a *Agent) Snapshot() Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := Snapshot{Report: a.report}
	for k, s := range a.series {
		m := a.meta[k]
		pod := ""
		if !m.host {
			pod = a.podName(m.ns.PodUID)
		}
		out.Series = append(out.Series, SeriesView{
			Detector: s.Detector, Netns: m.ns.Inode, Pod: pod, Active: s.Active, Rates: s.Rates,
		})
	}
	return out
}
