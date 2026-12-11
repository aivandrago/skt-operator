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

// skt-gpu-agent is the GPU node agent of SKT (DaemonSet on GPU nodes), milestone G1: observe mode only.
// It reads NVML (dlopen of the driver's libnvidia-ml.so.1, no cgo), optionally the node's DCGM exporter,
// the kernel log for XIDs and the kubelet PodResources API, runs the GPU detectors and serves /metrics,
// /report and /healthz. It has no code that writes to a GPU.
package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"hypersurgery.dev/skt-operator/internal/gpu"
	"hypersurgery.dev/skt-operator/internal/gpu/nvml"
	"hypersurgery.dev/skt-operator/internal/gpu/podresources"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	var (
		listen   = flag.String("listen", ":9811", "address for /metrics, /report and /healthz")
		interval = flag.Duration("interval", gpu.DefaultInterval, "sample interval")
		node     = flag.String("node-name", os.Getenv("NODE_NAME"), "node name (env NODE_NAME)")
		lib      = flag.String("nvml", nvml.DefaultPath, "path or soname of the NVML library")
		dcgmURL  = flag.String("dcgm-url", "",
			"DCGM exporter metrics on this node, e.g. http://localhost:9400/metrics; empty = NVML only")
		podSock = flag.String("pod-resources", podresources.DefaultSocket,
			"kubelet PodResources socket; empty = no GPU-to-pod mapping")
		kmsg = flag.String("kmsg", "/dev/kmsg",
			"kernel log device for XIDs (falls back to syslog(2)); empty = do not read the kernel log")
	)
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("gpu-agent")

	if *node == "" {
		h, _ := os.Hostname()
		*node = h
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a := &gpu.Agent{Lib: &nvml.Library{Path: *lib}, Node: *node, Version: version, Interval: *interval, Log: log}
	if *dcgmURL != "" {
		a.DCGM = &gpu.DCGMScraper{URL: *dcgmURL, Client: &http.Client{Timeout: 5 * time.Second}}
	}
	if *podSock != "" {
		pr := &podresources.Client{Socket: *podSock}
		defer func() { _ = pr.Close() }()
		a.Pods = pr
	}
	if *kmsg != "" {
		kl := &gpu.KernelLog{Path: *kmsg, Interval: *interval, Boot: gpu.BootTime(time.Now())}
		go kl.Run(ctx)
		a.XIDs = kl
	}
	go a.Run(ctx)

	srv := &http.Server{Addr: *listen, Handler: gpu.Handler(a), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("Starting GPU agent", "node", *node, "version", version, "mode", "observe", "listen", *listen,
		"dcgm", *dcgmURL != "")
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error(err, "Could not serve HTTP")
		os.Exit(1)
	}
}
