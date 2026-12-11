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

package cli

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

// GPUNodeResult is one GPU agent's report, or why it could not be read.
type GPUNodeResult struct {
	Node   string
	Report *gpu.Report
	Err    error
}

// RenderGPU writes `kubectl skt gpu`: a line per node, the GPU inventory, then every finding of every node,
// hardware faults first, then idle allocations.
func RenderGPU(w io.Writer, results []GPUNodeResult, now time.Time) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	p := &printer{w: tw}
	p.f("NODE\tDRIVER\tCUDA\tNVML\tDCGM\tPODRESOURCES\tKERNEL LOG\tGPUS\tFINDINGS\tUPDATED\n")
	type nodeFinding struct {
		node string
		f    gpu.Finding
	}
	var all []nodeFinding
	for _, r := range results {
		if r.Err != nil {
			p.f("%s\t-\t-\t-\t-\t-\t-\t-\t-\terror: %v\n", r.Node, r.Err)
			continue
		}
		rep := r.Report
		s := rep.Sources
		p.f("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s ago\n", rep.Node, dash(rep.Driver), dash(rep.CUDA), s.NVML.State,
			s.DCGM.State, s.PodResources.State, s.KernelLog.State, len(rep.GPUs), len(rep.Findings), age(now, rep.Updated))
		for _, f := range rep.Findings {
			all = append(all, nodeFinding{rep.Node, f})
		}
	}
	if p.err != nil {
		return p.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	p = &printer{w: tw}
	header := false
	for _, r := range results {
		if r.Err != nil || len(r.Report.GPUs) == 0 {
			continue
		}
		if !header {
			p.f("\nNODE\tGPU\tPRODUCT\tARCH\tPODS\tPOWER\tLIMIT/DEFAULT\tTEMP\tUTIL\tMEMORY\tPCIE\tNOT READABLE\n")
			header = true
		}
		for _, g := range r.Report.GPUs {
			p.f("%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Report.Node, g.Index, g.Name, dash(g.Architecture),
				dash(strings.Join(g.Pods, ",")), power(g.Reading), limits(g), temp(g.Reading), util(g.Reading),
				memory(g.Reading), pcie(g.Reading), dash(unreadable(g.Capabilities)))
		}
	}
	if len(all) > 0 {
		slices.SortStableFunc(all, func(a, b nodeFinding) int {
			return cmp.Or(cmp.Compare(a.f.Rank(), b.f.Rank()), gpu.CompareFindings(a.f, b.f), cmp.Compare(a.node, b.node))
		})
		p.f("\nNODE\tGPU\tFINDING\tTIER\tPODS\tSINCE\tWHAT\n")
		for _, nf := range all {
			f := nf.f
			what := f.Recommendation
			if f.Note != "" {
				what += " [" + f.Note + "]"
			}
			p.f("%s\t%s\t%s\t%s\t%s\t%s\t%s\n", nf.node, gpuName(f), findingName(f), f.Tier,
				dash(strings.Join(f.Pods, ",")), age(now, f.Since), what)
		}
	}
	for _, r := range results {
		if r.Err == nil && len(r.Report.Errors) > 0 {
			keys := slices.Sorted(maps.Keys(r.Report.Errors))
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s %d", k, r.Report.Errors[k]))
			}
			p.f("\n%s agent errors: %s; last: %s\n", r.Report.Node, strings.Join(parts, ", "), r.Report.LastError)
		}
	}
	if p.err != nil {
		return p.err
	}
	return tw.Flush()
}

func findingName(f gpu.Finding) string {
	s := f.Detector + " " + f.Name
	if f.Class != "" {
		s += " (" + f.Class + ")"
	}
	return s
}

func gpuName(f gpu.Finding) string {
	if f.Index < 0 {
		return f.GPU
	}
	return fmt.Sprintf("%d", f.Index)
}

func power(r *gpu.Reading) string {
	if r == nil || r.PowerW == nil {
		return "-"
	}
	return fmt.Sprintf("%.0f W", *r.PowerW)
}

func limits(g gpu.GPUReport) string {
	if g.PowerLimitW == 0 {
		return "-"
	}
	if g.PowerDefaultW == 0 {
		return fmt.Sprintf("%.0f W", g.PowerLimitW)
	}
	return fmt.Sprintf("%.0f/%.0f W", g.PowerLimitW, g.PowerDefaultW)
}

func temp(r *gpu.Reading) string {
	if r == nil || r.TemperatureC == nil {
		return "-"
	}
	return fmt.Sprintf("%d °C", *r.TemperatureC)
}

func util(r *gpu.Reading) string {
	switch {
	case r == nil:
		return "-"
	case r.SMActive != nil:
		return fmt.Sprintf("SM %.0f%%", 100**r.SMActive)
	case r.UtilizationGPU != nil:
		return fmt.Sprintf("%d%%", *r.UtilizationGPU)
	}
	return "-"
}

func memory(r *gpu.Reading) string {
	if r == nil || r.MemoryUsedBytes == nil || r.MemoryTotal == nil {
		return "-"
	}
	const gib = 1 << 30
	return fmt.Sprintf("%.1f/%.0f GiB", float64(*r.MemoryUsedBytes)/gib, float64(*r.MemoryTotal)/gib)
}

func pcie(r *gpu.Reading) string {
	if r == nil || r.PCIeLink == "" {
		return "-"
	}
	return r.PCIeLink
}

// unreadable lists the capabilities a GPU does not give (not supported, no permission, error).
func unreadable(caps map[string]string) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(caps)) {
		if caps[k] != gpu.CapOK {
			out = append(out, k)
		}
	}
	if len(out) > 4 {
		return fmt.Sprintf("%s and %d more", strings.Join(out[:3], ", "), len(out)-3)
	}
	return strings.Join(out, ", ")
}
