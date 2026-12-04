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
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// ParseNetstat parses /proc/<pid>/net/netstat or /proc/<pid>/net/snmp: pairs of lines
// "TcpExt: Name1 Name2 ..." / "TcpExt: 1 2 ...". Keys are "TcpExt.Name1".
func ParseNetstat(r io.Reader) (map[string]uint64, error) {
	out := map[string]uint64{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var header []string
	var prefix string
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		p := strings.TrimSuffix(fields[0], ":")
		if header == nil || p != prefix {
			header, prefix = fields[1:], p
			continue
		}
		if len(fields)-1 != len(header) {
			return nil, fmt.Errorf("netstat %s: %d names, %d values", p, len(header), len(fields)-1)
		}
		for i, v := range fields[1:] {
			n, err := strconv.ParseInt(v, 10, 64) // some snmp fields (MaxConn) are -1
			if err != nil {
				return nil, fmt.Errorf("netstat %s.%s: %w", p, header[i], err)
			}
			if n >= 0 {
				out[p+"."+header[i]] = uint64(n)
			}
		}
		header = nil
	}
	return out, sc.Err()
}

// Softnet is the sum over CPUs of /proc/net/softnet_stat.
type Softnet struct {
	Processed, Dropped, TimeSqueeze uint64
	CPUs                            int
}

// ParseSoftnet parses /proc/net/softnet_stat: one line per CPU, hex columns
// processed, dropped, time_squeeze, ...
func ParseSoftnet(r io.Reader) (Softnet, error) {
	var s Softnet
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 3 {
			continue
		}
		var v [3]uint64
		for i := range v {
			n, err := strconv.ParseUint(f[i], 16, 64)
			if err != nil {
				return s, fmt.Errorf("softnet_stat: %w", err)
			}
			v[i] = n
		}
		s.Processed += v[0]
		s.Dropped += v[1]
		s.TimeSqueeze += v[2]
		s.CPUs++
	}
	return s, sc.Err()
}

// ParseConntrackStat parses /proc/net/stat/nf_conntrack: a header of column names, then one line
// of hex values per CPU. It returns per-column sums; "entries" is global and is skipped.
func ParseConntrackStat(r io.Reader) (map[string]uint64, error) {
	sc := bufio.NewScanner(r)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("nf_conntrack stat: empty")
	}
	header := strings.Fields(sc.Text())
	out := map[string]uint64{}
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != len(header) {
			continue
		}
		for i, name := range header {
			if name == "entries" {
				continue
			}
			n, err := strconv.ParseUint(f[i], 16, 64)
			if err != nil {
				return nil, fmt.Errorf("nf_conntrack stat %s: %w", name, err)
			}
			out[name] += n
		}
	}
	return out, sc.Err()
}

// ParseMemTotal returns MemTotal from /proc/meminfo in bytes.
func ParseMemTotal(r io.Reader) (uint64, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("meminfo: %w", err)
			}
			return kb * 1024, nil
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("meminfo: no MemTotal")
}

func readFileWith[T any](path string, parse func(io.Reader) (T, error)) (T, error) {
	f, err := os.Open(path)
	if err != nil {
		var zero T
		return zero, err
	}
	defer func() { _ = f.Close() }()
	return parse(f)
}

func readString(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func readUint(path string) (uint64, error) {
	s, err := readString(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(s, 10, 64)
}

// sysctlPath maps net.core.somaxconn to <proc>/sys/net/core/somaxconn.
func sysctlPath(proc, key string) string {
	return proc + "/sys/" + strings.ReplaceAll(key, ".", "/")
}
