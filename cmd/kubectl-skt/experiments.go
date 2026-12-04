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

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sktv1alpha1 "hypersurgery.dev/skt-operator/api/v1alpha1"
	"hypersurgery.dev/skt-operator/internal/cli"
)

func sktClient(cfg *rest.Config) client.Client {
	scheme := runtime.NewScheme()
	if err := sktv1alpha1.AddToScheme(scheme); err != nil {
		fail(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fail(err)
	}
	return c
}

// experiments: `kubectl skt experiments` lists them; `kubectl skt experiments <name>` shows one.
func experiments(cfg *rest.Config, args []string) {
	c := sktClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if len(args) > 0 {
		e := &sktv1alpha1.TuningExperiment{}
		if err := c.Get(ctx, types.NamespacedName{Name: args[0]}, e); err != nil {
			fail(err)
		}
		if err := cli.RenderExperiment(os.Stdout, e); err != nil {
			fail(err)
		}
		return
	}
	var l sktv1alpha1.TuningExperimentList
	if err := c.List(ctx, &l); err != nil {
		fail(err)
	}
	if err := cli.RenderExperiments(os.Stdout, l.Items, time.Now()); err != nil {
		fail(err)
	}
}

// decide patches an experiment's spec: approve (canary), approve --rollout, or abort.
func decide(cfg *rest.Config, verb string, args []string) {
	fs := flag.NewFlagSet(verb, flag.ExitOnError)
	rollout := fs.Bool("rollout", false, "approve the rollout to the pool after an improved verdict")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fail(fmt.Errorf("usage: kubectl skt %s [--rollout] <experiment>", verb))
	}
	name := fs.Arg(0)
	field := "approved"
	switch {
	case verb == verbAbort:
		field = "abort"
	case *rollout:
		field = "rolloutApproved"
	}
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{field: true}})
	if err != nil {
		fail(err)
	}
	c := sktClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	e := &sktv1alpha1.TuningExperiment{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, e); err != nil {
		fail(err)
	}
	if err := c.Patch(ctx, e, client.RawPatch(types.MergePatchType, patch)); err != nil {
		fail(err)
	}
	fmt.Printf("%s: spec.%s=true (phase %s)\n", name, field, e.Status.Phase)
}
