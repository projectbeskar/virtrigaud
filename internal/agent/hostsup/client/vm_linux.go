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

package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Layout readback entries of a scope answer.
const (
	layoutAnchor        = "layout.anchor"
	layoutComplete      = "layout.complete"
	layoutMountOrder    = "layout.mount_order"
	mountOrderCovered   = "covered"
	mountOrderUncovered = "uncovered"
	// mountOrderMaxBytes is the scope role's cap on a readback value: a
	// list that long may have been cut.
	mountOrderMaxBytes = 256
)

// PropertyReadback is one scope property as the scope role read it back.
type PropertyReadback struct {
	// Name and Value are the property's.
	Name, Value string
}

// ScopeInfo is the scope role's description of the VM scope.
type ScopeInfo struct {
	// BootID and CgroupID identify the scope (the cgroup id is the scope
	// directory's inode, unique within a boot).
	BootID   [16]byte
	CgroupID uint64
	// Properties are the properties read back.
	Properties []PropertyReadback
	// Dropped are the optional properties systemd did not accept.
	Dropped []string
	// Anchored and LayoutComplete describe the scope's layout.
	Anchored, LayoutComplete bool
	// MountOrder is "covered" when the scope is ordered after every
	// configured mount, else "uncovered" and the mount units it lacks (a
	// pool added after the scope was created).
	MountOrder string
}

// MountOrderCovered reports whether the scope is ordered after every
// configured mount.
func (s ScopeInfo) MountOrderCovered() bool { return s.MountOrder == mountOrderCovered }

// MountOrderCovers reports whether the scope is ordered after the mount unit
// of the mount point mountPath: the order is covered, or it is uncovered and
// that unit is not among the ones it lacks. Anything it cannot decide (an
// empty or unknown value, a list that may have been cut at the readback cap,
// a path with no mount unit name) is false.
func (s ScopeInfo) MountOrderCovers(mountPath string) bool {
	if s.MountOrder == mountOrderCovered {
		return true
	}
	fields := strings.Fields(s.MountOrder)
	unit := layout.MountUnit(mountPath)
	if guard.Off(guard.ScopeMountOrderParse) {
		return len(fields) > 0 && fields[0] == mountOrderUncovered
	}
	if len(fields) < 2 || fields[0] != mountOrderUncovered || len(s.MountOrder) >= mountOrderMaxBytes || unit == "" {
		return false
	}
	return !slices.Contains(fields[1:], unit)
}

// LeafLimits are a leaf's limits (zero: the configured maximum).
type LeafLimits struct {
	// MemoryMax is memory.max in bytes.
	MemoryMax uint64
	// PidsMax is pids.max.
	PidsMax uint32
}

// LeafInfo describes a leaf.
type LeafInfo struct {
	// CgroupID is the leaf's cgroup id (0 for an absent leaf).
	CgroupID uint64
	// Populated is set while a process lives in the leaf.
	Populated bool
	// VMUID is the uid bound to a VM leaf (CreateLeaf of layout.KindVM): the
	// uid its VMM runs as and its disk and seed files' access entry names.
	VMUID uint32
}

// ScanEntry is one process the VMM scan reported.
type ScanEntry struct {
	// PID, StartTime, UID, Cgroup and Comm identify it.
	PID       int32
	StartTime uint64
	UID       uint32
	Cgroup    string
	Comm      string
}

// ScanResult is the VMM scan's answer.
type ScanResult struct {
	// Entries are the processes reported.
	Entries []ScanEntry
	// Overflow: more processes matched than reported.
	Overflow bool
	// Unknown: the scan could not complete; nothing can be concluded.
	Unknown bool
	// VMMs are the processes inside VM leaves (cgroup
	// /vrtg.slice/vrtg-vms.scope/vms/<vm>) and the starts in flight (PID
	// 0), for adopting a VMM.
	VMMs []ScanEntry
	// VMMsOverflow: VMMs is incomplete; a VM missing from it is unknown.
	VMMsOverflow bool
}

// Scope is the scope role.
type Scope interface {
	// EnsureScope makes sure the VM scope exists with its whole layout.
	EnsureScope(ctx context.Context) (ScopeInfo, error)
	// ScopeStatus reads the VM scope back without changing anything.
	ScopeStatus(ctx context.Context) (ScopeInfo, error)
}

// VMM is the vmm role's leaf and scan verbs. gen is the scope generation
// (cgroup id) the caller expects; the helper refuses any other.
type VMM interface {
	// CreateLeaf creates (or re-limits) a leaf.
	CreateLeaf(ctx context.Context, gen uint64, k layout.Kind, name string, l LeafLimits) (LeafInfo, error)
	// KillLeaf kills a leaf's processes and waits until it is empty; an
	// absent leaf is already dead.
	KillLeaf(ctx context.Context, gen uint64, k layout.Kind, name string) error
	// KillHelpers kills the helper leaf of one operation (nil: every helper
	// leaf) and waits until it is empty.
	KillHelpers(ctx context.Context, gen uint64, op []byte) error
	// RemoveLeaf removes an empty leaf; an absent leaf is already removed.
	RemoveLeaf(ctx context.Context, gen uint64, k layout.Kind, name string) error
	// ScanVMM runs the host-wide VMM scan.
	ScanVMM(ctx context.Context) (ScanResult, error)
	// ScanVMMFor runs the VMM scan about the VM leaf vm alone.
	ScanVMMFor(ctx context.Context, vm string) (ScanResult, error)
}

