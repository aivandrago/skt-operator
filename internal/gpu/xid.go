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

package gpu

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// XIDEvent is one NVRM Xid line of the kernel log.
type XIDEvent struct {
	At      time.Time `json:"at"`
	BusID   string    `json:"busId"` // normalised, see NormalizeBusID
	XID     int       `json:"xid"`
	Class   string    `json:"class"`
	Message string    `json:"message"`
}

// XIDSource gives the XIDs logged since the last call, without blocking.
type XIDSource interface {
	Drain() []XIDEvent
	// State is "kmsg", "syslog", "starting" or "unavailable: <why>".
	State() string
}

// NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, name=python, GPU has fallen off the bus.
var xidRe = regexp.MustCompile(`NVRM: Xid \(PCI:([0-9a-fA-F]+):([0-9a-fA-F]+):([0-9a-fA-F]+)(?:\.[0-9a-fA-F]+)?\): (\d+),\s*(.*)`)

// ParseXID parses the message part of a kernel log record. ok is false for anything that is not an XID.
func ParseXID(msg string) (XIDEvent, bool) {
	m := xidRe.FindStringSubmatch(msg)
	if m == nil {
		return XIDEvent{}, false
	}
	xid, err := strconv.Atoi(m[4])
	if err != nil {
		return XIDEvent{}, false
	}
	bus, err := busKey(m[1], m[2], m[3])
	if err != nil {
		return XIDEvent{}, false
	}
	class, _ := ClassifyXID(xid)
	return XIDEvent{BusID: bus, XID: xid, Class: class, Message: strings.TrimSpace(m[5])}, true
}

func busKey(domain, bus, dev string) (string, error) {
	d, err1 := strconv.ParseUint(domain, 16, 32)
	b, err2 := strconv.ParseUint(bus, 16, 8)
	v, err3 := strconv.ParseUint(dev, 16, 8)
	if err := errors.Join(err1, err2, err3); err != nil {
		return "", err
	}
	return fmt.Sprintf("%04x:%02x:%02x", d&0xffff, b, v), nil
}

// NormalizeBusID turns NVML's "00000000:3B:00.0" and the kernel's "0000:3b:00" into "0000:3b:00", so XIDs
// can be matched to GPUs. It returns s unchanged when it cannot parse it.
func NormalizeBusID(s string) string {
	s = strings.TrimPrefix(s, "PCI:")
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	p := strings.Split(s, ":")
	if len(p) != 3 {
		return s
	}
	k, err := busKey(p[0], p[1], p[2])
	if err != nil {
		return s
	}
	return k
}

// ParseKmsgRecord splits a /dev/kmsg record "prio,seq,usec,flags[,...];message" into the time since boot
// and the message.
func ParseKmsgRecord(rec string) (since time.Duration, msg string, ok bool) {
	head, msg, found := strings.Cut(rec, ";")
	if !found {
		return 0, "", false
	}
	f := strings.Split(head, ",")
	if len(f) < 3 {
		return 0, "", false
	}
	us, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil {
		return 0, "", false
	}
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i] // continuation lines (" KEY=value") follow the first newline
	}
	return time.Duration(us) * time.Microsecond, msg, true
}

// ParseSyslogLine splits a syslog(2) READ_ALL line "<4>[ 1234.567890] message" into the time since boot
// and the message.
func ParseSyslogLine(line string) (since time.Duration, msg string, ok bool) {
	if strings.HasPrefix(line, "<") {
		if i := strings.IndexByte(line, '>'); i > 0 {
			line = line[i+1:]
		}
	}
	if !strings.HasPrefix(line, "[") {
		return 0, "", false
	}
	end := strings.IndexByte(line, ']')
	if end < 0 {
		return 0, "", false
	}
	secs, err := strconv.ParseFloat(strings.TrimSpace(line[1:end]), 64)
	if err != nil {
		return 0, "", false
	}
	return time.Duration(secs * float64(time.Second)), strings.TrimSpace(line[end+1:]), true
}

