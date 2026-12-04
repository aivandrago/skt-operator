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

// skt-agent is the SKT node agent (DaemonSet): detectors, capability probe, and (M2) the sysctl applier
// that holds the values of the node's NodeTuningState. `skt-agent cycle` is the apply/restore check.
package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
	"hypersurgery.dev/skt-operator/internal/agent"
	"hypersurgery.dev/skt-operator/internal/bpf"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "cycle" {
		os.Exit(cycle(os.Args[2:]))
	}
	var (
		listen      = flag.String("listen", ":9810", "address for /metrics, /report and /healthz")
		interval    = flag.Duration("interval", 10*time.Second, "sample interval")
		proc        = flag.String("proc", "/proc", "procfs of the host PID namespace")
		sys         = flag.String("sys", "/sys", "sysfs")
		node        = flag.String("node-name", os.Getenv("NODE_NAME"), "node name (env NODE_NAME)")
		noKube      = flag.Bool("no-kube", false, "run without the API server: detectors only")
		observeOnly = flag.Bool("observe-only", false, "never write a kernel parameter (M1 behaviour)")
		useBPF      = flag.Bool("ebpf", true,
			"load the eBPF probes (D4 EADDRNOTAVAIL, D6 RTT); without BTF the agent runs counters-only")
		statePath = flag.String("state", "/var/lib/skt/state.json", "snapshot store on the host")
		cniDirs   = flag.String("cni-conf-dirs",
			"/proc/1/root/etc/cni/net.d,/proc/1/root/var/lib/rancher/k3s/agent/etc/cni/net.d",
			"CNI config directories, for owner checks")
	)
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("agent")

	if *node == "" {
		h, _ := os.Hostname()
		*node = h
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a := &agent.Agent{Proc: *proc, Sys: *sys, Node: *node, Version: version, Interval: *interval, Log: log}
	if *useBPF {
		probes, err := bpf.Load()
		if err != nil {
			log.Info("Running in counters-only mode: could not load the eBPF probes", "error", err.Error())
		} else {
			defer func() { _ = probes.Close() }()
			a.BPF = probes
			log.Info("Loaded the eBPF probes")
		}
	}
	mode := "observe"
	if !*noKube {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			log.Error(err, "Could not load in-cluster config")
			os.Exit(1)
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			log.Error(err, "Could not create Kubernetes client")
			os.Exit(1)
		}
		pods := &agent.NodePods{Client: cs, Node: *node, Refresh: 30 * time.Second, Log: log}
		go pods.Run(ctx)
		a.Pods = pods
		if !*observeOnly {
			ns, err := nodeState(cfg, a, pods, *proc, *node, *statePath, *cniDirs, log)
			if err != nil {
				log.Error(err, "Could not start the applier")
				os.Exit(1)
			}
			mode = "apply"
			go ns.Run(ctx, *interval)
		}
	}
	go a.Run(ctx)

	srv := &http.Server{Addr: *listen, Handler: agent.Handler(a), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("Starting agent", "node", *node, "version", version, "mode", mode, "listen", *listen)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error(err, "Could not serve HTTP")
		os.Exit(1)
	}
}

func nodeState(cfg *rest.Config, a *agent.Agent, pods *agent.NodePods, proc, node, statePath, cniDirs string,
	log logr.Logger) (*agent.NodeState, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := sktv1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	b := record.NewBroadcaster()
	b.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: cs.CoreV1().Events("")})
	rec := b.NewRecorder(scheme, corev1.EventSource{Component: "skt-agent", Host: node})

	st, err := agent.LoadStore(statePath)
	if err != nil {
		return nil, err
	}
	mem, err := readMem(proc)
	if err != nil {
		return nil, err
	}
	cni := agent.DetectCNI(strings.Split(cniDirs, ",")...)
	log.Info("Loaded snapshot store", "path", statePath, "entries", len(st.Entries), "cni", cni)
	ap := &agent.Applier{Proc: proc, Store: st, Owners: agent.Owners{CNI: cni}, Mem: mem}
	a.Conflicts = ap.Conflicts
	return &agent.NodeState{Client: c, Recorder: rec, Node: node, Proc: proc, Agent: a, Applier: ap, Pods: pods,
		Log: log}, nil
}
