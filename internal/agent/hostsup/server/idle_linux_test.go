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
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// idleServer starts a server of role r with an idle exit of d and returns
// its harness and the channel Serve's result arrives on.
func idleServer(t *testing.T, r role.Role, d time.Duration, mod func(o *Options)) (*harness, <-chan error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "h.sock")
	ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{path: path, peers: &fakePeers{peer: agentPeer()}, clock: &clock{t: time.Unix(1_800_000_000, 0)}, logs: &logs{}}
	h.cfg = testConfig(t, nil)
	o := Options{
		Role: r, Config: h.cfg, Listener: ln, Peers: h.peers, CgroupRoot: "/nonexistent",
		Inode:          func(string) (uint64, bool, error) { return 0, false, nil },
		SELinuxEnabled: func() bool { return false },
		Log:            funcr.NewJSON(h.logs.add, funcr.Options{}),
		Notifier:       noNotify{}, Now: h.clock.now, Version: "test", IdleExit: d,
	}
	if mod != nil {
		mod(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	h.s = s
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
	})
	return h, done
}

// TestIdleExitOnlyFSRole: only the fs role may be given an idle exit; a
// scope or vmm server with one is refused at construction.
func TestIdleExitOnlyFSRole(t *testing.T) {
	for _, r := range []role.Role{role.Scope, role.VMM} {
		ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "s"), Net: "unixpacket"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = New(Options{Role: r, Config: testConfig(t, nil), Listener: ln, IdleExit: time.Minute})
		_ = ln.Close()
		if err == nil {
			t.Errorf("a %s server with an idle exit was built", r)
		}
	}
}

// TestIdleExitDrainsThenExits: the fs role does not exit while a request
// is in flight; it serves it, and once no connection has been open for the
// idle period Serve returns nil.
func TestIdleExitDrainsThenExits(t *testing.T) {
	held := make(chan struct{})
	release := make(chan struct{})
	checks := make(chan bool, 16)
	h, done := idleServer(t, role.FS, 300*time.Millisecond, func(o *Options) {
		o.hold = func(role.Verb) {
			close(held)
			<-release
		}
		o.idleChecked = func(exiting bool) { checks <- exiting }
	})
	resp := make(chan *pb.Response, 1)
	go func() {
		r, err := h.try(role.VerbRelabel, nil) // a data verb: it holds its slot
		if err != nil {
			t.Error(err)
		}
		resp <- r
	}()
	<-held
	// The idle timer fires while the request is held: no exit.
	if exiting := <-checks; exiting {
		t.Fatal("the helper exited with a request in flight")
	}
	select {
	case err := <-done:
		t.Fatalf("Serve returned with a request in flight: %v", err)
	default:
	}
	close(release)
	if r := <-resp; r == nil || r.GetStatus() == pb.Status_STATUS_UNSPECIFIED {
		t.Fatalf("the in-flight request was not answered: %v", r)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the idle fs helper did not exit")
	}
	// Its own copy of the listener is closed: under socket activation the
	// next request waits on systemd's copy and starts a new helper.
	if _, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"}); err == nil {
		t.Error("the exited helper still accepts connections")
	}
}

// TestNoIdleExitScopeVMM: the scope and vmm roles, built without an idle
// exit as the command builds them (role.IdleExit), keep serving.
func TestNoIdleExitScopeVMM(t *testing.T) {
	for _, r := range []role.Role{role.Scope, role.VMM} {
		h, done := idleServer(t, r, role.IdleExit(r), nil)
		if role.IdleExit(r) != 0 || h.s.o.IdleExit != 0 {
			t.Fatalf("%s has an idle exit", r)
		}
		h.call(t, role.VerbIdentify, nil)
		select {
		case err := <-done:
			t.Fatalf("%s: Serve returned: %v", r, err)
		default:
		}
	}
}

// TestMaxLifetimeExitsDespiteSteadyRequests: requests more often than the
// idle exit keep the fs role from ever being idle; past its maximum
// lifetime it still exits at the first moment no connection is open, so a
// pool mounted since its start is eventually seen (guard
// helper-fs-max-lifetime).
func TestMaxLifetimeExitsDespiteSteadyRequests(t *testing.T) {
	if role.MaxLifetime(role.FS) <= role.FSIdleExit || role.MaxLifetime(role.Scope) != 0 || role.MaxLifetime(role.VMM) != 0 {
		t.Fatal("only the fs role has a maximum lifetime, longer than its idle exit")
	}
	h, done := idleServer(t, role.FS, time.Hour, func(o *Options) { o.MaxLifetime = 300 * time.Millisecond })
	deadline := time.After(5 * time.Second)
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Serve: %v", err)
			}
			return
		case <-deadline:
			t.Fatal("the fs helper did not exit after its maximum lifetime")
		case <-time.After(20 * time.Millisecond):
			_, _ = h.try(role.VerbIdentify, nil)
		}
	}
}

// TestMaxLifetimeOnlyFSRole: a scope or vmm server with a maximum lifetime
// is refused at construction.
func TestMaxLifetimeOnlyFSRole(t *testing.T) {
	for _, r := range []role.Role{role.Scope, role.VMM} {
		ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "s"), Net: "unixpacket"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = New(Options{Role: r, Config: testConfig(t, nil), Listener: ln, MaxLifetime: time.Minute})
		_ = ln.Close()
		if err == nil {
			t.Errorf("a %s server with a maximum lifetime was built", r)
		}
	}
}
