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

package gpu

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

// PodRef is a container a GPU is allocated to.
type PodRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Container string `json:"container,omitempty"`
}

// Key is "namespace/name".
func (p PodRef) Key() string { return p.Namespace + "/" + p.Name }

// PodLister maps GPU UUIDs to the pods they are allocated to (kubelet PodResources API).
type PodLister interface {
	GPUPods(ctx context.Context) (map[string][]PodRef, error)
}

// Agent samples every GPU of the node, runs the detectors and keeps the latest Report. It never writes to a
// GPU: the Library and Device interfaces have no write calls.
type Agent struct {
	Lib      Library    // nil: NVML unavailable
	DCGM     DCGMSource // nil: no DCGM exporter configured
	XIDs     XIDSource  // nil: kernel log not read
	Pods     PodLister  // nil: no PodResources socket
	Node     string
	Version  string
	Interval time.Duration // default DefaultInterval
	Now      func() time.Time
	Log      logr.Logger

	mu        sync.Mutex
	started   time.Time
	nvmlUp    bool
	nvmlErr   string
	driver    string
	cuda      string
	gpus      []*gpuState
	orphans   map[string][]XIDEvent // XIDs of a bus NVML does not list (a GPU that fell off the bus)
	sources   Sources
	since     map[string]time.Time // finding key → first seen
	idle      map[PodRef]float64   // seconds an allocated GPU was idle, per pod (container dropped)
	xidTotals map[[2]string]int    // {gpu, class} → XIDs seen
	errors    map[string]int
	lastErr   string
	report    Report
	lastAt    time.Time
}

type gpuState struct {
	dev       Device
	inv       Inventory
	caps      map[string]string
	ring      *ring
	pods      []PodRef
	podsKey   string
	podsSince time.Time
	xids      []XIDEvent
	detectors map[string]string
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Agent) interval() time.Duration {
	if a.Interval > 0 {
		return a.Interval
	}
	return DefaultInterval
}

func (a *Agent) fail(stage string, err error) {
	if a.errors == nil {
		a.errors = map[string]int{}
	}
	a.errors[stage]++
	a.lastErr = stage + ": " + err.Error()
}

// initNVML opens NVML and reads the inventory once; while it fails, every sample tries again (the driver
// container of the GPU Operator may start after the agent). Called with a.mu held.
func (a *Agent) initNVML() {
	if a.nvmlUp {
		return
	}
	if a.Lib == nil {
		a.nvmlErr = "no NVML library configured"
		return
	}
	if err := a.Lib.Init(); err != nil {
		if a.nvmlErr == "" {
			a.Log.Info("Running without NVML: could not initialise it", "error", err.Error())
		}
		a.nvmlErr = err.Error()
		return
	}
	n, err := a.Lib.DeviceCount()
	if err != nil {
		a.nvmlErr = "device count: " + err.Error()
		_ = a.Lib.Shutdown()
		return
	}
	a.nvmlUp, a.nvmlErr = true, ""
	if v, err := a.Lib.DriverVersion(); err == nil {
		a.driver = v
	}
	if v, err := a.Lib.CUDADriverVersion(); err == nil && v > 0 {
		a.cuda = fmt.Sprintf("%d.%d", v/1000, v%1000/10)
	}
	size := int(LongWindow/a.interval()) + 2
	for i := range n {
		d, err := a.Lib.DeviceByIndex(i)
		if err != nil {
			a.fail("inventory", fmt.Errorf("GPU %d: %w", i, err))
			continue
		}
		caps := map[string]string{}
		inv, err := ReadInventory(d, i, caps)
		if err != nil {
			a.fail("inventory", fmt.Errorf("GPU %d: %w", i, err))
			continue
		}
		a.gpus = append(a.gpus, &gpuState{dev: d, inv: inv, caps: caps, ring: newRing(size)})
	}
	a.Log.Info("Initialised NVML", "driver", a.driver, "cuda", a.cuda, "gpus", len(a.gpus))
}

// Close shuts NVML down.
func (a *Agent) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nvmlUp {
		_ = a.Lib.Shutdown()
		a.nvmlUp = false
	}
}

// Run samples every Interval until ctx is done.
func (a *Agent) Run(ctx context.Context) {
	t := time.NewTicker(a.interval())
	defer t.Stop()
	for {
		a.Sample(ctx)
		select {
		case <-ctx.Done():
			a.Close()
			return
		case <-t.C:
		}
	}
}

