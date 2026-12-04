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

package bpf

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMedianRTTms(t *testing.T) {
	h := make([]uint64, RTTBuckets)
	if MedianRTTms(h) != 0 {
		t.Error("empty")
	}
	h[16] = 10 // 65.5–131 ms
	h[10] = 3  // ~1–2 ms
	got := MedianRTTms(h)
	if got < 65 || got > 131 {
		t.Errorf("median %v ms, want within bucket 16", got)
	}
}

func TestObjectEmbedded(t *testing.T) {
	if len(object) == 0 || string(object[1:4]) != "ELF" {
		t.Fatal("skt_bpfel.o is not embedded")
	}
}

// TestLoadAndCountEADDRNOTAVAIL loads the probes into the running kernel (needs root and BTF), runs out of
// local ports in a fresh network namespace and expects the probe to count it there. Opt-in:
// SKT_BPF_TEST=1 go test ./internal/bpf/ (run it on a lab or CI VM, not on a production host).
func TestLoadAndCountEADDRNOTAVAIL(t *testing.T) {
	if os.Getenv("SKT_BPF_TEST") != "1" {
		t.Skip("set SKT_BPF_TEST=1 to load the probes into this kernel")
	}
	p, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	ino, fails, err := exhaustPortsInNewNetns()
	if err != nil {
		t.Fatal(err)
	}
	if fails == 0 {
		t.Fatal("no connect() failed with EADDRNOTAVAIL")
	}
	st, err := p.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if got := st[ino].Eaddrnotavail; got != uint64(fails) {
		t.Fatalf("probe counted %d in netns %d, connect() failed %d times (all: %v)", got, ino, fails, st)
	}
	if err := p.Prune(map[uint64]bool{}); err != nil {
		t.Fatal(err)
	}
	if st, _ := p.Stats(); len(st) != 0 {
		t.Errorf("prune left %v", st)
	}
}

// exhaustPortsInNewNetns: on a locked thread, a new netns with lo up and a two-port range; connections
// to one listener until connect() fails. Returns the netns inode and the number of EADDRNOTAVAIL.
func exhaustPortsInNewNetns() (uint64, int, error) {
	type result struct {
		ino   uint64
		fails int
		err   error
	}
	ch := make(chan result)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread dies in its own netns
		r := result{}
		defer func() { ch <- r }()
		if r.err = unix.Unshare(unix.CLONE_NEWNET); r.err != nil {
			return
		}
		var st unix.Stat_t
		if r.err = unix.Stat(fmt.Sprintf("/proc/self/task/%d/ns/net", unix.Gettid()), &st); r.err != nil {
			return
		}
		r.ino = st.Ino
		if r.err = loUp(); r.err != nil {
			return
		}
		// /proc/sys/net belongs to the netns of the thread that opens it: this one
		if r.err = os.WriteFile("/proc/sys/net/ipv4/ip_local_port_range", []byte("40000 40001"), 0); r.err != nil {
			return
		}
		ln, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err != nil {
			r.err = err
			return
		}
		addr := &unix.SockaddrInet4{Port: 5000, Addr: [4]byte{127, 0, 0, 1}}
		if r.err = unix.Bind(ln, addr); r.err != nil {
			return
		}
		if r.err = unix.Listen(ln, 16); r.err != nil {
			return
		}
		for range 6 {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
			if err != nil {
				r.err = err
				return
			}
			err = unix.Connect(fd, addr)
			if errors.Is(err, unix.EADDRNOTAVAIL) {
				r.fails++
			} else if err != nil {
				r.err = err
				return
			}
		}
	}()
	r := <-ch
	return r.ino, r.fails, r.err
}

func loUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}
