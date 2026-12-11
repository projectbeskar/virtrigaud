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
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// The scope and vmm verbs are served by a role only when its options
// configure their backend (Options.Scope, Options.VMM); a role without it
// answers them NOT_IMPLEMENTED, a closed refusal.

// verbMargin is kept between a verb's work and its connection deadline, so
// that the answer still leaves in time.
const verbMargin = time.Second

// initVM builds the scope and vmm backends of the server's role.
func (s *Server) initVM() {
	if s.o.Role == role.Scope && s.o.Scope != nil {
		s.scope = newScopeBackend(*s.o.Scope, s.o.Config, s.o.Log)
	}
	if s.o.Role == role.VMM && s.o.VMM != nil {
		o := *s.o.VMM
		o.seccompFilters = int(s.o.SeccompFilters)
		s.vmm = newVMMBackend(o, s.o.Config)
	}
	if s.o.Role == role.VMM && s.o.vmmBackend != nil {
		s.vmm = s.o.vmmBackend
	}
}

// dispatchVM answers the scope and vmm verbs; handled is false for any
// other verb, or when the role's backend is not configured.
func (s *Server) dispatchVM(x *exchange) (status pb.Status, reason string, resp *pb.Response, handled bool) {
	ctx, cancel := context.WithDeadline(context.Background(), x.accepted.Add(role.Deadline(x.verb)-verbMargin))
	defer cancel()
	req := x.req
	gen := req.GetScopeGeneration()
	var lo *leafOutcome
	switch x.verb {
	case role.VerbEnsureScope, role.VerbScopeStatus:
		if s.scope == nil {
			return 0, "", nil, false
		}
		var out outcome
		if x.verb == role.VerbEnsureScope {
			out = s.scope.ensure(ctx)
		} else {
			out = s.scope.status(ctx)
		}
		x.rec.Target = layout.ScopeUnit
		s.logRefusal(x, out.status, out.err)
		if out.status != pb.Status_OK {
			return out.status, out.reason, nil, true
		}
		return out.status, out.reason, &pb.Response{Result: &pb.Response_Scope{Scope: out.info}}, true
	case role.VerbScanVMM:
		if s.vmm == nil {
			return 0, "", nil, false
		}
		vm := x.req.GetScanVmm().GetVm()
		if vm != "" && !layout.ValidName(layout.KindVM, vm) {
			return pb.Status_BAD_REQUEST, role.ReasonInvalid, nil, true
		}
		return pb.Status_OK, role.ReasonNone, &pb.Response{Result: &pb.Response_Scan{Scan: s.vmm.scan(vm)}}, true
	case role.VerbReserveSlot, role.VerbWait, role.VerbSpawn:
		if s.vmm == nil {
			return 0, "", nil, false
		}
		status, reason, resp = s.dispatchSlot(ctx, x)
		return status, reason, resp, true
	case role.VerbCreateLeaf:
		if s.vmm != nil {
			o := s.vmm.createLeaf(gen, req.GetCreateLeaf())
			lo = &o
		}
	case role.VerbKillLeaf:
		if s.vmm != nil {
			o := s.vmm.killLeaf(ctx, gen, req.GetKillLeaf())
			lo = &o
		}
	case role.VerbKillHelpers:
		if s.vmm != nil {
			o := s.vmm.killHelpers(ctx, gen, req.GetKillHelpers())
			lo = &o
			if o.status == pb.Status_OK {
				s.releaseSlots(ctx, x, req.GetKillHelpers().GetOpId(), true)
			}
		}
	case role.VerbRemoveLeaf:
		if s.vmm != nil {
			o := s.vmm.removeLeaf(gen, req.GetRemoveLeaf())
			lo = &o
			if rl := req.GetRemoveLeaf(); o.status == pb.Status_OK && rl.GetKind() == pb.LeafKind_LEAF_KIND_HELPER {
				if op, err := hex.DecodeString(rl.GetName()); err == nil {
					s.releaseSlots(ctx, x, op, false)
				}
			}
		}
	}
	if lo == nil {
		return 0, "", nil, false
	}
	x.rec.Target = lo.target
	s.logRefusal(x, lo.status, lo.err)
	if lo.status != pb.Status_OK {
		return lo.status, lo.reason, nil, true
	}
	return lo.status, lo.reason, &pb.Response{Result: &pb.Response_Leaf{Leaf: lo.leaf}}, true
}

// dispatchSlot answers RESERVE_SLOT, SPAWN and WAIT.
func (s *Server) dispatchSlot(ctx context.Context, x *exchange) (pb.Status, string, *pb.Response) {
	req := x.req
	switch x.verb {
	case role.VerbReserveSlot:
		info, so := s.vmm.reserve(req.GetOpId())
		if so != nil {
			s.logRefusal(x, so.status, so.err)
			return so.status, so.reason, nil
		}
		x.rec.Target = fmt.Sprintf("slot %d", info.GetSlotUid())
		return pb.Status_OK, role.ReasonNone, &pb.Response{Result: &pb.Response_Slot{Slot: info}}
	case role.VerbWait:
		res, so := s.vmm.wait(ctx, req.GetOpId(), req.GetWait())
		if so != nil {
			s.logRefusal(x, so.status, so.err)
			return so.status, so.reason, nil
		}
		return pb.Status_OK, role.ReasonNone, &pb.Response{Result: &pb.Response_Wait{Wait: res}}
	}
	ctx = withRequester(ctx, func() bool { return peerGone(x.c) })
	out := s.vmm.spawn(ctx, req.GetScopeGeneration(), req.GetOpId(), req.GetSpawn(), x.fds)
	x.rec.Target = out.target
	if out.status != pb.Status_OK {
		if out.err == nil {
			out.err = errors.New(out.reason)
		}
		s.logRefusal(x, out.status, out.err)
		return out.status, out.reason, nil
	}
	x.respFDs = []int{out.pidfd}
	return out.status, out.reason, &pb.Response{Result: &pb.Response_Started{Started: out.started}}
}

// releaseSlots releases the slot of op (all slots when op is empty and all
// is set) after its leaf was killed or removed; a slot that cannot be
// released yet (its workload not reaped, its sweep failed) is logged and
// released by a later request.
func (s *Server) releaseSlots(ctx context.Context, x *exchange, op []byte, all bool) {
	var err error
	switch {
	case len(op) == len(opKey{}):
		var k opKey
		copy(k[:], op)
		err = s.vmm.slots.release(ctx, k)
	case len(op) == 0 && all:
		err = s.vmm.slots.releaseAll(ctx)
	}
	if err != nil {
		s.o.Log.Info("workload slot not released yet", "role", s.o.Role.String(), "verb", x.verb.String(), "cause", err.Error())
	}
}

// logRefusal logs the cause of a refused scope or leaf verb (the answer
// carries only its closed reason).
func (s *Server) logRefusal(x *exchange, status pb.Status, err error) {
	if err == nil {
		return
	}
	s.o.Log.Info("host helper verb refused", "role", s.o.Role.String(), "verb", x.verb.String(),
		"target", x.rec.Target, "status", status.String(), "cause", err.Error())
}