// KernelLog follows the kernel log for XIDs in its own goroutine, so the sample loop never blocks on it.
// It reads /dev/kmsg when it can open it; a container that is not privileged usually cannot (the device
// cgroup denies the device), and it then polls syslog(2) READ_ALL, which needs CAP_SYSLOG only.
// The whole kernel ring buffer is read at start, so XIDs since boot (if still in the buffer) are found.
type KernelLog struct {
	Path     string        // default /dev/kmsg
	Interval time.Duration // syslog(2) poll interval
	Boot     time.Time     // boot time, to turn the log's time since boot into a time
	// MaxEvents bounds the buffer between two Drain calls; older events are dropped.
	MaxEvents int

	mu     sync.Mutex
	events []XIDEvent
	state  string
}

// Run reads until ctx is done.
func (k *KernelLog) Run(ctx context.Context) {
	path := k.Path
	if path == "" {
		path = "/dev/kmsg"
	}
	k.setState("starting")
	f, err := os.Open(path)
	if err == nil {
		k.setState("kmsg")
		k.followKmsg(ctx, f)
		return
	}
	kmsgErr := err
	if _, err := unix.Klogctl(unix.SYSLOG_ACTION_SIZE_BUFFER, nil); err != nil {
		k.setState(fmt.Sprintf("unavailable: %s: %v; syslog(2): %v", path, kmsgErr, err))
		return
	}
	k.setState("syslog")
	k.pollSyslog(ctx)
}

func (k *KernelLog) followKmsg(ctx context.Context, f *os.File) {
	go func() { <-ctx.Done(); _ = f.Close() }()
	buf := make([]byte, 16<<10)
	for {
		n, err := f.Read(buf)
		if err != nil {
			if errors.Is(err, syscall.EPIPE) {
				continue // records were overwritten before we read them
			}
			if ctx.Err() == nil {
				k.setState("unavailable: " + err.Error())
			}
			return
		}
		if since, msg, ok := ParseKmsgRecord(string(buf[:n])); ok {
			k.add(since, msg)
		}
	}
}

func (k *KernelLog) pollSyslog(ctx context.Context) {
	interval := k.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	var last time.Duration = -1
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		size, err := unix.Klogctl(unix.SYSLOG_ACTION_SIZE_BUFFER, nil)
		if err == nil && size > 0 {
			buf := make([]byte, size)
			n, err := unix.Klogctl(unix.SYSLOG_ACTION_READ_ALL, buf)
			if err == nil {
				last = k.addSyslog(buf[:n], last)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// addSyslog adds the XIDs of a READ_ALL dump newer than last and returns the newest time seen.
func (k *KernelLog) addSyslog(dump []byte, last time.Duration) time.Duration {
	sc := bufio.NewScanner(bytes.NewReader(dump))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	newest := last
	for sc.Scan() {
		since, msg, ok := ParseSyslogLine(sc.Text())
		if !ok || since <= last {
			continue
		}
		newest = max(newest, since)
		k.add(since, msg)
	}
	return newest
}

func (k *KernelLog) add(since time.Duration, msg string) {
	ev, ok := ParseXID(msg)
	if !ok {
		return
	}
	ev.At = k.Boot.Add(since)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.events = append(k.events, ev)
	limit := k.MaxEvents
	if limit <= 0 {
		limit = 1024
	}
	if len(k.events) > limit {
		k.events = k.events[len(k.events)-limit:]
	}
}

func (k *KernelLog) setState(s string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.state = s
}

// Drain implements XIDSource.
func (k *KernelLog) Drain() []XIDEvent {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := k.events
	k.events = nil
	return out
}

// State implements XIDSource.
func (k *KernelLog) State() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.state == "" {
		return "starting"
	}
	return k.state
}

// BootTime is now minus CLOCK_MONOTONIC, the clock of kernel log timestamps.
func BootTime(now time.Time) time.Time {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return now
	}
	return now.Add(-time.Duration(ts.Nano()))
}
