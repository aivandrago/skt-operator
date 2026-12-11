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
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Detector states in GPUReport.Detectors.
const (
	StatusOK        = "ok"
	StatusActive    = "active"
	StatusWarmingUp = "warming up"
	insufficient    = "insufficient signal: "
)

// Result is one detector's verdict on one GPU's window of samples.
type Result struct {
	Status   string
	Fired    bool
	Class    string
	Evidence map[string]float64
	Note     string
	Rec      string
}

func quiet(status string) Result { return Result{Status: status} }

func fired(ev map[string]float64, note, rec string) Result {
	return Result{Status: StatusActive, Fired: true, Evidence: ev, Note: note, Rec: rec}
}

// expected is how many samples a window holds at the given interval.
func expected(window, interval time.Duration) int {
	return max(1, int(window/interval))
}

// covered reports whether n samples are enough to judge a window.
func covered(n int, window, interval time.Duration) bool {
	return float64(n) >= MinCoverage*float64(expected(window, interval))
}

// countOK counts the samples where f gives a value.
func countOK(samples []Sample, f func(Sample) bool) int {
	n := 0
	for _, s := range samples {
		if f(s) {
			n++
		}
	}
	return n
}

// DetectIdle is GD1 over the samples of LongWindow since the GPU got its pods. allocated is false when no
// pod holds the GPU (nothing to judge).
func DetectIdle(samples []Sample, allocated bool, interval time.Duration) Result {
	if !allocated {
		return quiet(StatusOK)
	}
	// The whole window must have passed since the pods got the GPU (≥ 1 h), with gaps allowed by MinCoverage.
	if !covered(len(samples), LongWindow, interval) ||
		samples[len(samples)-1].At.Sub(samples[0].At)+interval < LongWindow {
		return quiet(StatusWarmingUp)
	}
	need := int(MinCoverage * float64(len(samples)))
	withMem := countOK(samples, func(s Sample) bool { return s.Mem.OK && s.Mem.V.Total > 0 })
	if withMem < need {
		return quiet(insufficient + "no framebuffer readings")
	}
	var activity float64
	coarse := false
	switch {
	case countOK(samples, func(s Sample) bool { return s.SMActive.OK }) >= need:
		activity = mean(samples, func(s Sample) (float64, bool) { return s.SMActive.V, s.SMActive.OK })
	case countOK(samples, func(s Sample) bool { return s.Util.OK }) >= need:
		activity = mean(samples, func(s Sample) (float64, bool) { return float64(s.Util.V.GPU) / 100, s.Util.OK })
		coarse = true
	default:
		return quiet(insufficient + "no SM activity (DCGM) and no NVML utilization")
	}
	var peak, total uint64
	for _, s := range samples {
		if s.Mem.OK && s.Mem.V.Used >= peak {
			peak, total = s.Mem.V.Used, s.Mem.V.Total
		}
	}
	memRatio := float64(peak) / float64(max(total, 1))
	limit := IdleSMActive
	if coarse {
		limit = IdleUtilization / 100.0
	}
	if activity >= limit || memRatio >= IdleMemoryRatio {
		return quiet(StatusOK)
	}
	hours := (samples[len(samples)-1].At.Sub(samples[0].At) + interval).Hours()
	ev := map[string]float64{"smActiveMean": activity, "memoryUsedPeakRatio": memRatio,
		"memoryUsedPeakBytes": float64(peak), "memoryTotalBytes": float64(total), "windowHours": hours}
	signal := fmt.Sprintf("SM active %.0f%% on average", 100*activity)
	note := ""
	if coarse {
		ev["utilizationMean"] = activity
		delete(ev, "smActiveMean")
		signal = fmt.Sprintf("a kernel ran %.0f%% of the time", 100*activity)
		note = "coarse: NVML utilization, no DCGM profiling fields"
	}
	rec := fmt.Sprintf("allocated GPU nearly idle over %.1f h (%s, peak memory %s of %s): share it (MIG profile that "+
		"fits the peak memory, MPS or time-slicing) or request a smaller GPU", hours, signal, bytesIEC(peak),
		bytesIEC(total))
	return fired(ev, note, rec)
}

