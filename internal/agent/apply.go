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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Target is where a parameter is applied: the host's network namespace or one pod's.
type Target struct {
	Name  string // "node" or "pod <namespace>/<name>"
	Host  bool
	PID   int    // a process in the pod's network namespace (pods only)
	Netns uint64 // namespace inode (pods only); a restarted pod is a new target
}

const targetNodeID = "node"

// TargetNode is the host target.
var TargetNode = Target{Name: targetNodeID, Host: true}

// ID identifies a target across samples.
func (t Target) ID() string {
	if t.Host {
		return targetNodeID
	}
	return t.Name + "@" + strconv.FormatUint(t.Netns, 10)
}

// Desired is one value to hold on one target.
type Desired struct {
	Backend    string
	Key        string
	Value      string
	Experiment string
	Target     Target
}

// Entry is one managed parameter on one target, kept in the snapshot store.
type Entry struct {
	Backend    string    `json:"backend"`
	Key        string    `json:"key"`
	Target     string    `json:"target"`
	TargetID   string    `json:"targetID"`
	Original   string    `json:"original"`
	Applied    string    `json:"applied"`
	Experiment string    `json:"experiment,omitempty"`
	Taken      time.Time `json:"taken"`
	Since      time.Time `json:"since"`
	// Conflict is set when someone else changed the value: SKT stops managing it (SPEC §11).
	Conflict       string    `json:"conflict,omitempty"`
	ConflictDetail string    `json:"conflictDetail,omitempty"`
	ConflictSince  time.Time `json:"conflictSince,omitzero"`
}

func entryID(backend, key, targetID string) string { return backend + ":" + key + "|" + targetID }

// Store is the snapshot store on the host (/var/lib/skt/state.json): original values are saved here
// before the first write, so a restarted agent, or one after a reboot, still knows what to restore.
type Store struct {
	Path    string           `json:"-"`
	BootID  string           `json:"bootID"`
	Entries map[string]Entry `json:"entries"`
}

// LoadStore reads the store, or returns an empty one if the file does not exist.
func LoadStore(path string) (*Store, error) {
	s := &Store{Path: path, Entries: map[string]Entry{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Entries == nil {
		s.Entries = map[string]Entry{}
	}
	return s, nil
}

// Save writes the store atomically (temp file + fsync + rename).
func (s *Store) Save() error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

// SortedEntries returns the entries in a stable order.
func (s *Store) SortedEntries() []Entry {
	keys := make([]string, 0, len(s.Entries))
	for k := range s.Entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]Entry, 0, len(keys))
	for _, k := range keys {
		out = append(out, s.Entries[k])
	}
	return out
}

// Event is something worth a Kubernetes Event and a log line (SPEC §13 audit).
type Event struct {
	Warning bool
	Reason  string
	Message string
}

// Rejection is a desired value that was not applied, and why.
type Rejection struct {
	Key, Target, Reason string
}

// Result is what one Reconcile did.
type Result struct {
	Writes   int
	Rejected []Rejection
	Events   []Event
}

// Applier writes sysctls with snapshot → write → verify → revert (SPEC §12). It knows nothing about
// Kubernetes: the caller turns specs and pods into Desired values and targets.
type Applier struct {
	Proc   string
	Store  *Store
	Owners Owners
	Mem    uint64 // MemTotal in bytes, for memory-based bounds
	Now    func() time.Time

	// ReadFn and WriteFn access a sysctl on a target; tests replace them.
	ReadFn  func(t Target, key string) (string, error)
	WriteFn func(t Target, key, value string) error

	mu        sync.Mutex
	conflicts map[ConflictKey]uint64
	ownerSeen map[string]bool
}

// ConflictKey labels hs_skt_conflicts_total (SPEC §11, §14).
type ConflictKey struct{ Backend, Key, Owner string }

// OwnerForeign is the owner label of a value changed outside SKT by an unknown writer.
const OwnerForeign = "unknown"

func (a *Applier) conflict(k ConflictKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conflicts == nil {
		a.conflicts = map[ConflictKey]uint64{}
	}
	a.conflicts[k]++
}

// Conflicts returns how many conflicts were seen per backend, key and owner since the agent started:
// a foreign write each time SKT stops managing a value, an owner (kubelet, CNI) once per key and target.
func (a *Applier) Conflicts() map[ConflictKey]uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.conflicts)
}

func (a *Applier) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Applier) read(t Target, key string) (string, error) {
	if a.ReadFn != nil {
		v, err := a.ReadFn(t, key)
		return NormalizeValue(v), err
	}
	var v string
	var err error
	if t.Host {
		v, err = readString(sysctlPath(a.Proc, key))
	} else {
		v, err = ReadSysctlIn(a.Proc, t.PID, key)
	}
	return NormalizeValue(v), err
}

