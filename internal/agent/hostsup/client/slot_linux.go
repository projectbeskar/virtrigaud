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
	"os"
	"strconv"
	"strings"
	"time"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
)

// Slot is a workload slot reserved for one operation.
type Slot struct {
	// UID is the slot uid the operation's workload runs as.
	UID uint32
	// ReservationID names the reservation in the SPAWN.
	ReservationID []byte
	// Expires is when the reservation lapses without a SPAWN.
	Expires time.Time
}

// SpawnParam is one typed parameter of a profile: a decimal, or an enum
// value by index.
type SpawnParam struct {
	// Slot is the parameter's index in the profile.
	Slot uint32
	// Number is a decimal parameter's value.
	Number uint64
	// Enum, with IsEnum, is an enum parameter's value index.
	Enum   uint32
	IsEnum bool
}

// SpawnRequest is one workload start: a helper workload in the helper
// leaf of Op, or, with VM set, the VMM of a VM in its VM leaf.
type SpawnRequest struct {
	// Op is the operation (16 bytes); its helper leaf runs the workload.
	// Optional with VM (it then only names the request in the helper's
	// audit).
	Op []byte
	// VM, when set, starts the VMM of the VM leaf of that name
	// (pb.LeafKind_LEAF_KIND_VM): no ReservationID and no Limits. Files are
	// the API listener and the binding directory; Stdout is the serial
	// pipe the agent drains (see the hostsup package documentation).
	VM string
	// VMUID is the uid the agent claims for the VM (VM only): the helper
	// binds it to the leaf, or checks the leaf's binding is the same.
	VMUID uint32
	// Gen is the scope generation the caller expects.
	Gen uint64
	// ReservationID is the operation's slot reservation.
	ReservationID []byte
	// Profile and ProfileVersion name the launcher profile.
	Profile        pb.Profile
	ProfileVersion uint32
	// Params are the profile's typed parameters.
	Params []SpawnParam
	// Limits are the leaf's limits (zero: the configured maxima).
	Limits LeafLimits
	// Stdout and Stderr are write-only pipe ends for the workload's output.
	Stdout, Stderr int
	// Files are the profile's descriptors, in order (fd 3, 4, ...).
	Files []int
}

// Started is a started workload.
type Started struct {
	// PID and StartTime identify the process.
	PID       int32
	StartTime uint64
	// SlotUID is the uid a helper workload runs as (0 for a VMM).
	SlotUID uint32
	// VMUID is the uid a VMM runs as (0 for a helper workload).
	VMUID uint32
	// FilterSHA256 and FilterID name the seccomp filter the launcher
	// reported (the filter it was compiled to load).
	FilterSHA256 []byte
	FilterID     string
	// LandlockABI is the Landlock ABI the launcher enforced (0: none).
	LandlockABI uint32
	// PostExecSampled: the helper sampled the running workload; false when
	// it had already exited.
	PostExecSampled bool
	// PidFD is the workload's pidfd; the caller owns and closes it.
	PidFD int
}

// WaitResult is a workload's state.
type WaitResult struct {
	// Exited is set once the workload exited.
	Exited bool
	// ExitCode, or Signal for a killed workload.
	ExitCode, Signal int32
}

// Workloads is the vmm role's slot, spawn and wait verbs.
type Workloads interface {
	// ReserveSlot reserves (or returns the existing) slot of an operation.
	ReserveSlot(ctx context.Context, op []byte) (Slot, error)
	// Spawn starts a workload; the answer's pidfd is the caller's.
	Spawn(ctx context.Context, r SpawnRequest) (Started, error)
	// Wait waits up to timeout for an operation's workload; its exit status
	// is kept until the slot is released, so a lost answer can be asked
	// again.
	Wait(ctx context.Context, op []byte, timeout time.Duration) (WaitResult, error)
}

var _ Workloads = (*Client)(nil)

// checkOp refuses an operation id that is not 16 bytes.
func checkOp(op []byte) error {
	if _, err := layout.HelperLeafName(op); err != nil {
		return err
	}
	return nil
}

// ReserveSlot implements Workloads.
func (c *Client) ReserveSlot(ctx context.Context, op []byte) (Slot, error) {
	if err := checkOp(op); err != nil {
		return Slot{}, err
	}
	resp, err := c.call(ctx, role.VMM, &pb.Request{OpId: op, Verb: &pb.Request_ReserveSlot{ReserveSlot: &pb.ReserveSlot{}}})
	if err != nil {
		return Slot{}, err
	}
	s := resp.GetSlot()
	if s == nil || len(s.GetReservationId()) != wire.IDLen {
		return Slot{}, fmt.Errorf("slot answer without a reservation: %w", ErrProtocol)
	}
	return Slot{UID: s.GetSlotUid(), ReservationID: s.GetReservationId(), Expires: time.Unix(s.GetExpiresUnix(), 0)}, nil
}

