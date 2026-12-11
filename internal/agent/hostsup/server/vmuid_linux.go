//go:build virtrigaud_dev && linux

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

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// VM uids. The agent claims a VM's uid (its per-host uid claim, named in
// CREATE_LEAF or SPAWN kind VM); the helper binds it to the VM leaf: only a
// uid of the configured VM range, bound to no other VM leaf and run by no
// process of another VM leaf, and a leaf already bound only to the same
// uid. Its VMM runs as that uid and the agent makes the VM's disk and seed
// files reachable to it alone. A binding is written durably to the vmm
// role's state directory before the verb answers, and it lasts until
// REMOVE_LEAF finds the leaf gone, so neither a helper restart nor a reboot
// lets an agent (a confused or compromised one included) run a second VM as
// a uid that still owns another VM's files. The record is refused whole
// when it is malformed (an unknown field, a name outside the VM leaf
// grammar, a uid outside the range, a uid bound twice): every VM verb then
// fails until an operator repairs it, rather than risk a uid bound to two
// VMs.

// DefaultStateDir is the vmm role's state directory (its unit's
// StateDirectory=, root-owned, mode 0700).
const DefaultStateDir = "/var/lib/virtrigaud-helper-vmm"

// vmUIDFile is the VM uid record's name in the state directory.
const vmUIDFile = "vm-uids.json"

// vmUIDRecordVersion is the record's format.
const vmUIDRecordVersion = 1

// maxVMUIDRecord bounds the record read.
const maxVMUIDRecord = 4 << 20

// vmUIDRecord is the record as written.
type vmUIDRecord struct {
	// Version is vmUIDRecordVersion.
	Version int `json:"version"`
	// Bindings maps each VM leaf name to its uid.
	Bindings map[string]uint32 `json:"bindings"`
	// Released orders the released uids by their release (decimal uid to
	// a sequence number).
	Released map[string]uint64 `json:"released"`
	// Clock is the last release's sequence number.
	Clock uint64 `json:"clock"`
}

// The refusals of a claim.
var (
	// errVMBindingsFull: the VM bindings are at the configured leaf cap.
	errVMBindingsFull = errors.New("the VM bindings are at the configured VM leaf cap")
	// errVMUIDRange: the claimed uid is outside the VM uid range.
	errVMUIDRange = errors.New("the claimed uid is outside the VM uid range")
	// errVMUIDOther: the leaf is bound to another uid.
	errVMUIDOther = errors.New("the VM leaf is bound to another uid")
	// errVMUIDTaken: the uid is bound to, or run in, another VM leaf.
	errVMUIDTaken = errors.New("the uid is bound to or runs in another VM leaf")
)

// vmUIDTable binds VM leaf names to VM uids, durably.
type vmUIDTable struct {
	mu   sync.Mutex
	path string
	r    config.Range
	max  int
	// write replaces the record durably (default writeDurable).
	write func(path string, b []byte) error

	loaded   bool
	loadErr  error
	bindings map[string]uint32
	released map[uint32]uint64
	clock    uint64
}

// newVMUIDTable returns the table of the record in dir; it is read at its
// first use.
func newVMUIDTable(dir string, r config.Range, max int) *vmUIDTable {
	return &vmUIDTable{path: filepath.Join(dir, vmUIDFile), r: r, max: max, write: writeDurable}
}

// loadLocked reads the record once; an absent record is an empty one.
func (t *vmUIDTable) loadLocked() error {
	if t.loaded {
		return t.loadErr
	}
	t.loaded = true
	t.bindings, t.released = map[string]uint32{}, map[uint32]uint64{}
	b, err := readNoFollow(t.path, maxVMUIDRecord)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = t.parse(b)
	}
	if err != nil {
		t.loadErr = fmt.Errorf("the VM uid record %s: %w", t.path, err)
		t.bindings, t.released = map[string]uint32{}, map[uint32]uint64{}
	}
	return t.loadErr
}