var (
	_ Scope = (*Client)(nil)
	_ VMM   = (*Client)(nil)
)

// IsStatus reports whether err is a helper refusal with status s (and,
// when reason is not empty, that reason).
func IsStatus(err error, s pb.Status, reason string) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == s && (reason == "" || se.Reason == reason)
}

// scopeInfo checks and converts a scope answer.
func scopeInfo(resp *pb.Response) (ScopeInfo, error) {
	si := resp.GetScope()
	if si == nil || len(si.GetBootId()) != 16 || si.GetCgroupId() == 0 {
		return ScopeInfo{}, fmt.Errorf("scope answer without a scope identity: %w", ErrProtocol)
	}
	out := ScopeInfo{CgroupID: si.GetCgroupId(), Dropped: append([]string(nil), si.GetDropped()...)}
	copy(out.BootID[:], si.GetBootId())
	for _, p := range si.GetProperties() {
		out.Properties = append(out.Properties, PropertyReadback{Name: p.GetName(), Value: p.GetValue()})
		switch p.GetName() {
		case layoutAnchor:
			out.Anchored = p.GetValue() == "present"
		case layoutComplete:
			out.LayoutComplete = p.GetValue() == "true"
		case layoutMountOrder:
			out.MountOrder = p.GetValue()
		}
	}
	return out, nil
}

// EnsureScope implements Scope.
func (c *Client) EnsureScope(ctx context.Context) (ScopeInfo, error) {
	resp, err := c.call(ctx, role.Scope, &pb.Request{Verb: &pb.Request_EnsureScope{EnsureScope: &pb.EnsureScope{}}})
	if err != nil {
		return ScopeInfo{}, err
	}
	return scopeInfo(resp)
}

// ScopeStatus implements Scope.
func (c *Client) ScopeStatus(ctx context.Context) (ScopeInfo, error) {
	resp, err := c.call(ctx, role.Scope, &pb.Request{Verb: &pb.Request_ScopeStatus{ScopeStatus: &pb.ScopeStatus{}}})
	if err != nil {
		return ScopeInfo{}, err
	}
	return scopeInfo(resp)
}

// leafKind maps a layout kind to the protocol's.
func leafKind(k layout.Kind) (pb.LeafKind, error) {
	switch k {
	case layout.KindHelper:
		return pb.LeafKind_LEAF_KIND_HELPER, nil
	case layout.KindVM:
		return pb.LeafKind_LEAF_KIND_VM, nil
	}
	return 0, fmt.Errorf("leaf kind %d: %w", k, layout.ErrName)
}

// leafInfo converts a leaf answer.
func leafInfo(resp *pb.Response) (LeafInfo, error) {
	l := resp.GetLeaf()
	if l == nil {
		return LeafInfo{}, fmt.Errorf("leaf answer without a leaf: %w", ErrProtocol)
	}
	return LeafInfo{CgroupID: l.GetCgroupId(), Populated: l.GetPopulated(), VMUID: l.GetVmUid()}, nil
}

// CreateLeaf implements VMM.
func (c *Client) CreateLeaf(ctx context.Context, gen uint64, k layout.Kind, name string, l LeafLimits) (LeafInfo, error) {
	pk, err := leafKind(k)
	if err != nil {
		return LeafInfo{}, err
	}
	resp, err := c.call(ctx, role.VMM, &pb.Request{ScopeGeneration: gen, Verb: &pb.Request_CreateLeaf{CreateLeaf: &pb.CreateLeaf{
		Kind: pk, Name: name, Limits: &pb.LeafLimits{MemoryMax: l.MemoryMax, PidsMax: l.PidsMax},
	}}})
	if err != nil {
		return LeafInfo{}, err
	}
	return leafInfo(resp)
}

