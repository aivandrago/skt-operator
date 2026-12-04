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

// Report is what one agent knows about its node; served as JSON on /report and read by `kubectl skt report`.
// In M1 it is the stand-in for NodeTuningState status (SPEC §9.3), which arrives in M2.
type Report struct {
	Node            string           `json:"node"`
	AgentVersion    string           `json:"agentVersion"`
	Mode            string           `json:"mode"`
	Kernel          string           `json:"kernel"`
	BTF             bool             `json:"btf"`
	CountersOnly    bool             `json:"countersOnly"`
	Started         time.Time        `json:"started"`
	Updated         time.Time        `json:"updated"`
	IntervalSeconds float64          `json:"intervalSeconds"`
	Namespaces      int              `json:"namespaces"`
	Activations     map[string]int   `json:"activations"` // per detector, since the agent started
	Capabilities    []Capability     `json:"capabilities"`
	Symptoms        []Symptom        `json:"symptoms"`
	Recommendations []Recommendation `json:"recommendations"`
	Errors          map[string]int   `json:"errors,omitempty"` // per stage, since the agent started
	LastError       string           `json:"lastError,omitempty"`
}

// Capability is one catalogue parameter as found on the node (SPEC §6 capability map).
type Capability struct {
	Backend string `json:"backend"`
	Key     string `json:"key"`
	Scope   Scope  `json:"scope"`
	Exists  bool   `json:"exists"`
	Value   string `json:"value,omitempty"` // host value; netns parameters have one per pod
	Note    string `json:"note,omitempty"`
}

// Symptom is a detector that is active, or was above its threshold in the last RecentWindow.
type Symptom struct {
	Detector  string             `json:"detector"`
	Scope     Scope              `json:"scope"`
	Netns     uint64             `json:"netns,omitempty"`
	Pod       string             `json:"pod,omitempty"` // namespace/name
	Active    bool               `json:"active"`
	Since     *time.Time         `json:"since,omitempty"`
	LastAbove time.Time          `json:"lastAbove"`
	Rates     map[string]float64 `json:"rates,omitempty"`
	Gauges    map[string]float64 `json:"gauges,omitempty"`
	Note      string             `json:"note,omitempty"` // what a person should know, e.g. the busiest destination
}

// Recommendation is a tier A change the agent would propose. In observe mode nothing is applied.
type Recommendation struct {
	Detector string `json:"detector"`
	Tier     string `json:"tier"`
	Backend  string `json:"backend"`
	Key      string `json:"key"`
	Scope    Scope  `json:"scope"`
	Pod      string `json:"pod,omitempty"`
	From     string `json:"from"`
	To       string `json:"to"`
	Reason   string `json:"reason"`
}

// RecentWindow is how long a cleared symptom stays in the report.
const RecentWindow = 15 * time.Minute