// Sample takes one sample of every source and GPU, runs the detectors and updates the report.
func (a *Agent) Sample(ctx context.Context) {
	now := a.now()
	dcgm, dcgmState := a.scrapeDCGM(ctx)
	pods, podsState := a.listPods(ctx)
	var xids []XIDEvent
	xidState := SourceState{State: SourceDisabled}
	if a.XIDs != nil {
		xids = a.XIDs.Drain()
		xidState = kernelLogState(a.XIDs.State())
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.started.IsZero() {
		a.started = now
		a.since, a.idle, a.xidTotals, a.orphans = map[string]time.Time{}, map[PodRef]float64{}, map[[2]string]int{},
			map[string][]XIDEvent{}
	}
	if dcgmState.State == SourceUnavailable {
		a.fail("dcgm", fmt.Errorf("%s", dcgmState.Detail))
	}
	if podsState.State == SourceUnavailable {
		a.fail("podresources", fmt.Errorf("%s", podsState.Detail))
	}
	a.initNVML()
	nvmlState := SourceState{State: SourceOK}
	if !a.nvmlUp {
		nvmlState = SourceState{State: SourceUnavailable, Detail: a.nvmlErr}
	}
	a.sources = Sources{NVML: nvmlState, DCGM: dcgmState, PodResources: podsState, KernelLog: xidState}

	byBus := map[string]*gpuState{}
	for _, g := range a.gpus {
		byBus[NormalizeBusID(g.inv.PCIBusID)] = g
	}
	for _, x := range xids {
		if g, ok := byBus[x.BusID]; ok {
			g.xids = append(g.xids, x)
			a.xidTotals[[2]string{g.inv.UUID, x.Class}]++
		} else {
			a.orphans[x.BusID] = append(a.orphans[x.BusID], x)
			a.xidTotals[[2]string{"PCI:" + x.BusID, x.Class}]++
		}
		a.Log.Info("Found XID in the kernel log", "xid", x.XID, "class", x.Class, "bus", x.BusID)
	}

	dt := a.interval().Seconds()
	if !a.lastAt.IsZero() {
		dt = min(now.Sub(a.lastAt).Seconds(), 2*a.interval().Seconds())
	}
	a.lastAt = now
	var findings []Finding
	livePods := map[PodRef]bool{}
	for _, g := range a.gpus {
		s := ReadSample(g.dev, now, g.caps)
		if v, ok := dcgm[g.inv.UUID]; ok {
			s.SMActive, s.DRAMActive, s.TensorActive = v.SMActive, v.DRAMActive, v.TensorActive
			if !s.EnergyMJ.OK && v.EnergyMJ.OK {
				s.EnergyMJ = Some(uint64(v.EnergyMJ.V))
			}
		}
		g.ring.push(s)
		if podsState.State == SourceOK {
			g.setPods(pods[g.inv.UUID], now)
		}
		for _, p := range g.pods {
			ref := PodRef{Namespace: p.Namespace, Name: p.Name}
			livePods[ref] = true
			if idleNow(s) {
				a.idle[ref] += dt
			} else if _, ok := a.idle[ref]; !ok {
				a.idle[ref] = 0
			}
		}
		g.xids = slices.DeleteFunc(g.xids, func(x XIDEvent) bool { return now.Sub(x.At) > HealthWindow })
		findings = append(findings, a.detect(g, s, now, podsState.State == SourceOK)...)
	}
	maps.DeleteFunc(a.idle, func(p PodRef, _ float64) bool { return !livePods[p] })
	for bus, xs := range a.orphans {
		xs = slices.DeleteFunc(xs, func(x XIDEvent) bool { return now.Sub(x.At) > HealthWindow })
		if len(xs) == 0 {
			delete(a.orphans, bus)
			continue
		}
		a.orphans[bus] = xs
		for _, r := range DetectHealth(Sample{}, xs, now) {
			findings = append(findings, a.finding(DetHealth, r, "PCI:"+bus, -1, "", nil, now))
		}
	}
	slices.SortFunc(findings, CompareFindings)
	keep := map[string]bool{}
	for _, f := range findings {
		keep[findingKey(f.Detector, f.GPU, f.Class)] = true
	}
	maps.DeleteFunc(a.since, func(k string, _ time.Time) bool { return !keep[k] })
	a.report = a.buildReport(now, findings)
}

// idleNow: an allocated GPU counts as idle in this sample for hs_skt_gpu_idle_seconds_total.
func idleNow(s Sample) bool {
	switch {
	case s.SMActive.OK:
		return s.SMActive.V < IdleSMActive
	case s.Util.OK:
		return float64(s.Util.V.GPU) < IdleUtilization
	}
	return false
}

func (g *gpuState) setPods(refs []PodRef, now time.Time) {
	keys := make([]string, 0, len(refs))
	for _, r := range refs {
		keys = append(keys, r.Key())
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	key := strings.Join(keys, ",")
	if key != g.podsKey || g.podsSince.IsZero() {
		g.podsKey, g.podsSince = key, now
	}
	g.pods = refs
}

func (g *gpuState) podKeys() []string {
	if g.podsKey == "" {
		return nil
	}
	return strings.Split(g.podsKey, ",")
}

func (a *Agent) detect(g *gpuState, s Sample, now time.Time, mapped bool) []Finding {
	iv := a.interval()
	short := g.ring.since(now.Add(-ShortWindow + iv/2))
	idleFrom := now.Add(-LongWindow + iv/2)
	if g.podsSince.After(idleFrom) {
		idleFrom = g.podsSince
	}
	results := map[string]Result{
		DetPowerThrottle:  DetectPowerThrottle(short, iv),
		DetThermal:        DetectThermal(short, iv),
		DetPCIeLink:       DetectPCIeLink(short, iv),
		DetMemoryHeadroom: DetectMemoryHeadroom(short, iv),
	}
	if mapped {
		results[DetIdleAllocation] = DetectIdle(g.ring.since(idleFrom), g.podsKey != "", iv)
	} else {
		results[DetIdleAllocation] = quiet(insufficient + "no pod mapping (PodResources API)")
	}
	health := DetectHealth(s, g.xids, now)
	g.detectors = map[string]string{DetHealth: StatusOK}
	if len(health) > 0 {
		g.detectors[DetHealth] = StatusActive
	}
	var out []Finding
	for _, r := range health {
		out = append(out, a.finding(DetHealth, r, g.inv.UUID, g.inv.Index, g.inv.Name, g.podKeys(), now))
	}
	for det, r := range results {
		g.detectors[det] = r.Status
		if r.Fired {
			out = append(out, a.finding(det, r, g.inv.UUID, g.inv.Index, g.inv.Name, g.podKeys(), now))
		}
	}
	return out
}

func findingKey(det, gpuID, class string) string { return det + "/" + gpuID + "/" + class }

func (a *Agent) finding(det string, r Result, gpuID string, index int, product string, pods []string,
	now time.Time) Finding {
	key := findingKey(det, gpuID, r.Class)
	since, ok := a.since[key]
	if !ok {
		since = now
		a.since[key] = now
	}
	tier := TierB
	switch det {
	case DetPowerThrottle:
		tier = TierA
	case DetHealth:
		tier = TierReport
	}
	return Finding{Detector: det, Name: DetectorNames[det], GPU: gpuID, Index: index, Product: product, Pods: pods,
		Tier: tier, Class: r.Class, Since: since, Evidence: r.Evidence, Note: r.Note, Recommendation: r.Rec}
}

func (a *Agent) scrapeDCGM(ctx context.Context) (map[string]DCGMValues, SourceState) {
	if a.DCGM == nil {
		return nil, SourceState{State: SourceDisabled}
	}
	cctx, cancel := context.WithTimeout(ctx, min(a.interval()/2, 5*time.Second))
	defer cancel()
	v, err := a.DCGM.Scrape(cctx)
	if err != nil {
		return nil, SourceState{State: SourceUnavailable, Detail: err.Error()}
	}
	if len(v) == 0 {
		return v, SourceState{State: SourceOK, Detail: "no GPU series with a UUID label"}
	}
	return v, SourceState{State: SourceOK}
}

func (a *Agent) listPods(ctx context.Context) (map[string][]PodRef, SourceState) {
	if a.Pods == nil {
		return nil, SourceState{State: SourceDisabled}
	}
	cctx, cancel := context.WithTimeout(ctx, min(a.interval()/2, 5*time.Second))
	defer cancel()
	m, err := a.Pods.GPUPods(cctx)
	if err != nil {
		return nil, SourceState{State: SourceUnavailable, Detail: err.Error()}
	}
	return m, SourceState{State: SourceOK}
}

func kernelLogState(s string) SourceState {
	switch {
	case s == "kmsg" || s == "syslog":
		return SourceState{State: SourceOK, Detail: s}
	case strings.HasPrefix(s, "unavailable"):
		return SourceState{State: SourceUnavailable, Detail: strings.TrimPrefix(strings.TrimPrefix(s, "unavailable"), ": ")}
	}
	return SourceState{State: s}
}

// buildReport is called with a.mu held.
func (a *Agent) buildReport(now time.Time, findings []Finding) Report {
	r := Report{Node: a.Node, AgentVersion: a.Version, Mode: "observe", Driver: a.driver, CUDA: a.cuda,
		Sources: a.sources, Started: a.started, Updated: now, IntervalSeconds: a.interval().Seconds(),
		GPUs: []GPUReport{}, Findings: findings, LastError: a.lastErr}
	if r.Findings == nil {
		r.Findings = []Finding{}
	}
	if len(a.errors) > 0 {
		r.Errors = maps.Clone(a.errors)
	}
	for _, g := range a.gpus {
		gr := GPUReport{Index: g.inv.Index, UUID: g.inv.UUID, Name: g.inv.Name, Architecture: g.inv.Architecture,
			PCIBusID: g.inv.PCIBusID, Virtualization: g.inv.Virtualization, Pods: g.podKeys(),
			Capabilities: maps.Clone(g.caps), Detectors: maps.Clone(g.detectors)}
		if g.inv.MinorNumber.OK {
			gr.MinorNumber = &g.inv.MinorNumber.V
		}
		if s, ok := g.ring.last(); ok {
			gr.Persistence, gr.MIG = ptr(s.Persistence), ptr(s.MIG)
			gr.PowerLimitW, gr.PowerDefaultW = optWatts(s.LimitMW), optWatts(s.DefaultMW)
			gr.PowerMinW, gr.PowerMaxW = optWatts(s.MinMW), optWatts(s.MaxMW)
			gr.Reading = reading(s)
		}
		r.GPUs = append(r.GPUs, gr)
	}
	return r
}

func ptr[T any](o Opt[T]) *T {
	if !o.OK {
		return nil
	}
	v := o.V
	return &v
}

func optWatts(o Opt[uint32]) float64 {
	if !o.OK {
		return 0
	}
	return watts(o.V)
}

func reading(s Sample) *Reading {
	r := &Reading{TemperatureC: ptr(s.TempC), SlowdownC: ptr(s.SlowdownC), SMClockMHz: ptr(s.SMMHz),
		SMClockMaxMHz: ptr(s.SMMaxMHz), PCIeTXKBps: ptr(s.TXKBps), PCIeRXKBps: ptr(s.RXKBps), PCIeReplays: ptr(s.Replays),
		SMActive: ptr(s.SMActive), DRAMActive: ptr(s.DRAMActive), TensorActive: ptr(s.TensorActive),
		RetiredPending: ptr(s.RetiredPend), RowRemap: ptr(s.Rows)}
	if s.PowerMW.OK {
		w := watts(s.PowerMW.V)
		r.PowerW = &w
	}
	if s.EnergyMJ.OK {
		j := float64(s.EnergyMJ.V) / 1000
		r.EnergyJ = &j
	}
	if s.Util.OK {
		r.UtilizationGPU, r.UtilizationMem = &s.Util.V.GPU, &s.Util.V.Memory
	}
	if s.Mem.OK {
		r.MemoryUsedBytes, r.MemoryTotal = &s.Mem.V.Used, &s.Mem.V.Total
	}
	if s.Gen.OK && s.Width.OK {
		r.PCIeLink = fmt.Sprintf("Gen%d x%d (max Gen%d x%d)", s.Gen.V, s.Width.V, s.GenMax.V, s.WidthMax.V)
	}
	if s.Reasons.OK {
		for _, n := range ReasonNames {
			if s.Reasons.V&n.Bit != 0 {
				r.ClockReasons = append(r.ClockReasons, n.Name)
			}
		}
	}
	return r
}

// Report returns a copy of the latest report.
func (a *Agent) Report() Report {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.report
}

// snapshot is what the metrics collector reads, under one lock.
type snapshot struct {
	report    Report
	samples   map[string]Sample // by UUID
	idle      map[PodRef]float64
	xidTotals map[[2]string]int
}

func (a *Agent) snapshot() snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := snapshot{report: a.report, samples: map[string]Sample{}, idle: maps.Clone(a.idle),
		xidTotals: maps.Clone(a.xidTotals)}
	for _, g := range a.gpus {
		if last, ok := g.ring.last(); ok {
			s.samples[g.inv.UUID] = last
		}
	}
	return s
}
