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
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// D6 proposes bbr/fq only for long, window-limited paths (SPEC §10 D6): on a short path retransmits
// mean congestion or loss that a different congestion control does not fix.
const (
	longPathRTTms   = 20
	wndLimitedShare = 0.5
)

// recommendM4 proposes the changes of D4–D6 for an active series.
func (a *Agent) recommendM4(s *Series, m seriesMeta, pod string) []Recommendation {
	var out []Recommendation
	add := func(key, reason string, next func(string) (string, bool)) {
		if r, ok := a.change(key, m, pod, reason, next); ok {
			out = append(out, r)
		}
	}
	r, g := s.Rates, s.Gauges
	switch s.Detector {
	case DetEphemeralPorts:
		why := fmt.Sprintf("%.0f%% of the local ports to one destination are in TIME_WAIT", 100*g[GaugeTWDestRatio])
		if r[CtrEaddrnotavail] > 0 {
			why = fmt.Sprintf("connect() failed with EADDRNOTAVAIL %.1f/s; ", r[CtrEaddrnotavail]) + why
		}
		why += "; keep-alive or a connection pool in the client removes the churn"
		add(KeyPortRange, why, func(cur string) (string, bool) {
			lo, hi, err := ParsePortRange(cur)
			if err != nil {
				return "", false
			}
			return WiderPortRange(lo, hi)
		})
		add(KeyTwReuse, why+"; tcp_tw_reuse=1 lets outgoing connections reuse TIME_WAIT ports safely (timestamps)",
			func(cur string) (string, bool) { return "1", cur != "1" })
	case DetSocketMemory:
		if r[CtrMemPressures] > 0 || r[CtrAbortOnMemory] > 0 {
			mem, err := readFileWith(a.Proc+"/meminfo", ParseMemTotal)
			if err != nil {
				a.fail("recommend", err)
				break
			}
			why := fmt.Sprintf("TCP memory pressure %.2f/s, connections aborted for memory %.2f/s",
				r[CtrMemPressures], r[CtrAbortOnMemory])
			add(KeyTCPMem, why, func(cur string) (string, bool) { return DoubleTCPMem(cur, mem) })
		}
		if r[CtrPruneCalled] >= 1 || r[CtrRcvPruned] > 0 {
			why := fmt.Sprintf("receive queues pruned %.1f/s, packets dropped from them %.1f/s",
				r[CtrPruneCalled], r[CtrRcvPruned])
			add(KeyTCPRmem, why, DoubleBufMax)
		}
	case DetRetransmits:
		rtt, limited := g[GaugeRTTms], g[GaugeWndLimited]
		if rtt < longPathRTTms || limited < wndLimitedShare {
			break // counters-only, or a short path: nothing a sysctl fixes
		}
		why := fmt.Sprintf("retransmits %.1f%% of segments, RTT %.0f ms, %.0f%% of samples window-limited",
			100*r[CtrRetransSegs]/max(r[CtrOutSegs], 1), rtt, 100*limited)
		if a.hasModule("tcp_bbr", "bbr") {
			add(KeyCongestion, why, func(cur string) (string, bool) { return "bbr", cur != "bbr" })
		}
		if a.hasModule("sch_fq", "") {
			add(KeyDefaultQdisc, why+"; bbr paces best with fq", func(cur string) (string, bool) {
				return "fq", cur != "fq"
			})
		}
		add(KeySlowStartIdle, why+"; idle connections keep their window", func(cur string) (string, bool) {
			return "0", cur == "1"
		})
	}
	return out
}

// hasModule: a congestion control listed as available, or a kernel module present.
func (a *Agent) hasModule(module, cc string) bool {
	if cc != "" {
		if v, err := readString(sysctlPath(a.Proc, "net.ipv4.tcp_available_congestion_control")); err == nil &&
			slices.Contains(strings.Fields(v), cc) {
			return true
		}
	}
	_, err := os.Stat(a.Sys + "/module/" + module)
	return err == nil
}

// DoubleTCPMem doubles the three tcp_mem thresholds (pages), the high one capped at 10% of RAM
// (SPEC §10 D5). ok is false at the cap.
func DoubleTCPMem(cur string, mem uint64) (string, bool) {
	n, err := parseInts(cur, 3)
	if err != nil || mem == 0 {
		return "", false
	}
	limit := mem / 10 / 4096
	high := min(n[2]*2, limit)
	if high <= n[2] {
		return "", false
	}
	pressure := min(n[1]*2, high)
	low := min(n[0]*2, pressure)
	return fmt.Sprintf("%d %d %d", low, pressure, high), true
}

// DoubleBufMax doubles the max of tcp_rmem/tcp_wmem ("min default max", bytes), capped at 64 MiB.
func DoubleBufMax(cur string) (string, bool) {
	n, err := parseInts(cur, 3)
	if err != nil {
		return "", false
	}
	to := min(n[2]*2, socketBufMax)
	if to <= n[2] {
		return "", false
	}
	return strconv.FormatUint(n[0], 10) + " " + strconv.FormatUint(n[1], 10) + " " + strconv.FormatUint(to, 10), true
}
