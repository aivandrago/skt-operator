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

// Package verdict turns canary and control samples into a verdict (measurement.md §2).
//
// Canary and control are compared in the same time windows: window i gives one canary value and one
// control value, so a traffic swing that hits both cancels out. The effect is the median of the per-window
// differences; its 95% confidence interval comes from a bootstrap over windows with a fixed seed, so the
// same data always gives the same verdict.
package verdict

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
)

// Verdicts.
const (
	Improved     = "improved"
	Neutral      = "neutral"
	Regressed    = "regressed"
	Inconclusive = "inconclusive"
)

// Bootstrap settings.
const (
	Resamples  = 4000
	Seed       = 20261204
	MinWindows = 10
)

// Effect is a paired difference with its 95% CI.
type Effect struct {
	Estimate, Low, High float64
	N                   int
	Control, Canary     float64 // medians of the inputs
}

// Relative compares lower-is-better values (latency): canary/control − 1 per window.
// Windows where either side is missing, zero or not finite are skipped.
func Relative(canary, control []float64) Effect {
	return paired(canary, control, func(c, k float64) (float64, bool) {
		if k <= 0 || !finite(c) || !finite(k) {
			return 0, false
		}
		return c/k - 1, true
	})
}

// Absolute compares ratios (error rate): canary − control per window, in the input's unit.
func Absolute(canary, control []float64) Effect {
	return paired(canary, control, func(c, k float64) (float64, bool) {
		if !finite(c) || !finite(k) {
			return 0, false
		}
		return c - k, true
	})
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

func paired(canary, control []float64, diff func(c, k float64) (float64, bool)) Effect {
	n := min(len(canary), len(control))
	var d, cs, ks []float64
	for i := range n {
		if v, ok := diff(canary[i], control[i]); ok {
			d = append(d, v)
			cs = append(cs, canary[i])
			ks = append(ks, control[i])
		}
	}
	e := Effect{N: len(d)}
	if len(d) == 0 {
		return e
	}
	e.Estimate, e.Canary, e.Control = Median(d), Median(cs), Median(ks)
	rng := rand.New(rand.NewPCG(Seed, uint64(len(d))))
	meds := make([]float64, Resamples)
	buf := make([]float64, len(d))
	for b := range meds {
		for i := range buf {
			buf[i] = d[rng.IntN(len(d))]
		}
		meds[b] = Median(buf)
	}
	slices.Sort(meds)
	e.Low, e.High = Quantile(meds, 0.025), Quantile(meds, 0.975)
	return e
}

// Median of xs (xs is not changed).
func Median(xs []float64) float64 {
	s := slices.Clone(xs)
	slices.Sort(s)
	return Quantile(s, 0.5)
}

// Quantile of sorted xs, linear interpolation (type 7, like numpy's default).
func Quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return math.NaN()
	}
	pos := q * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

// Input is everything a verdict is made of.
type Input struct {
	Latency Effect // Relative, lower is better
	// Errors is Absolute on error ratios (0..1); N == 0 when the policy has no error query.
	Errors Effect
	// SymptomBefore and SymptomAfter are the canary's symptom rate (events/s); negative = unknown.
	SymptomBefore, SymptomAfter float64
	// EnoughRequests is false when the canary has not served canary.minRequests yet.
	EnoughRequests bool
	// MaxErrorIncrease in the error ratio's unit (0.005 = 0.5 pp) that is still tolerated.
	MaxErrorIncrease float64
}

// Result is a verdict with its reason.
type Result struct {
	Verdict, Reason string
}

// Decide applies the rule of measurement.md §1: the symptom must fall AND the SLO must not get worse,
// and a gain counts only if its 95% CI excludes zero.
func Decide(in Input) Result {
	if in.Latency.N < MinWindows {
		return Result{Inconclusive, fmt.Sprintf("%d paired windows, need %d", in.Latency.N, MinWindows)}
	}
	if !in.EnoughRequests {
		return Result{Inconclusive, "canary served fewer requests than canary.minRequests"}
	}
	if in.Errors.N >= MinWindows && in.Errors.Low > in.MaxErrorIncrease {
		return Result{Regressed, fmt.Sprintf("error ratio up %+.2fpp, 95%% CI [%+.2f, %+.2f]pp",
			100*in.Errors.Estimate, 100*in.Errors.Low, 100*in.Errors.High)}
	}
	lat := fmt.Sprintf("p99 %+.1f%%, 95%% CI [%+.1f%%, %+.1f%%]",
		100*in.Latency.Estimate, 100*in.Latency.Low, 100*in.Latency.High)
	if in.Latency.Low > 0 {
		return Result{Regressed, lat}
	}
	symptomFell := in.SymptomBefore < 0 || in.SymptomAfter < in.SymptomBefore
	if in.Latency.High < 0 && symptomFell {
		return Result{Improved, lat}
	}
	if !symptomFell {
		return Result{Neutral, lat + "; the symptom did not fall"}
	}
	return Result{Neutral, lat + "; no measurable effect"}
}

// GuardWindow is one guard-rail check (measurement.md §3): is this window bad?
func GuardWindow(canaryLat, controlLat, canaryErr, controlErr float64, maxRegression, maxErrorIncrease float64) (bool,
	string) {
	if controlLat > 0 && finite(canaryLat) && canaryLat/controlLat-1 > maxRegression {
		return true, fmt.Sprintf("p99 %+.1f%% over control (limit %+.0f%%)", 100*(canaryLat/controlLat-1),
			100*maxRegression)
	}
	if finite(canaryErr) && finite(controlErr) && canaryErr-controlErr > maxErrorIncrease {
		return true, fmt.Sprintf("error ratio %+.2fpp over control (limit %.2fpp)", 100*(canaryErr-controlErr),
			100*maxErrorIncrease)
	}
	return false, ""
}