// DetectPowerThrottle is GD2 over ShortWindow.
func DetectPowerThrottle(samples []Sample, interval time.Duration) Result {
	if !covered(len(samples), ShortWindow, interval) {
		return quiet(StatusWarmingUp)
	}
	last := samples[len(samples)-1]
	if !last.LimitMW.OK || !last.DefaultMW.OK {
		return quiet(insufficient + "power limit not readable")
	}
	busy, capped := 0, 0
	for _, s := range samples {
		if !s.Reasons.OK || !s.Busy() {
			continue
		}
		busy++
		if s.Reasons.V&ReasonSwPowerCap != 0 {
			capped++
		}
	}
	if countOK(samples, func(s Sample) bool { return s.Reasons.OK }) == 0 {
		return quiet(insufficient + "clock event reasons not readable")
	}
	if busy < MinBusySamples {
		return quiet(StatusOK)
	}
	share := float64(capped) / float64(busy)
	if share <= PowerCapShare || last.LimitMW.V >= last.DefaultMW.V {
		return quiet(StatusOK)
	}
	limitW, defW := watts(last.LimitMW.V), watts(last.DefaultMW.V)
	ev := map[string]float64{"swPowerCapShare": share, "busySamples": float64(busy), "powerLimitW": limitW,
		"defaultLimitW": defW}
	if p := mean(samples, func(s Sample) (float64, bool) { return watts(s.PowerMW.V), s.PowerMW.OK }); p > 0 {
		ev["powerMeanW"] = p
	}
	rec := fmt.Sprintf("power cap active %.0f%% of busy time at a limit of %.0f W, below the default %.0f W: raise "+
		"nvml:power_limit towards the default in steps (tier A; observe mode: not applied)", 100*share, limitW, defW)
	return fired(ev, "", rec)
}

const thermalReasons = ReasonSwThermalSlowdown | ReasonHwThermalSlowdown | ReasonHwPowerBrakeSlowdown

// DetectThermal is GD3 over ShortWindow.
func DetectThermal(samples []Sample, interval time.Duration) Result {
	if !covered(len(samples), ShortWindow, interval) {
		return quiet(StatusWarmingUp)
	}
	withReasons := countOK(samples, func(s Sample) bool { return s.Reasons.OK })
	withTemp := countOK(samples, func(s Sample) bool { return s.TempC.OK && s.SlowdownC.OK })
	if withReasons == 0 && withTemp == 0 {
		return quiet(insufficient + "no clock event reasons and no temperature threshold")
	}
	thermal, brake := 0, 0
	var maxTemp, slowdown uint32
	for _, s := range samples {
		if s.Reasons.OK && s.Reasons.V&thermalReasons != 0 {
			thermal++
			if s.Reasons.V&ReasonHwPowerBrakeSlowdown != 0 {
				brake++
			}
		}
		if s.TempC.OK && s.SlowdownC.OK && s.TempC.V >= maxTemp {
			maxTemp, slowdown = s.TempC.V, s.SlowdownC.V
		}
	}
	share := float64(thermal) / float64(max(withReasons, 1))
	near := withTemp > 0 && maxTemp+ThermalMarginC >= slowdown
	if share < ThermalShare && !near {
		return quiet(StatusOK)
	}
	ev := map[string]float64{"thermalEventShare": share}
	if withTemp > 0 {
		ev["temperatureMaxC"], ev["slowdownC"] = float64(maxTemp), float64(slowdown)
	}
	rec := fmt.Sprintf("thermal slowdown %.0f%% of the time", 100*share)
	if withTemp > 0 {
		rec += fmt.Sprintf(", peak %d °C against a slowdown threshold of %d °C", maxTemp, slowdown)
	}
	rec += ": check cooling, airflow and the GPU's place in the chassis"
	if brake > 0 {
		ev["powerBrakeShare"] = float64(brake) / float64(max(withReasons, 1))
		rec += "; HW power brake means the board or the power supply asserted the brake"
	}
	return fired(ev, "", rec)
}

// DetectPCIeLink is GD6 over ShortWindow. The link width and generation are judged only under load:
// idle GPUs lower their link speed on purpose. Replays are judged at any load.
func DetectPCIeLink(samples []Sample, interval time.Duration) Result {
	if !covered(len(samples), ShortWindow, interval) {
		return quiet(StatusWarmingUp)
	}
	loaded, degraded := 0, 0
	var worst Sample
	for _, s := range samples {
		if !s.TXKBps.OK || !s.Gen.OK || !s.Width.OK || uint64(s.TXKBps.V)+uint64(s.RXKBps.V) < PCIeLoadKBps {
			continue
		}
		loaded++
		if s.Gen.V < s.GenMax.V || s.Width.V < s.WidthMax.V {
			degraded++
			worst = s
		}
	}
	var replaysPerMin float64
	var first, last *Sample
	for i := range samples {
		if samples[i].Replays.OK {
			if first == nil {
				first = &samples[i]
			}
			last = &samples[i]
		}
	}
	if first != nil && last != first && last.Replays.V >= first.Replays.V {
		replaysPerMin = float64(last.Replays.V-first.Replays.V) / last.At.Sub(first.At).Minutes()
	}
	linkBad := loaded >= PCIeMinLoaded && float64(degraded) >= PCIeDegradedShare*float64(loaded)
	replaysBad := replaysPerMin >= PCIeReplaysPerMin
	if !linkBad && !replaysBad {
		if first == nil && countOK(samples, func(s Sample) bool { return s.Gen.OK && s.TXKBps.OK }) == 0 {
			return quiet(insufficient + "no PCIe link state, throughput or replay counter")
		}
		return quiet(StatusOK)
	}
	ev := map[string]float64{"loadedSamples": float64(loaded), "degradedShare": float64(degraded) / float64(max(loaded, 1)),
		"replaysPerMinute": replaysPerMin}
	var why []string
	if linkBad {
		ev["linkGeneration"], ev["linkGenerationMax"] = float64(worst.Gen.V), float64(worst.GenMax.V)
		ev["linkWidth"], ev["linkWidthMax"] = float64(worst.Width.V), float64(worst.WidthMax.V)
		why = append(why, fmt.Sprintf("link at Gen%d x%d under load, the maximum is Gen%d x%d", worst.Gen.V,
			worst.Width.V, worst.GenMax.V, worst.WidthMax.V))
	}
	if replaysBad {
		why = append(why, fmt.Sprintf("PCIe replays %.0f/min", replaysPerMin))
	}
	return fired(ev, "", strings.Join(why, "; ")+": reseat the GPU or check the riser, slot and BIOS link settings")
}

