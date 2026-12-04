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

// Package cli renders agent reports for `kubectl skt report`.
package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"hypersurgery.dev/skt-operator/internal/agent"
)

// printer remembers the first write error, so a run of prints is checked once.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) f(format string, a ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, a...)
	}
}

// NodeResult is one agent's report, or why it could not be read.
type NodeResult struct {
	Node   string
	Report *agent.Report
	Err    error
}

// Render writes the text report: a summary line per node, then symptoms and recommendations.
func Render(w io.Writer, results []NodeResult, now time.Time) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	p := &printer{w: tw}
	p.f("NODE\tKERNEL\tMODE\tNETNS\tSYMPTOMS\tRECOMMENDATIONS\tUPDATED\n")
	for _, r := range results {
		if r.Err != nil {
			p.f("%s\t-\t-\t-\t-\t-\terror: %v\n", r.Node, r.Err)
			continue
		}
		rep := r.Report
		active := 0
		for _, s := range rep.Symptoms {
			if s.Active {
				active++
			}
		}
		mode := rep.Mode
		if rep.CountersOnly {
			mode += " (counters)"
		}
		p.f("%s\t%s\t%s\t%d\t%d active\t%d\t%s ago\n", rep.Node, rep.Kernel, mode, rep.Namespaces, active,
			len(rep.Recommendations), age(now, rep.Updated))
	}
	if p.err != nil {
		return p.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, r := range results {
		if r.Err != nil || (len(r.Report.Symptoms) == 0 && len(r.Report.Errors) == 0) {
			continue
		}
		if err := renderNode(w, r.Report, now); err != nil {
			return err
		}
	}
	return nil
}

func renderNode(w io.Writer, rep *agent.Report, now time.Time) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	p := &printer{w: tw}
	p.f("\n%s\n", rep.Node)
	if len(rep.Symptoms) > 0 {
		p.f("  SYMPTOM\tWHERE\tSTATE\tRATES (/s)\n")
		for _, s := range rep.Symptoms {
			state := "cleared, last " + age(now, s.LastAbove) + " ago"
			if s.Active {
				state = "active " + age(now, *s.Since)
			}
			p.f("  %s\t%s\t%s\t%s\n", s.Detector, where(s.Scope, s.Pod), state, rates(s))
		}
	}
	if len(rep.Recommendations) > 0 {
		p.f("\n  RECOMMEND (tier A; observe mode: not applied)\tWHERE\tFROM → TO\tWHY\n")
		for _, r := range rep.Recommendations {
			p.f("  %s:%s\t%s\t%s → %s\t%s\n", r.Backend, r.Key, where(r.Scope, r.Pod), r.From, r.To, r.Reason)
		}
	}
	if len(rep.Errors) > 0 {
		keys := slices.Sorted(maps.Keys(rep.Errors))
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s %d", k, rep.Errors[k]))
		}
		p.f("\n  agent errors: %s; last: %s\n", strings.Join(parts, ", "), rep.LastError)
	}
	if p.err != nil {
		return p.err
	}
	return tw.Flush()
}

func where(scope agent.Scope, pod string) string {
	if pod != "" {
		return "pod " + pod
	}
	return string(scope)
}

func rates(s agent.Symptom) string {
	keys := slices.Sorted(maps.Keys(s.Rates))
	parts := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %.0f", strings.TrimPrefix(k, "TcpExt."), s.Rates[k]))
	}
	if f, ok := s.Gauges[agent.GaugeCtFill]; ok {
		parts = append(parts, fmt.Sprintf("table %.0f%% full", 100*f))
	}
	return strings.Join(parts, ", ")
}

func age(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}
