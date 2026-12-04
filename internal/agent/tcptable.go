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
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
)

// tcpTimeWait is the state code of TIME_WAIT in /proc/net/tcp.
const tcpTimeWait = "06"

// TimeWait counts TIME_WAIT sockets per remote endpoint (address and port) of one network namespace.
type TimeWait struct {
	Total  int
	ByDest map[string]int
}

// Busiest returns the remote endpoint with the most TIME_WAIT sockets and their count.
func (t TimeWait) Busiest() (string, int) {
	var dest string
	var n int
	for d, c := range t.ByDest {
		if c > n || (c == n && d < dest) {
			dest, n = d, c
		}
	}
	return dest, n
}

// ParseTCPTable adds the TIME_WAIT sockets of /proc/<pid>/net/tcp or tcp6 to t. A socket reuses a
// local port only with a different remote endpoint, so TIME_WAIT to one endpoint is what exhausts the
// ephemeral port range (SPEC §10 D4).
func ParseTCPTable(r io.Reader, t *TimeWait) error {
	if t.ByDest == nil {
		t.ByDest = map[string]int{}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	first := true
	for sc.Scan() {
		if first { // header
			first = false
			continue
		}
		f := strings.Fields(sc.Text())
		if len(f) < 4 || f[3] != tcpTimeWait {
			continue
		}
		dest, err := endpoint(f[2])
		if err != nil {
			return err
		}
		t.Total++
		t.ByDest[dest]++
	}
	return sc.Err()
}

// endpoint decodes "0100007F:1F90" (IPv4) or a 32-digit IPv6 address: the kernel prints each 32-bit
// word of the address in host (little-endian) order and the port in hex.
func endpoint(s string) (string, error) {
	addrHex, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return "", fmt.Errorf("tcp table: bad endpoint %q", s)
	}
	raw, err := hex.DecodeString(addrHex)
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return "", fmt.Errorf("tcp table: bad address %q", addrHex)
	}
	for i := 0; i < len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return "", fmt.Errorf("tcp table: bad port %q", portHex)
	}
	addr, _ := netip.AddrFromSlice(raw)
	return netip.AddrPortFrom(addr.Unmap(), uint16(port)).String(), nil
}

// ParsePortRange parses ip_local_port_range: "32768\t60999".
func ParsePortRange(v string) (lo, hi uint64, err error) {
	n, err := parseInts(v, 2)
	if err != nil {
		return 0, 0, fmt.Errorf("ip_local_port_range: %w", err)
	}
	return n[0], n[1], nil
}

// WiderPortRange doubles the number of ephemeral ports, keeping the upper end at 65535 where possible
// and never going below 1024 (SPEC §10 D4: steps, range ≥ 1024–65535). ok is false at the maximum.
func WiderPortRange(lo, hi uint64) (string, bool) {
	const floor, ceil = 1024, 65535
	span := min((hi-lo+1)*2, ceil-floor+1)
	newHi := uint64(ceil)
	newLo := max(newHi-span+1, floor)
	if newLo >= lo && newHi <= hi {
		return "", false
	}
	return fmt.Sprintf("%d %d", newLo, newHi), true
}
