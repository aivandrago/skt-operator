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
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Netns is one network namespace on the node and one process that lives in it.
type Netns struct {
	Inode  uint64
	PID    int
	PodUID string // empty for the host namespace and for processes outside pods
	Host   bool
}

// podUIDRe matches the pod UID in a cgroup path, for the cgroupfs driver
// (/kubepods/besteffort/pod<uid>/...) and the systemd driver (kubepods-besteffort-pod<uid_with_underscores>.slice).
var podUIDRe = regexp.MustCompile(`pod([0-9a-f]{8}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{12})`)

// PodUIDFromCgroup returns the pod UID found in the contents of /proc/<pid>/cgroup, or "".
func PodUIDFromCgroup(cgroup string) string {
	m := podUIDRe.FindStringSubmatch(cgroup)
	if m == nil {
		return ""
	}
	return strings.ReplaceAll(m[1], "_", "-")
}

func netnsInode(proc string, pid int) (uint64, error) {
	link, err := os.Readlink(fmt.Sprintf("%s/%d/ns/net", proc, pid))
	if err != nil {
		return 0, err
	}
	// "net:[4026531840]"
	s := strings.TrimSuffix(strings.TrimPrefix(link, "net:["), "]")
	return strconv.ParseUint(s, 10, 64)
}

// ListNetns returns one entry per network namespace, with the lowest PID in it. The host namespace is
// the one of PID 1. Processes that exit while being read are skipped.
func ListNetns(proc string) ([]Netns, error) {
	host, err := netnsInode(proc, 1)
	if err != nil {
		return nil, fmt.Errorf("host netns: %w", err)
	}
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, err
	}
	byInode := map[uint64]*Netns{host: {Inode: host, PID: 1, Host: true}}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == 1 {
			continue
		}
		ino, err := netnsInode(proc, pid)
		if err != nil {
			continue
		}
		if n, ok := byInode[ino]; ok {
			if n.PodUID == "" && !n.Host {
				n.PodUID = podUID(proc, pid)
			}
			continue
		}
		byInode[ino] = &Netns{Inode: ino, PID: pid, PodUID: podUID(proc, pid)}
	}
	out := make([]Netns, 0, len(byInode))
	for _, n := range byInode {
		out = append(out, *n)
	}
	slices.SortFunc(out, func(a, b Netns) int { return a.PID - b.PID })
	return out, nil
}

func podUID(proc string, pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/cgroup", proc, pid))
	if err != nil {
		return ""
	}
	return PodUIDFromCgroup(string(b))
}

// ReadSysctlIn reads a sysctl as seen from the network namespace of pid. /proc/sys/net shows the
// namespace of the reading thread, so the read happens on a locked OS thread that joins the namespace.
// The thread is never unlocked: Go ends it with the goroutine, so no pooled thread is left in a pod's
// namespace. Needs CAP_SYS_ADMIN. Only reads: the agent writes nothing in observe mode.
func ReadSysctlIn(proc string, pid int, key string) (string, error) {
	type result struct {
		v   string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		f, err := os.Open(fmt.Sprintf("%s/%d/ns/net", proc, pid))
		if err != nil {
			ch <- result{err: err}
			return
		}
		defer func() { _ = f.Close() }()
		if err := unix.Setns(int(f.Fd()), unix.CLONE_NEWNET); err != nil {
			ch <- result{err: fmt.Errorf("setns: %w", err)}
			return
		}
		v, err := readString(sysctlPath(proc, key))
		ch <- result{v, err}
	}()
	r := <-ch
	return r.v, r.err
}

// WriteSysctlIn writes a sysctl in the network namespace of pid, the same way ReadSysctlIn reads it
// (mode B, SPEC §6). Needs CAP_SYS_ADMIN and a writable /proc/sys (privileged agent).
func WriteSysctlIn(proc string, pid int, key, value string) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		f, err := os.Open(fmt.Sprintf("%s/%d/ns/net", proc, pid))
		if err != nil {
			ch <- err
			return
		}
		defer func() { _ = f.Close() }()
		if err := unix.Setns(int(f.Fd()), unix.CLONE_NEWNET); err != nil {
			ch <- fmt.Errorf("setns: %w", err)
			return
		}
		ch <- os.WriteFile(sysctlPath(proc, key), []byte(value), 0o644)
	}()
	return <-ch
}

// BootID identifies the current boot; it changes after a reboot.
func BootID(proc string) string {
	v, _ := readString(proc + "/sys/kernel/random/boot_id")
	return v
}
