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
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// NodePods resolves pod UIDs to names by listing the pods of one node every Refresh.
type NodePods struct {
	Client  kubernetes.Interface
	Node    string
	Refresh time.Duration
	Log     logr.Logger

	mu    sync.RWMutex
	byUID map[string]PodRef
}

// Pod implements PodResolver.
func (p *NodePods) Pod(uid string) (PodRef, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	r, ok := p.byUID[uid]
	return r, ok
}

// All returns the pods of the node from the last list.
func (p *NodePods) All() []PodRef {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]PodRef, 0, len(p.byUID))
	for _, r := range p.byUID {
		out = append(out, r)
	}
	return out
}

// Run lists pods until ctx is done.
func (p *NodePods) Run(ctx context.Context) {
	t := time.NewTicker(p.Refresh)
	defer t.Stop()
	for {
		p.list(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (p *NodePods) list(ctx context.Context) {
	l, err := p.Client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + p.Node})
	if err != nil {
		p.Log.Error(err, "Could not list Pods on the node", "node", p.Node)
		return
	}
	m := make(map[string]PodRef, len(l.Items))
	for _, pod := range l.Items {
		m[string(pod.UID)] = PodRef{Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID), Labels: pod.Labels}
	}
	p.mu.Lock()
	p.byUID = m
	p.mu.Unlock()
}
