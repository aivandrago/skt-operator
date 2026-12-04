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
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Owners answers "who else sets this key" (SPEC §11) for the owners M2 checks: kubelet and the CNI.
type Owners struct {
	CNI string // detected CNI type, e.g. flannel, calico, cilium, aws-vpc-cni; "" if unknown
}

// cniCommon are keys every CNI depends on: forwarding, per-interface settings, bridge netfilter.
var cniCommon = []string{"net.ipv4.ip_forward", "net.ipv6.conf.all.forwarding", "net.ipv4.conf.", "net.ipv6.conf.",
	"net.bridge."}

// CNI names used in reports and owner checks.
const (
	CNICilium  = "cilium"
	CNICalico  = "calico"
	CNIFlannel = "flannel"
)

// cniKeys are extra key prefixes a CNI sets on the node.
var cniKeys = map[string][]string{
	CNICilium: {"net.core.bpf_jit_enable", "net.core.bpf_jit_harden", "kernel.unprivileged_bpf_disabled"},
	CNICalico: {"net.ipv4.neigh.", "net.ipv6.neigh."},
}

// Owner returns who owns a key: "kubelet", "cni/<type>", or "".
func (o Owners) Owner(key string) string {
	if IsKubeletKey(key) {
		return "kubelet"
	}
	if o.CNI == "" {
		return ""
	}
	for _, p := range append(slices.Clone(cniCommon), cniKeys[o.CNI]...) {
		if key == p || (strings.HasSuffix(p, ".") && strings.HasPrefix(key, p)) {
			return "cni/" + o.CNI
		}
	}
	return ""
}

// cniNames maps CNI plugin types to the names used in reports.
var cniNames = map[string]string{
	"flannel": CNIFlannel, "calico": CNICalico, "cilium-cni": CNICilium, "cilium": CNICilium,
	"aws-cni": "aws-vpc-cni", "egress-cni": "aws-vpc-cni", "bridge": "bridge", "ptp": "ptp", "weave-net": "weave",
	"azure-vnet": "azure-cni", "gke": "gke",
}

// DetectCNI reads the first CNI config (*.conflist or *.conf, sorted like the kubelet does) in the first
// directory that has one, and returns the type of its first plugin.
func DetectCNI(dirs ...string) string {
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		var files []string
		for _, e := range entries {
			if n := e.Name(); strings.HasSuffix(n, ".conflist") || strings.HasSuffix(n, ".conf") {
				files = append(files, n)
			}
		}
		slices.Sort(files)
		for _, f := range files {
			if t := cniType(filepath.Join(d, f)); t != "" {
				if n, ok := cniNames[t]; ok {
					return n
				}
				return t
			}
		}
	}
	return ""
}

func cniType(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var c struct {
		Type    string `json:"type"`
		Plugins []struct {
			Type string `json:"type"`
		} `json:"plugins"`
	}
	if json.Unmarshal(b, &c) != nil {
		return ""
	}
	if len(c.Plugins) > 0 {
		return c.Plugins[0].Type
	}
	return c.Type
}