// CreateVMLeaf creates (or re-limits) the VM leaf name and binds vmUID to
// it (CREATE_LEAF kind VM with vm_uid): the helper binds the uid durably, or
// checks that the leaf's binding is the same, before it answers. The answer
// must name vmUID as the leaf's binding.
func (c *Client) CreateVMLeaf(ctx context.Context, gen uint64, name string, l LeafLimits, vmUID uint32) (LeafInfo, error) {
	if !layout.ValidName(layout.KindVM, name) {
		return LeafInfo{}, fmt.Errorf("%w: %q is not a VM leaf name", layout.ErrName, name)
	}
	if vmUID == 0 {
		return LeafInfo{}, errors.New("a VM leaf is created with the VM's uid")
	}
	resp, err := c.call(ctx, role.VMM, &pb.Request{ScopeGeneration: gen, Verb: &pb.Request_CreateLeaf{CreateLeaf: &pb.CreateLeaf{
		Kind: pb.LeafKind_LEAF_KIND_VM, Name: name, Limits: &pb.LeafLimits{MemoryMax: l.MemoryMax, PidsMax: l.PidsMax}, VmUid: vmUID,
	}}})
	if err != nil {
		return LeafInfo{}, err
	}
	li, err := leafInfo(resp)
	if err != nil {
		return LeafInfo{}, err
	}
	if li.VMUID != vmUID {
		return LeafInfo{}, fmt.Errorf("leaf answer binds uid %d, not the VM's %d: %w", li.VMUID, vmUID, ErrProtocol)
	}
	return li, nil
}

// killWaitMargin is kept between the helper's kill wait and the caller's
// deadline, so that the answer arrives in time.
const killWaitMargin = time.Second

// killWait is the kill wait to ask: what the caller's deadline leaves, at
// most role.MaxKillDeadline (0: the helper's default).
func killWait(ctx context.Context) uint32 {
	dl, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	d := min(time.Until(dl)-killWaitMargin, role.MaxKillDeadline)
	if d < time.Millisecond {
		d = time.Millisecond
	}
	return uint32(d / time.Millisecond) // #nosec G115 -- at most 60000
}

// KillLeaf implements VMM.
func (c *Client) KillLeaf(ctx context.Context, gen uint64, k layout.Kind, name string) error {
	pk, err := leafKind(k)
	if err != nil {
		return err
	}
	_, err = c.call(ctx, role.VMM, &pb.Request{ScopeGeneration: gen, Verb: &pb.Request_KillLeaf{KillLeaf: &pb.KillLeaf{
		Kind: pk, Name: name, DeadlineMs: killWait(ctx),
	}}})
	return err
}

// KillHelpers implements VMM.
func (c *Client) KillHelpers(ctx context.Context, gen uint64, op []byte) error {
	if op != nil && len(op) != 16 {
		return fmt.Errorf("an operation id is 16 bytes, not %d", len(op))
	}
	_, err := c.call(ctx, role.VMM, &pb.Request{ScopeGeneration: gen, OpId: op, Verb: &pb.Request_KillHelpers{KillHelpers: &pb.KillHelpers{
		OpId: op, DeadlineMs: killWait(ctx),
	}}})
	return err
}

// RemoveLeaf implements VMM.
func (c *Client) RemoveLeaf(ctx context.Context, gen uint64, k layout.Kind, name string) error {
	pk, err := leafKind(k)
	if err != nil {
		return err
	}
	_, err = c.call(ctx, role.VMM, &pb.Request{ScopeGeneration: gen, Verb: &pb.Request_RemoveLeaf{RemoveLeaf: &pb.RemoveLeaf{Kind: pk, Name: name}}})
	return err
}

// ScanVMM implements VMM.
func (c *Client) ScanVMM(ctx context.Context) (ScanResult, error) {
	return c.scanVMM(ctx, "")
}

// ScanVMMFor implements VMM: the answer holds only the processes in vm's
// leaf and its start in flight (no escape entries), and no other VM can make
// it overflow.
func (c *Client) ScanVMMFor(ctx context.Context, vm string) (ScanResult, error) {
	if !layout.ValidName(layout.KindVM, vm) {
		return ScanResult{}, fmt.Errorf("%q is not a VM leaf name: %w", vm, ErrProtocol)
	}
	return c.scanVMM(ctx, vm)
}

// scanVMM runs SCAN_VMM, about vm alone when it is set.
func (c *Client) scanVMM(ctx context.Context, vm string) (ScanResult, error) {
	resp, err := c.call(ctx, role.VMM, &pb.Request{Verb: &pb.Request_ScanVmm{ScanVmm: &pb.ScanVMM{Vm: vm}}})
	if err != nil {
		return ScanResult{}, err
	}
	s := resp.GetScan()
	if s == nil {
		return ScanResult{}, fmt.Errorf("scan answer without a result: %w", ErrProtocol)
	}
	out := ScanResult{Overflow: s.GetOverflow(), Unknown: s.GetUnknown(), VMMsOverflow: s.GetVmmsOverflow()}
	for _, e := range s.GetEntries() {
		out.Entries = append(out.Entries, ScanEntry{PID: e.GetPid(), StartTime: e.GetStartTime(), UID: e.GetUid(), Cgroup: e.GetCgroup(), Comm: e.GetComm()})
	}
	for _, e := range s.GetVmms() {
		out.VMMs = append(out.VMMs, ScanEntry{PID: e.GetPid(), StartTime: e.GetStartTime(), UID: e.GetUid(), Cgroup: e.GetCgroup(), Comm: e.GetComm()})
	}
	return out, nil
}
