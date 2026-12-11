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

// Package podresources maps GPUs to pods with the kubelet PodResources API (List), the way the DCGM
// exporter does. It is a separate package so the kubectl plugin, which reads internal/gpu reports, does not
// link gRPC.
package podresources

import (
	"context"
	"slices"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	podresourcesv1 "k8s.io/kubelet/pkg/apis/podresources/v1"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

// DefaultSocket is the kubelet's PodResources socket.
const DefaultSocket = "/var/lib/kubelet/pod-resources/kubelet.sock"

// ResourcePrefix matches nvidia.com/gpu and its renamed shared variants (nvidia.com/gpu.shared).
// MIG resources (nvidia.com/mig-*) carry MIG device UUIDs and are not mapped in G1.
const ResourcePrefix = "nvidia.com/gpu"

// Client lists pod resources over the kubelet socket. The connection is made lazily and kept.
type Client struct {
	Socket string
	conn   *grpc.ClientConn
	api    podresourcesv1.PodResourcesListerClient
}

// GPUPods implements gpu.PodLister.
func (c *Client) GPUPods(ctx context.Context) (map[string][]gpu.PodRef, error) {
	if c.api == nil {
		sock := c.Socket
		if sock == "" {
			sock = DefaultSocket
		}
		conn, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, err
		}
		c.conn, c.api = conn, podresourcesv1.NewPodResourcesListerClient(conn)
	}
	resp, err := c.api.List(ctx, &podresourcesv1.ListPodResourcesRequest{})
	if err != nil {
		return nil, err
	}
	return MapDevices(resp), nil
}

// Close closes the connection.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// MapDevices maps GPU UUIDs to the pods (and containers) they are allocated to. Time-sliced replicas
// ("GPU-…::3") map to their GPU, so a shared GPU lists every pod sharing it.
func MapDevices(resp *podresourcesv1.ListPodResourcesResponse) map[string][]gpu.PodRef {
	out := map[string][]gpu.PodRef{}
	for _, p := range resp.GetPodResources() {
		for _, c := range p.GetContainers() {
			for _, d := range c.GetDevices() {
				if !strings.HasPrefix(d.GetResourceName(), ResourcePrefix) {
					continue
				}
				for _, id := range d.GetDeviceIds() {
					uuid, _, _ := strings.Cut(id, "::")
					ref := gpu.PodRef{Namespace: p.GetNamespace(), Name: p.GetName(), Container: c.GetName()}
					if !slices.Contains(out[uuid], ref) {
						out[uuid] = append(out[uuid], ref)
					}
				}
			}
		}
	}
	return out
}

var _ gpu.PodLister = (*Client)(nil)