// DetectHealth is GD8: XIDs of the GPU within their windows, pending retired pages, row remapping pending
// or failed. It returns one result per class present (hardware, unknown, application).
func DetectHealth(last Sample, xids []XIDEvent, now time.Time) []Result {
	byClass := map[string]map[int]int{}
	for _, x := range xids {
		window := HealthWindow
		if x.Class == XIDApplication {
			window = AppXIDWindow
		}
		if now.Sub(x.At) > window {
			continue
		}
		if byClass[x.Class] == nil {
			byClass[x.Class] = map[int]int{}
		}
		byClass[x.Class][x.XID]++
	}
	hw := map[string]float64{}
	var why []string
	if last.RetiredPend.OK && last.RetiredPend.V {
		hw["retiredPagesPending"] = 1
		why = append(why, "retired pages pending (needs a GPU reset or reboot)")
	}
	if last.Rows.OK && last.Rows.V.Pending {
		hw["rowRemapPending"] = 1
		why = append(why, "row remapping pending (needs a GPU reset)")
	}
	if last.Rows.OK && last.Rows.V.Failure {
		hw["rowRemapFailure"] = 1
		why = append(why, "row remapping failed (replace the GPU)")
	}
	var out []Result
	for _, class := range []string{XIDHardware, XIDUnknown, XIDApplication} {
		ev := map[string]float64{}
		var lines []string
		for _, xid := range slices.Sorted(maps.Keys(byClass[class])) {
			n := byClass[class][xid]
			ev[fmt.Sprintf("xid%d", xid)] = float64(n)
			_, text := ClassifyXID(xid)
			lines = append(lines, fmt.Sprintf("XID %d ×%d (%s)", xid, n, text))
		}
		if class == XIDHardware {
			maps.Copy(ev, hw)
			lines = append(lines, why...)
		}
		if len(ev) == 0 {
			continue
		}
		r := fired(ev, "", strings.Join(lines, "; ")+": "+healthAdvice[class])
		r.Class = class
		out = append(out, r)
	}
	return out
}

var healthAdvice = map[string]string{
	XIDHardware:    "drain the node and follow NVIDIA's XID guidance; no tuning on this GPU",
	XIDUnknown:     "look the XID up in NVIDIA's XID catalogue",
	XIDApplication: "an application error, addressed to the workload owner",
}

// DetectMemoryHeadroom is GD9 over ShortWindow: the framebuffer nearly full most of the time.
func DetectMemoryHeadroom(samples []Sample, interval time.Duration) Result {
	if !covered(len(samples), ShortWindow, interval) {
		return quiet(StatusWarmingUp)
	}
	n, full := 0, 0
	var peak float64
	for _, s := range samples {
		if !s.Mem.OK || s.Mem.V.Total == 0 {
			continue
		}
		n++
		r := float64(s.Mem.V.Used) / float64(s.Mem.V.Total)
		peak = max(peak, r)
		if r > MemoryFullRatio {
			full++
		}
	}
	if n == 0 {
		return quiet(insufficient + "no framebuffer readings")
	}
	share := float64(full) / float64(n)
	if share < MemoryFullShare {
		return quiet(StatusOK)
	}
	rec := fmt.Sprintf("framebuffer above %.0f%% in %.0f%% of the samples (peak %.1f%%): a larger MIG profile or GPU, "+
		"or the application's memory settings", 100*MemoryFullRatio, 100*share, 100*peak)
	return fired(map[string]float64{"memoryUsedPeakRatio": peak, "fullShare": share}, "", rec)
}

func mean(samples []Sample, f func(Sample) (float64, bool)) float64 {
	sum, n := 0.0, 0
	for _, s := range samples {
		if v, ok := f(s); ok {
			sum += v
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

func watts(mw uint32) float64 { return float64(mw) / 1000 }

func bytesIEC(b uint64) string {
	const gibi = 1 << 30
	if b >= gibi {
		return fmt.Sprintf("%.1f GiB", float64(b)/gibi)
	}
	return fmt.Sprintf("%d MiB", b>>20)
}
