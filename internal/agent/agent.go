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

// Package agent is the SKT node agent: detectors D1–D6, a capability probe, recommendations, and (apply.go)
// the applier that holds the values a NodeTuningState asks for.
package agent

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"hypersurgery.dev/skt-operator/internal/bpf"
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

// BPFSource is the loaded eBPF probes (internal/bpf); nil means counters-only.
type BPFSource interface {
	Stats() (map[uint64]bpf.Stats, error)
	Prune(live map[uint64]bool) error
}

// minRetransSamples: below this many sampled retransmits in a window the D6 gauges keep their last values.
const minRetransSamples = 10

// Agent samples the node every Interval and keeps the latest Report.
type Agent struct {
	Proc     string // host procfs as the agent sees it (hostPID), normally /proc
	Sys      string // sysfs, normally /sys
	Node     string
	Version  string
	Interval time.Duration
	Pods     PodResolver
	Log      logr.Logger
	BPF      BPFSource
	// Conflicts reports the applier's conflict counts for /metrics; nil in observe-only mode.
	Conflicts func() map[ConflictKey]uint64

	mu          sync.Mutex
	series      map[string]*Series
	meta        map[string]seriesMeta
	notes       map[string]string
	bpfPrev     map[uint64]bpf.Stats
	bpfGauges   map[uint64]map[string]float64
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
		a.notes = map[string]string{}
		a.bpfPrev = map[uint64]bpf.Stats{}
		a.bpfGauges = map[uint64]map[string]float64{}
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
	var bstats map[uint64]bpf.Stats
	if a.BPF != nil {
		if bstats, err = a.BPF.Stats(); err != nil {
			a.fail("ebpf", err)
		}
	}
	live := map[uint64]bool{}
	var host Netns
	for _, ns := range nss {
		live[ns.Inode] = true
		if ns.Host {
			host = ns
		}
		ctr, err := readFileWith(fmt.Sprintf("%s/%d/net/netstat", a.Proc, ns.PID), ParseNetstat)
		if err != nil {
			continue // the process exited between listing and reading
		}
		if snmp, err := readFileWith(fmt.Sprintf("%s/%d/net/snmp", a.Proc, ns.PID), ParseNetstat); err == nil {
			maps.Copy(ctr, snmp)
		}
		g6 := a.bpfFeed(ns.Inode, bstats, ctr)
		m := seriesMeta{ns: ns, host: ns.Host}
		ino := strconv.FormatUint(ns.Inode, 10)
		for _, d := range netnsDetectors {
			key := d + "/" + ino
			seen[key] = true
			var g map[string]float64
			switch d {
			case DetEphemeralPorts:
				g = a.timeWait(key, m)
			case DetRetransmits:
				g = g6
			}
			a.feed(at, key, d, m, ctr, g)
		}
	}
	for ino := range a.bpfPrev {
		if !live[ino] {
			delete(a.bpfPrev, ino)
			delete(a.bpfGauges, ino)
		}
	}
	if a.BPF != nil && len(nss) > 0 {
		if err := a.BPF.Prune(live); err != nil {
			a.fail("ebpf", err)
		}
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
			delete(a.notes, k)
		}
	}
	a.report = a.build(at, len(nss))
}

// bpfFeed adds the eBPF counter of a namespace to its counters and returns its D6 gauges: the median
// RTT and the window-limited share of the retransmits sampled since the last sample.
func (a *Agent) bpfFeed(ino uint64, stats map[uint64]bpf.Stats, ctr map[string]uint64) map[string]float64 {
	if a.BPF == nil || stats == nil {
		return nil
	}
	cur := stats[ino] // zero while the namespace had no event
	ctr[CtrEaddrnotavail] = cur.Eaddrnotavail
	prev, had := a.bpfPrev[ino]
	a.bpfPrev[ino] = cur
	if had && cur.Retrans >= prev.Retrans && cur.Retrans-prev.Retrans >= minRetransSamples {
		n := cur.Retrans - prev.Retrans
		hist := make([]uint64, bpf.RTTBuckets)
		for i := range hist {
			hist[i] = cur.RTT[i] - min(prev.RTT[i], cur.RTT[i])
		}
		a.bpfGauges[ino] = map[string]float64{
			GaugeRTTms:      bpf.MedianRTTms(hist),
			GaugeWndLimited: float64(cur.WndLimited-min(prev.WndLimited, cur.WndLimited)) / float64(n),
		}
	}
	return a.bpfGauges[ino]
}

