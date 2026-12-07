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
		s.vmm = newVMMBackend(*s.o.VMM, s.o.Config)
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
		return pb.Status_OK, role.ReasonNone, &pb.Response{Result: &pb.Response_Scan{Scan: s.vmm.scan()}}, true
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
		}
	case role.VerbRemoveLeaf:
		if s.vmm != nil {
			o := s.vmm.removeLeaf(gen, req.GetRemoveLeaf())
			lo = &o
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

// logRefusal logs the cause of a refused scope or leaf verb (the answer
// carries only its closed reason).
func (s *Server) logRefusal(x *exchange, status pb.Status, err error) {
	if err == nil {
		return
	}
	s.o.Log.Info("host helper verb refused", "role", s.o.Role.String(), "verb", x.verb.String(),
		"target", x.rec.Target, "status", status.String(), "cause", err.Error())
}