func (a *Applier) write(t Target, key, value string) error {
	if a.WriteFn != nil {
		return a.WriteFn(t, key, value)
	}
	if t.Host {
		return os.WriteFile(sysctlPath(a.Proc, key), []byte(value), 0o644)
	}
	return WriteSysctlIn(a.Proc, t.PID, key, value)
}

// NormalizeValue collapses whitespace: /proc/sys shows "4096\t16384\t4194304" for "4096 16384 4194304".
func NormalizeValue(v string) string { return strings.Join(strings.Fields(v), " ") }

// ownerConflict counts a key another owner holds, once per key, target and owner.
func (a *Applier) ownerConflict(d Desired) {
	owner := a.Owners.Owner(d.Key)
	if owner == "" && IsKubeletKey(d.Key) {
		owner = "kubelet"
	}
	if owner == "" {
		return
	}
	id := d.Key + "|" + d.Target.ID() + "|" + owner
	a.mu.Lock()
	seen := a.ownerSeen[id]
	if a.ownerSeen == nil {
		a.ownerSeen = map[string]bool{}
	}
	a.ownerSeen[id] = true
	a.mu.Unlock()
	if !seen {
		a.conflict(ConflictKey{Backend: d.Backend, Key: d.Key, Owner: owner})
	}
}

// Validate checks a desired value before anything is written: tier C, catalogue, scope, bounds, owners.
func (a *Applier) Validate(d Desired) error {
	if d.Backend != BackendSysctl {
		return fmt.Errorf("backend %q is not supported yet (M2: sysctl)", d.Backend)
	}
	if IsTierC(d.Key) {
		owner := "SPEC §7"
		if IsKubeletKey(d.Key) {
			owner = "kubelet --protect-kernel-defaults"
		}
		return fmt.Errorf("tier C key, never managed (%s)", owner)
	}
	p, ok := ParamFor(d.Key)
	if !ok || p.Backend != BackendSysctl {
		return fmt.Errorf("not in the tier A catalogue")
	}
	if !d.Target.Host && p.Scope != ScopeNetns {
		return fmt.Errorf("node-global key: scope pod is not possible")
	}
	if owner := a.Owners.Owner(d.Key); owner != "" {
		return fmt.Errorf("owned by %s", owner)
	}
	if p.Check != nil {
		if err := p.Check(NormalizeValue(d.Value), a.Mem); err != nil {
			return fmt.Errorf("value %q: %w", d.Value, err)
		}
	}
	return nil
}

// Reconcile brings the targets to the desired values and restores everything no longer desired.
// live lists the targets that exist now (pods that are gone are dropped from the store); bootID
// changes after a reboot, when runtime values were reset and must be re-applied.
func (a *Applier) Reconcile(desired []Desired, live map[string]Target, bootID string) Result {
	var res Result
	now := a.now()
	rebooted := a.Store.BootID != "" && bootID != "" && a.Store.BootID != bootID
	if rebooted {
		res.Events = append(res.Events, Event{Reason: "Rebooted", Message: "node rebooted: re-applying held values"})
	}
	a.Store.BootID = bootID

	want := map[string]bool{}
	for _, d := range desired {
		id := entryID(d.Backend, d.Key, d.Target.ID())
		want[id] = true
		if err := a.Validate(d); err != nil {
			res.Rejected = append(res.Rejected, Rejection{Key: d.Key, Target: d.Target.Name, Reason: err.Error()})
			a.ownerConflict(d)
			want[id] = false // a rejected value is restored if it was held before
			continue
		}
		a.hold(&res, id, d, now, rebooted)
	}
	for id, e := range a.Store.Entries {
		if want[id] {
			continue
		}
		a.release(&res, id, e, live)
	}
	if err := a.Store.Save(); err != nil {
		res.Events = append(res.Events, Event{Warning: true, Reason: "SnapshotFailed", Message: err.Error()})
	}
	return res
}

