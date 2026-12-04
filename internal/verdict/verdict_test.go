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

package verdict

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

type fixture struct {
	Name             string    `json:"name"`
	CanaryLatency    []float64 `json:"canaryLatency"`
	ControlLatency   []float64 `json:"controlLatency"`
	CanaryErrors     []float64 `json:"canaryErrors"`
	ControlErrors    []float64 `json:"controlErrors"`
	SymptomBefore    float64   `json:"symptomBefore"`
	SymptomAfter     float64   `json:"symptomAfter"`
	EnoughRequests   bool      `json:"enoughRequests"`
	MaxErrorIncrease float64   `json:"maxErrorIncrease"`
	Manual           string    `json:"manual"`
}

// TestMatchesManualAnalysis is the M3 exit check "verdicts match a manual analysis": every fixture in
// testdata/ was judged by hack/verdict-crosscheck.py with a Wilcoxon signed-rank test (scipy), independent
// of this code. The bootstrap verdict must agree on every one.
func TestMatchesManualAnalysis(t *testing.T) {
	files, err := filepath.Glob("testdata/*.json")
	if err != nil || len(files) < 10 {
		t.Fatalf("fixtures: %v %d", err, len(files))
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var x fixture
		if err := json.Unmarshal(b, &x); err != nil {
			t.Fatal(err)
		}
		r := Decide(Input{
			Latency:          Relative(x.CanaryLatency, x.ControlLatency),
			Errors:           Absolute(x.CanaryErrors, x.ControlErrors),
			SymptomBefore:    x.SymptomBefore,
			SymptomAfter:     x.SymptomAfter,
			EnoughRequests:   x.EnoughRequests,
			MaxErrorIncrease: x.MaxErrorIncrease,
		})
		t.Logf("%-34s manual %-12s bootstrap %-12s %s", x.Name, x.Manual, r.Verdict, r.Reason)
		if r.Verdict != x.Manual {
			t.Errorf("%s: bootstrap %s, manual analysis %s (%s)", x.Name, r.Verdict, x.Manual, r.Reason)
		}
	}
}

func TestDeterministic(t *testing.T) {
	c := []float64{1, 1.2, 0.9, 1.1, 1.3, 0.8, 1, 1.05, 0.95, 1.15, 1.1}
	k := []float64{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}
	a, b := Relative(c, k), Relative(c, k)
	if a != b {
		t.Fatalf("%+v != %+v", a, b)
	}
	if a.Low > a.Estimate || a.Estimate > a.High {
		t.Fatalf("CI does not contain the estimate: %+v", a)
	}
}

func TestQuantileMatchesNumpy(t *testing.T) {
	// numpy.quantile([1,2,3,4], [0.025, 0.5, 0.975]) = [1.075, 2.5, 3.925]
	s := []float64{1, 2, 3, 4}
	for q, want := range map[float64]float64{0.025: 1.075, 0.5: 2.5, 0.975: 3.925} {
		if got := Quantile(s, q); math.Abs(got-want) > 1e-12 {
			t.Errorf("q%.3f = %v, want %v", q, got, want)
		}
	}
}

func TestGuardWindow(t *testing.T) {
	if bad, _ := GuardWindow(0.055, 0.050, 0, 0, 0.10, 0.005); bad {
		t.Error("+10% is at the limit, not over it")
	}
	if bad, why := GuardWindow(0.060, 0.050, 0, 0, 0.10, 0.005); !bad {
		t.Error("+20% must be bad")
	} else {
		t.Log(why)
	}
	if bad, _ := GuardWindow(0.050, 0.050, 0.011, 0.002, 0.10, 0.005); !bad {
		t.Error("+0.9pp errors must be bad")
	}
	if bad, _ := GuardWindow(math.NaN(), 0.050, math.NaN(), 0.002, 0.10, 0.005); bad {
		t.Error("missing canary data is not a regression")
	}
}
