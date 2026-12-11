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

package podresources

import (
	"context"
	"net"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"google.golang.org/grpc"
	podresourcesv1 "k8s.io/kubelet/pkg/apis/podresources/v1"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

const (
	nsWeb  = "web"
	server = "server"
	gpuA   = "GPU-000000a0-0000-4000-8000-000000000000"
	gpuB   = "GPU-000000a1-0000-4000-8000-000000000001"
)

func dev(resource string, ids ...string) *podresourcesv1.ContainerDevices {
	return &podresourcesv1.ContainerDevices{ResourceName: resource, DeviceIds: ids}
}

func fixture() *podresourcesv1.ListPodResourcesResponse {
	return &podresourcesv1.ListPodResourcesResponse{PodResources: []*podresourcesv1.PodResources{
		{Name: "trainer-0", Namespace: "ml", Containers: []*podresourcesv1.ContainerResources{
			{Name: "main", Devices: []*podresourcesv1.ContainerDevices{dev("nvidia.com/gpu", gpuA)}},
			{Name: "sidecar", Devices: []*podresourcesv1.ContainerDevices{dev("example.com/fpga", "fpga0")}},
		}},
		// time-slicing: two pods on replicas of the same GPU, renamed resource
		{Name: "infer-a", Namespace: nsWeb, Containers: []*podresourcesv1.ContainerResources{
			{Name: server, Devices: []*podresourcesv1.ContainerDevices{dev("nvidia.com/gpu.shared", gpuB+"::0", gpuB+"::1")}},
		}},
		{Name: "infer-b", Namespace: nsWeb, Containers: []*podresourcesv1.ContainerResources{
			{Name: server, Devices: []*podresourcesv1.ContainerDevices{dev("nvidia.com/gpu.shared", gpuB+"::2")}},
		}},
		// MIG devices are not whole GPUs
		{Name: "mig", Namespace: "ml", Containers: []*podresourcesv1.ContainerResources{
			{Name: "c", Devices: []*podresourcesv1.ContainerDevices{dev("nvidia.com/mig-1g.10gb", "MIG-1234")}},
		}},
		{Name: "cpu-only", Namespace: "default", Containers: []*podresourcesv1.ContainerResources{{Name: "c"}}},
	}}
}

func TestMapDevices(t *testing.T) {
	got := MapDevices(fixture())
	want := map[string][]gpu.PodRef{
		gpuA: {{Namespace: "ml", Name: "trainer-0", Container: "main"}},
		gpuB: {{Namespace: nsWeb, Name: "infer-a", Container: server}, {Namespace: nsWeb, Name: "infer-b", Container: server}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

type lister struct {
	podresourcesv1.UnimplementedPodResourcesListerServer
}

func (lister) List(context.Context, *podresourcesv1.ListPodResourcesRequest) (*podresourcesv1.ListPodResourcesResponse, error) {
	return fixture(), nil
}

// TestClient runs a PodResources server on a unix socket, as the kubelet does.
func TestClient(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "kubelet.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	podresourcesv1.RegisterPodResourcesListerServer(s, lister{})
	go func() { _ = s.Serve(lis) }()
	defer s.Stop()

	c := &Client{Socket: sock}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, err := c.GPUPods(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || len(m[gpuB]) != 2 {
		t.Errorf("got %+v", m)
	}

	missing := &Client{Socket: filepath.Join(t.TempDir(), "none.sock")}
	if _, err := missing.GPUPods(ctx); err == nil {
		t.Error("no error without a socket")
	}
}