// netnsDetectors read the per-namespace TCP counters (netstat + snmp); D2 and D3 are node-wide.
var netnsDetectors = []string{DetListenQueue, DetEphemeralPorts, DetSocketMemory, DetRetransmits}

// twMinForRange: below this many TIME_WAIT sockets to one destination the port range is not read (a
// netns switch per namespace and sample would cost more than it tells).
const twMinForRange = 256

// timeWait returns the D4 gauge: TIME_WAIT sockets to the busiest destination over the size of the
// namespace's ephemeral port range.
func (a *Agent) timeWait(key string, m seriesMeta) map[string]float64 {
	var tw TimeWait
	for _, f := range []string{"tcp", "tcp6"} {
		path := fmt.Sprintf("%s/%d/net/%s", a.Proc, m.ns.PID, f)
		_, err := readFileWith(path, func(r io.Reader) (struct{}, error) { return struct{}{}, ParseTCPTable(r, &tw) })
		if err != nil && !os.IsNotExist(err) {
			a.fail("tcp-table", err)
		}
	}
	dest, n := tw.Busiest()
	delete(a.notes, key)
	if n < twMinForRange {
		return map[string]float64{GaugeTWDestRatio: 0}
	}
	p, _ := ParamFor(KeyPortRange)
	v, err := a.currentString(p, m)
	if err != nil {
		a.fail("port-range", err)
		return nil
	}
	lo, hi, err := ParsePortRange(v)
	if err != nil || hi < lo {
		a.fail("port-range", fmt.Errorf("%q: %v", v, err))
		return nil
	}
	ratio := float64(n) / float64(hi-lo+1)
	a.notes[key] = fmt.Sprintf("TIME_WAIT to %s: %d of %d local ports", dest, n, hi-lo+1)
	return map[string]float64{GaugeTWDestRatio: ratio}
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
		CountersOnly: a.BPF == nil, Started: a.started, Updated: at, IntervalSeconds: a.Interval.Seconds(),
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
			Rates: s.Rates, Gauges: s.Gauges, Note: a.notes[k],
		}
		if s.Detector == DetRetransmits && s.Gauges[GaugeRTTms] == 0 {
			sym.Note = "RTT and window limits need the eBPF probe; no change is proposed without them"
			if a.BPF != nil {
				sym.Note = "too few retransmits sampled for an RTT yet"
			}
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

// currentString reads a parameter where the series lives: a pod netns for netns parameters of a pod
// series, the host otherwise. Whitespace is normalised ("4096\t87380\t6291456" → "4096 87380 6291456").
func (a *Agent) currentString(p Param, m seriesMeta) (string, error) {
	var v string
	var err error
	switch {
	case p.Backend == BackendSysfs:
		v, err = readString(a.Sys + "/" + p.Key)
	case p.Scope == ScopeNetns && !m.host:
		v, err = ReadSysctlIn(a.Proc, m.ns.PID, p.Key)
	default:
		v, err = readString(sysctlPath(a.Proc, p.Key))
	}
	return strings.Join(strings.Fields(v), " "), err
}

func (a *Agent) currentValue(p Param, m seriesMeta) (uint64, error) {
	v, err := a.currentString(p, m)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(v, 10, 64)
}

// rec builds a recommendation; a node parameter is proposed for the node even from a pod's series.
func rec(p Param, m seriesMeta, pod, reason, from, to string) Recommendation {
	scope := p.Scope
	if m.host || p.Scope == ScopeNode {
		scope, pod = ScopeNode, ""
	}
	return Recommendation{Detector: p.Detector, Tier: "A", Backend: p.Backend, Key: p.Key, Scope: scope, Pod: pod,
		From: from, To: to, Reason: reason}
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
	return rec(p, m, pod, reason, strconv.FormatUint(cur, 10), strconv.FormatUint(to, 10)), true
}

// change proposes a non-numeric or multi-value parameter: next computes the new value from the current
// one, or returns false when there is nothing to change.
func (a *Agent) change(key string, m seriesMeta, pod, reason string, next func(cur string) (string, bool)) (
	Recommendation, bool) {
	p, _ := ParamFor(key)
	cur, err := a.currentString(p, m)
	if err != nil {
		if !os.IsNotExist(err) {
			a.fail("recommend", fmt.Errorf("%s: %w", key, err))
		}
		return Recommendation{}, false
	}
	to, ok := next(cur)
	if !ok || to == cur {
		return Recommendation{}, false
	}
	return rec(p, m, pod, reason, cur, to), true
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
	default:
		out = a.recommendM4(s, m, pod)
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