// parse decodes and checks a record.
func (t *vmUIDTable) parse(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var rec vmUIDRecord
	if err := dec.Decode(&rec); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	if rec.Version != vmUIDRecordVersion {
		return fmt.Errorf("version %d", rec.Version)
	}
	strict := !guard.Off(guard.VMMVMUIDRecordStrict)
	owner := map[uint32]string{}
	for name, uid := range rec.Bindings {
		if strict && !layout.ValidName(layout.KindVM, name) {
			return fmt.Errorf("%q is not a VM leaf name", name)
		}
		if strict && !inRange(uid, t.r) {
			return fmt.Errorf("VM %s is bound to uid %d, outside the VM uid range", name, uid)
		}
		if other, dup := owner[uid]; dup && strict {
			return fmt.Errorf("uid %d is bound to both %s and %s", uid, other, name)
		}
		owner[uid] = name
		t.bindings[name] = uid
	}
	for s, seq := range rec.Released {
		uid, err := strconv.ParseUint(s, 10, 32)
		if err != nil || strconv.FormatUint(uid, 10) != s {
			return fmt.Errorf("released uid %q", s)
		}
		if !inRange(uint32(uid), t.r) || seq > rec.Clock {
			return fmt.Errorf("released uid %d (sequence %d of %d)", uid, seq, rec.Clock)
		}
		t.released[uint32(uid)] = seq
	}
	t.clock = rec.Clock
	return nil
}

// encodeLocked renders the record.
func (t *vmUIDTable) encodeLocked() ([]byte, error) {
	rec := vmUIDRecord{Version: vmUIDRecordVersion, Bindings: t.bindings, Released: map[string]uint64{}, Clock: t.clock}
	for uid, seq := range t.released {
		rec.Released[strconv.FormatUint(uint64(uid), 10)] = seq
	}
	b, err := json.Marshal(&rec)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// lookup returns name's uid.
func (t *vmUIDTable) lookup(name string) (uint32, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.loadLocked(); err != nil {
		return 0, false, err
	}
	uid, ok := t.bindings[name]
	return uid, ok, nil
}

// claim binds uid to name, or checks name's binding is uid: uid must be
// in the VM range, bound to no other VM leaf and not run by a process of
// another VM leaf (inUse). A new binding is written durably before claim
// returns; a failed write binds nothing.
func (t *vmUIDTable) claim(name string, uid uint32, inUse map[uint32]bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.loadLocked(); err != nil {
		return err
	}
	if !inRange(uid, t.r) && !guard.Off(guard.VMMVMUIDMatch) {
		return fmt.Errorf("%w: %d", errVMUIDRange, uid)
	}
	if cur, ok := t.bindings[name]; ok {
		if cur != uid && !guard.Off(guard.VMMVMUIDMatch) {
			return fmt.Errorf("%w: %d, not %d", errVMUIDOther, cur, uid)
		}
		return nil
	}
	if !guard.Off(guard.VMMVMUIDUnique) {
		for other, u := range t.bindings {
			if u == uid {
				return fmt.Errorf("%w: bound to %s", errVMUIDTaken, other)
			}
		}
		if inUse[uid] {
			return fmt.Errorf("%w: a process of another VM leaf runs as %d", errVMUIDTaken, uid)
		}
	}
	if len(t.bindings) >= t.max {
		return errVMBindingsFull
	}
	t.bindings[name] = uid
	b, err := t.encodeLocked()
	if err == nil {
		err = t.write(t.path, b)
	}
	if err != nil && !guard.Off(guard.VMMVMUIDPersistFirst) {
		delete(t.bindings, name)
		return fmt.Errorf("write the VM uid record: %w", err)
	}
	return nil
}

// release unbinds name (a VM leaf that is gone), durably; an unbound name is
// already released. On a failed write the binding stays.
func (t *vmUIDTable) release(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.loadLocked(); err != nil {
		return err
	}
	uid, ok := t.bindings[name]
	if !ok {
		return nil
	}
	delete(t.bindings, name)
	t.clock++
	prevSeq, hadSeq := t.released[uid]
	t.released[uid] = t.clock
	b, err := t.encodeLocked()
	if err == nil {
		err = t.write(t.path, b)
	}
	if err != nil {
		t.bindings[name] = uid
		t.clock--
		if hadSeq {
			t.released[uid] = prevSeq
		} else {
			delete(t.released, uid)
		}
		return fmt.Errorf("write the VM uid record: %w", err)
	}
	return nil
}

// readNoFollow reads a small regular file without following a final
// symbolic link.
func readNoFollow(path string, max int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	return b, nil
}

// writeDurable replaces path with b: a new file beside it (mode 0600,
// created exclusively), synced, renamed over it, and the directory synced.
func writeDurable(path string, b []byte) error {
	dir := filepath.Dir(path)
	tmp := path + ".new"
	_ = unix.Unlink(tmp)
	fd, err := unix.Open(tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	f := os.NewFile(uintptr(fd), tmp)
	_, werr := f.Write(b)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = unix.Unlink(tmp)
		return fmt.Errorf("write %s: %w", tmp, werr)
	}
	if err := unix.Rename(tmp, path); err != nil {
		_ = unix.Unlink(tmp)
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = unix.Close(dfd) }()
	if err := unix.Fsync(dfd); err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}