func (a *Applier) hold(res *Result, id string, d Desired, now time.Time, rebooted bool) {
	value := NormalizeValue(d.Value)
	cur, err := a.read(d.Target, d.Key)
	if err != nil {
		res.Rejected = append(res.Rejected, Rejection{Key: d.Key, Target: d.Target.Name, Reason: "read: " + err.Error()})
		return
	}
	e, held := a.Store.Entries[id]
	switch {
	case !held:
		e = Entry{Backend: d.Backend, Key: d.Key, Target: d.Target.Name, TargetID: d.Target.ID(), Original: cur,
			Taken: now}
	case e.Conflict != "":
		if e.Applied == value { // same request as before: stay out
			return
		}
		e.Conflict, e.ConflictDetail = "", "" // a new value asked for: take over again from the current one
		e.Original = cur
	case cur == e.Applied || cur == value:
	case rebooted && d.Target.Host:
		if cur != e.Original { // the node image changed the boot value: it becomes the original (SPEC §11)
			e.Original = cur
		}
	default:
		e.Conflict, e.ConflictDetail, e.ConflictSince = "foreign-write",
			fmt.Sprintf("value changed to %q outside SKT (held %q)", cur, e.Applied), now
		a.Store.Entries[id] = e
		a.conflict(ConflictKey{Backend: d.Backend, Key: d.Key, Owner: OwnerForeign})
		res.Events = append(res.Events, Event{Warning: true, Reason: "Conflict",
			Message: fmt.Sprintf("%s on %s: %s; SKT stops managing it and keeps that value", d.Key, d.Target.Name,
				e.ConflictDetail)})
		return
	}
	e.Experiment = d.Experiment
	if cur == value {
		if e.Applied != value {
			e.Applied, e.Since = value, now
		}
		a.Store.Entries[id] = e
		return
	}
	// snapshot first: the original is on disk before the value changes
	e.Applied, e.Since = value, now
	a.Store.Entries[id] = e
	if err := a.Store.Save(); err != nil {
		delete(a.Store.Entries, id)
		res.Rejected = append(res.Rejected, Rejection{Key: d.Key, Target: d.Target.Name, Reason: "snapshot: " + err.Error()})
		return
	}
	if err := a.writeVerified(d.Target, d.Key, value); err != nil {
		a.revertFailed(res, id, e, d.Target, err)
		return
	}
	res.Writes++
	res.Events = append(res.Events, Event{Reason: "Applied",
		Message: fmt.Sprintf("%s:%s on %s: %s → %s (experiment %q)", d.Backend, d.Key, d.Target.Name, cur, value,
			d.Experiment)})
}

func (a *Applier) writeVerified(t Target, key, value string) error {
	if err := a.write(t, key, value); err != nil {
		return err
	}
	got, err := a.read(t, key)
	if err != nil {
		return fmt.Errorf("read back: %w", err)
	}
	if got != value {
		return fmt.Errorf("read back %q after writing %q", got, value)
	}
	return nil
}

// revertFailed puts the original back after a failed write or a mismatching read-back.
func (a *Applier) revertFailed(res *Result, id string, e Entry, t Target, cause error) {
	msg := fmt.Sprintf("%s on %s: %v", e.Key, e.Target, cause)
	if err := a.write(t, e.Key, e.Original); err != nil {
		msg += fmt.Sprintf("; restoring %q failed: %v", e.Original, err)
	}
	delete(a.Store.Entries, id)
	res.Rejected = append(res.Rejected, Rejection{Key: e.Key, Target: e.Target, Reason: "write: " + cause.Error()})
	res.Events = append(res.Events, Event{Warning: true, Reason: "WriteFailed", Message: msg})
}

// release restores the original of a value that is no longer desired.
func (a *Applier) release(res *Result, id string, e Entry, live map[string]Target) {
	t := TargetNode
	if e.TargetID != targetNodeID {
		var ok bool
		if t, ok = live[e.TargetID]; !ok {
			delete(a.Store.Entries, id) // the pod and its namespace are gone
			return
		}
	}
	if e.Conflict != "" {
		delete(a.Store.Entries, id)
		return
	}
	cur, err := a.read(t, e.Key)
	if err != nil {
		res.Events = append(res.Events, Event{Warning: true, Reason: "RestoreFailed",
			Message: fmt.Sprintf("%s on %s: read: %v", e.Key, e.Target, err)})
		return // keep the entry, try again next time
	}
	if cur != e.Applied && cur != e.Original {
		delete(a.Store.Entries, id)
		res.Events = append(res.Events, Event{Warning: true, Reason: "NotRestored",
			Message: fmt.Sprintf("%s on %s: changed to %q outside SKT; left as it is", e.Key, e.Target, cur)})
		return
	}
	if cur != e.Original {
		if err := a.writeVerified(t, e.Key, e.Original); err != nil {
			res.Events = append(res.Events, Event{Warning: true, Reason: "RestoreFailed",
				Message: fmt.Sprintf("%s on %s: %v", e.Key, e.Target, err)})
			return
		}
		res.Writes++
		res.Events = append(res.Events, Event{Reason: "Restored",
			Message: fmt.Sprintf("%s:%s on %s: %s → %s (original)", e.Backend, e.Key, e.Target, cur, e.Original)})
	}
	delete(a.Store.Entries, id)
}
