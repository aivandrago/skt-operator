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

import "time"

// Counter names read by the M1 detectors.
const (
	CtrListenOverflows = "TcpExt.ListenOverflows"
	CtrListenDrops     = "TcpExt.ListenDrops"
	CtrCtDrop          = "drop"
	CtrCtEarlyDrop     = "early_drop"
	CtrCtInsertFailed  = "insert_failed"
	CtrSoftnetDropped  = "dropped"
	CtrTimeSqueeze     = "time_squeeze"
	GaugeCtFill        = "fill_ratio"
)

// Rule decides, per sample window, whether a detector's signal is above its threshold
// (SPEC §10 rules engine: signal threshold + minimum duration).
type Rule struct {
	Detector string
	Counters []string
	// Above reports whether the rates (per second) and gauges of one window cross the threshold.
	Above func(rates, gauges map[string]float64) bool
}

// Rules are the counters-only D1–D3 of SPEC §10 v1.
var Rules = map[string]Rule{
	DetListenQueue: {
		Detector: DetListenQueue,
		Counters: []string{CtrListenOverflows, CtrListenDrops},
		Above: func(r, _ map[string]float64) bool {
			return max(r[CtrListenOverflows], r[CtrListenDrops]) >= 1
		},
	},
	DetConntrack: {
		Detector: DetConntrack,
		Counters: []string{CtrCtDrop, CtrCtEarlyDrop, CtrCtInsertFailed},
		Above: func(r, g map[string]float64) bool {
			return r[CtrCtDrop]+r[CtrCtEarlyDrop]+r[CtrCtInsertFailed] >= 1 || g[GaugeCtFill] >= 0.8
		},
	},
	DetSoftnet: {
		Detector: DetSoftnet,
		Counters: []string{CtrSoftnetDropped, CtrTimeSqueeze},
		Above: func(r, _ map[string]float64) bool {
			return r[CtrSoftnetDropped] >= 1 || r[CtrTimeSqueeze] >= 50
		},
	},
}

// Hysteresis: a symptom becomes active after MinWindows windows in a row above the threshold
// and clears after ClearWindows windows in a row below it. With a 10 s interval: 30 s and 60 s.
const (
	MinWindows   = 3
	ClearWindows = 6
)

// Series is one detector on one network namespace (or the node), across sample windows.
type Series struct {
	Detector string
	prev     map[string]uint64
	prevAt   time.Time
	above    int
	below    int

	Active      bool
	Since       time.Time // when it last became active
	LastAbove   time.Time
	Activations int
	Rates       map[string]float64
	Gauges      map[string]float64
}

// Observe feeds one sample of raw counters and gauges. It returns true when the series became active
// on this sample. The first sample only sets the baseline; a counter that went down (a new namespace
// reusing an inode, a module reload) resets the baseline instead of producing a rate.
func (s *Series) Observe(at time.Time, counters map[string]uint64, gauges map[string]float64) bool {
	rule := Rules[s.Detector]
	s.Gauges = gauges
	if s.prev == nil || !at.After(s.prevAt) {
		s.prev, s.prevAt = counters, at
		return false
	}
	dt := at.Sub(s.prevAt).Seconds()
	rates := make(map[string]float64, len(rule.Counters))
	for _, c := range rule.Counters {
		cur, ok1 := counters[c]
		old, ok2 := s.prev[c]
		if !ok1 || !ok2 || cur < old {
			s.prev, s.prevAt = counters, at
			s.Rates = nil
			return false
		}
		rates[c] = float64(cur-old) / dt
	}
	s.prev, s.prevAt, s.Rates = counters, at, rates

	if rule.Above(rates, gauges) {
		s.above++
		s.below = 0
		s.LastAbove = at
	} else {
		s.below++
		s.above = 0
	}
	switch {
	case !s.Active && s.above >= MinWindows:
		s.Active, s.Since = true, at
		s.Activations++
		return true
	case s.Active && s.below >= ClearWindows:
		s.Active = false
	}
	return false
}
