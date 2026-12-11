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

// kubectl-skt is the kubectl plugin of SKT Operator. `kubectl skt report` and `kubectl skt gpu` read every
// agent's report through the API server (pods/proxy), so they need no extra network access to the nodes; `experiments`,
// `approve` and `abort` work on TuningExperiments.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"hypersurgery.dev/skt-operator/internal/agent"
	"hypersurgery.dev/skt-operator/internal/cli"
	"hypersurgery.dev/skt-operator/internal/gpu"
)

const usage = `Usage:
  kubectl skt report [flags]              kernel symptoms and tier A recommendations from every agent
  kubectl skt gpu [flags]                 GPU inventory and findings from every skt-gpu-agent (same flags)
  kubectl skt experiments [name]          TuningExperiments, or one in full
  kubectl skt approve [--rollout] <name>  start the canary, or (--rollout) the rollout after "improved"
  kubectl skt abort <name>                restore every node and end the experiment

Flags of report:
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "report", "gpu":
	case "experiments", "experiment", "tx":
		experiments(restConfig(""), os.Args[2:])
		return
	case "approve", verbAbort:
		decide(restConfig(""), os.Args[1], os.Args[2:])
		return
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	ns := fs.String("namespace", "skt-system", "namespace of the agent DaemonSet")
	node := fs.String("node", "", "only this node")
	out := fs.String("o", "text", "output: text or json")
	kubeconfig := fs.String("kubeconfig", "", "path to a kubeconfig (default: KUBECONFIG or ~/.kube/config)")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage); fs.PrintDefaults() }
	_ = fs.Parse(os.Args[2:])

	cfg := restConfig(*kubeconfig)
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if os.Args[1] == "gpu" {
		gpuReport(ctx, cs, *ns, *node, *out)
		return
	}

	results, err := collect(ctx, cs, *ns, *node)
	if err != nil {
		fail(err)
	}
	if *out == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		reports := make([]*agent.Report, 0, len(results))
		for _, r := range results {
			if r.Report != nil {
				reports = append(reports, r.Report)
			}
		}
		if err := enc.Encode(reports); err != nil {
			fail(err)
		}
		return
	}
	if err := cli.Render(os.Stdout, results, time.Now()); err != nil {
		fail(err)
	}
}

func collect(ctx context.Context, cs kubernetes.Interface, ns, node string) ([]cli.NodeResult, error) {
	fetched, err := fetchReports[agent.Report](ctx, cs, ns, node, "skt-agent", "9810")
	if err != nil {
		return nil, err
	}
	results := make([]cli.NodeResult, 0, len(fetched))
	for _, f := range fetched {
		results = append(results, cli.NodeResult{Node: f.node, Report: f.report, Err: f.err})
	}
	return results, nil
}

// fetched is one agent pod's /report.
type fetched[T any] struct {
	node   string
	report *T
	err    error
}

// fetchReports reads /report of every pod of an agent DaemonSet (label app.kubernetes.io/name=<name>)
// through the API server (pods/proxy), sorted by node.
func fetchReports[T any](ctx context.Context, cs kubernetes.Interface, ns, node, name, port string) ([]fetched[T],
	error) {
	pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + name})
	if err != nil {
		return nil, err
	}
	if len(pods.Items) == 0 {
		return nil, fmt.Errorf("no %s pods in namespace %s", name, ns)
	}
	var results []fetched[T]
	for _, p := range pods.Items {
		if node != "" && p.Spec.NodeName != node {
			continue
		}
		res := fetched[T]{node: p.Spec.NodeName}
		if p.Status.Phase != corev1.PodRunning {
			res.err = fmt.Errorf("agent pod %s is %s", p.Name, p.Status.Phase)
			results = append(results, res)
			continue
		}
		raw, err := cs.CoreV1().Pods(ns).ProxyGet("http", p.Name, port, "/report", nil).DoRaw(ctx)
		if err != nil {
			res.err = err
		} else {
			var rep T
			if err := json.Unmarshal(raw, &rep); err != nil {
				res.err = err
			} else {
				res.report = &rep
			}
		}
		results = append(results, res)
	}
	slices.SortFunc(results, func(a, b fetched[T]) int { return strings.Compare(a.node, b.node) })
	return results, nil
}

// gpuReport is `kubectl skt gpu`: the reports of the skt-gpu-agent pods.
func gpuReport(ctx context.Context, cs kubernetes.Interface, ns, node, out string) {
	fetched, err := fetchReports[gpu.Report](ctx, cs, ns, node, "skt-gpu-agent", "9811")
	if err != nil {
		fail(err)
	}
	results := make([]cli.GPUNodeResult, 0, len(fetched))
	reports := make([]*gpu.Report, 0, len(fetched))
	for _, f := range fetched {
		results = append(results, cli.GPUNodeResult{Node: f.node, Report: f.report, Err: f.err})
		if f.report != nil {
			reports = append(reports, f.report)
		}
	}
	if out == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(reports); err != nil {
			fail(err)
		}
		return
	}
	if err := cli.RenderGPU(os.Stdout, results, time.Now()); err != nil {
		fail(err)
	}
}

const verbAbort = "abort"

func restConfig(kubeconfig string) *rest.Config {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		fail(err)
	}
	return cfg
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "kubectl skt:", err)
	os.Exit(1)
}
