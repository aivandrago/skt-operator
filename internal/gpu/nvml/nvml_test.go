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

package nvml

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"unsafe"

	"hypersurgery.dev/skt-operator/internal/gpu"
)

// The binding needs a GPU to be exercised; without one these tests check what can be checked.

func TestMissingLibrary(t *testing.T) {
	l := &Library{Path: "/nonexistent/libnvidia-ml.so.1"}
	if err := l.Init(); err == nil || !strings.Contains(err.Error(), "libnvidia-ml") {
		t.Fatalf("Init: %v", err)
	}
	if err := l.Shutdown(); err != nil {
		t.Errorf("Shutdown after a failed Init: %v", err)
	}
	if _, err := l.DeviceCount(); !errors.Is(err, gpu.ErrFunctionNotFound) {
		t.Errorf("DeviceCount without a library: %v", err)
	}
	d := &Device{l: l}
	if _, err := d.PowerUsage(); !gpu.Unsupported(err) {
		t.Errorf("getter without a library: %v", err)
	}
	if _, _, err := d.PCIeThroughput(); !gpu.Unsupported(err) {
		t.Errorf("two-value getter without a library: %v", err)
	}
}

// The Go structs must have the size of the C structs NVML writes into.
func TestStructLayout(t *testing.T) {
	for name, c := range map[string][2]uintptr{
		"nvmlMemory_t":      {unsafe.Sizeof(cMemory{}), 24},
		"nvmlUtilization_t": {unsafe.Sizeof(cUtilization{}), 8},
		"nvmlPciInfo_t":     {unsafe.Sizeof(cPciInfo{}), 68},
	} {
		if c[0] != c[1] {
			t.Errorf("%s: %d bytes, C has %d", name, c[0], c[1])
		}
	}
}

// Observe only: no NVML write, reset or tier C symbol may be bound (docs/gpu.md §11).
func TestNoWriteSymbols(t *testing.T) {
	src, err := os.ReadFile("nvml.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, sym := range regexp.MustCompile(`"(nvml\w+)"`).FindAllStringSubmatch(string(src), -1) {
		name := sym[1]
		if !strings.HasPrefix(name, "nvmlDeviceGet") && !strings.HasPrefix(name, "nvmlSystemGet") &&
			name != "nvmlInit_v2" && name != "nvmlInit" && name != "nvmlShutdown" {
			t.Errorf("symbol %s is not a getter", name)
		}
	}
	if regexp.MustCompile(`"nvml\w*(Set|Reset|Clear)\w*"`).Match(src) {
		t.Error("a set, reset or clear call is named in the binding")
	}
}

func TestCString(t *testing.T) {
	if got := cString([]byte("550.127.05\x00garbage")); got != "550.127.05" {
		t.Errorf("got %q", got)
	}
	if got := cString([]byte("full")); got != "full" {
		t.Errorf("got %q", got)
	}
}