// Spawn implements Workloads.
func (c *Client) Spawn(ctx context.Context, r SpawnRequest) (Started, error) {
	fds := append([]int{r.Stdout, r.Stderr}, r.Files...)
	sp := &pb.Spawn{
		Profile: r.Profile, ProfileVersion: r.ProfileVersion,
		FdCount: uint32(len(fds)), // #nosec G115 -- a handful of descriptors
	}
	if r.VM != "" {
		if !layout.ValidName(layout.KindVM, r.VM) {
			return Started{}, fmt.Errorf("%w: %q is not a VM leaf name", layout.ErrName, r.VM)
		}
		if r.Op != nil {
			if err := checkOp(r.Op); err != nil {
				return Started{}, err
			}
		}
		if len(r.ReservationID) != 0 || r.Limits != (LeafLimits{}) || r.VMUID == 0 {
			return Started{}, errors.New("a VMM spawn takes the VM's uid and no reservation or limits")
		}
		sp.Kind, sp.Leaf, sp.VmUid = pb.LeafKind_LEAF_KIND_VM, r.VM, r.VMUID
	} else {
		leaf, err := layout.HelperLeafName(r.Op)
		if err != nil {
			return Started{}, err
		}
		sp.Kind, sp.Leaf, sp.ReservationId = pb.LeafKind_LEAF_KIND_HELPER, leaf, r.ReservationID
		sp.Limits = &pb.SpawnLimits{MemoryMax: r.Limits.MemoryMax, PidsMax: r.Limits.PidsMax}
	}
	for _, p := range r.Params {
		v := &pb.SpawnParam{Slot: p.Slot, Value: &pb.SpawnParam_Number{Number: p.Number}}
		if p.IsEnum {
			v.Value = &pb.SpawnParam_EnumValue{EnumValue: p.Enum}
		}
		sp.Params = append(sp.Params, v)
	}
	resp, got, err := c.callFDs(ctx, role.VMM, &pb.Request{OpId: r.Op, ScopeGeneration: r.Gen, Verb: &pb.Request_Spawn{Spawn: sp}}, fds, 1)
	if err != nil {
		return Started{}, err
	}
	st := resp.GetStarted()
	if st == nil || len(got) != 1 {
		wire.CloseFDs(got)
		return Started{}, fmt.Errorf("started answer without its pidfd: %w", ErrProtocol)
	}
	// The descriptor must be a pidfd of the process the answer names (a VMM
	// that exited right after the answer may already be reaped too).
	if pid, err := pidfdPID(got[0]); err != nil || (pid != st.GetPid() && pid != pidReaped) {
		wire.CloseFDs(got)
		return Started{}, fmt.Errorf("started answer for pid %d with a descriptor of pid %d (%v): %w", st.GetPid(), pid, err, ErrProtocol)
	}
	if r.VM != "" && (st.GetVmUid() != r.VMUID || st.GetSlotUid() != 0) {
		wire.CloseFDs(got)
		return Started{}, fmt.Errorf("started answer for uid %d, not the VM's %d: %w", st.GetVmUid(), r.VMUID, ErrProtocol)
	}
	rd := st.GetReadiness()
	return Started{
		PID: st.GetPid(), StartTime: st.GetStartTime(), SlotUID: st.GetSlotUid(), VMUID: st.GetVmUid(), FilterSHA256: rd.GetFilterSha256(),
		FilterID: rd.GetFilterId(), LandlockABI: rd.GetLandlockAbi(), PostExecSampled: rd.GetPostExecSampled(), PidFD: got[0],
	}, nil
}

// fdinfoDir lists the open descriptors' details.
const fdinfoDir = "/proc/self/fdinfo/"

// pidReaped is the Pid the kernel reports for a pidfd whose process has
// already been reaped: the helper reaps a workload that exits quickly, possibly
// before the client reads the descriptor, so a reaped pidfd is still a pidfd of
// the answer's process.
const pidReaped = -1

// pidfdPID reads the pid a pidfd refers to (the Pid line of its fdinfo; a
// descriptor that is not a pidfd has none).
func pidfdPID(fd int) (int32, error) {
	b, err := os.ReadFile(fdinfoDir + strconv.Itoa(fd))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "Pid:"); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 32)
			if err != nil {
				return 0, fmt.Errorf("fdinfo Pid %q: %w", v, err)
			}
			return int32(n), nil
		}
	}
	return 0, errors.New("not a pidfd")
}

// Wait implements Workloads.
func (c *Client) Wait(ctx context.Context, op []byte, timeout time.Duration) (WaitResult, error) {
	if err := checkOp(op); err != nil {
		return WaitResult{}, err
	}
	timeout = min(max(timeout, 0), role.MaxWaitTimeout)
	resp, err := c.call(ctx, role.VMM, &pb.Request{OpId: op, Verb: &pb.Request_Wait{Wait: &pb.Wait{
		TimeoutMs: uint32(timeout / time.Millisecond), // #nosec G115 -- at most 30000
	}}})
	if err != nil {
		return WaitResult{}, err
	}
	w := resp.GetWait()
	if w == nil {
		return WaitResult{}, fmt.Errorf("wait answer without a result: %w", ErrProtocol)
	}
	return WaitResult{Exited: w.GetExited(), ExitCode: w.GetExitCode(), Signal: w.GetSignal()}, nil
}
