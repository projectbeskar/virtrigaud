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
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
)

// digest is the configuration digest the tests expect.
var digest = bytes.Repeat([]byte{9}, 32)

// fakeHelper serves the sockets of every role in a directory, answering
// each request with answer(role, request). It counts the requests it read.
type fakeHelper struct {
	dir   string
	reads atomic.Int32
}

func startFake(t *testing.T, answer func(r role.Role, req *pb.Request) *pb.Response) *fakeHelper {
	t.Helper()
	return startFakeFDs(t, func(r role.Role, req *pb.Request, fds []int) (*pb.Response, []int) {
		wire.CloseFDs(fds)
		return answer(r, req), nil
	})
}

// startFakeFDs is startFake with descriptors: answer gets the request's and
// returns those to send with the answer (closed after sending).
func startFakeFDs(t *testing.T, answer func(r role.Role, req *pb.Request, fds []int) (*pb.Response, []int)) *fakeHelper {
	t.Helper()
	f := &fakeHelper{dir: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	n := 0
	for _, r := range role.All() {
		ln, err := net.ListenUnix(network, &net.UnixAddr{Name: filepath.Join(f.dir, r.String()+socketSuffix), Net: network})
		if err != nil {
			t.Fatal(err)
		}
		context.AfterFunc(ctx, func() { _ = ln.Close() })
		n++
		go func() {
			defer func() { done <- struct{}{} }()
			for {
				c, err := ln.AcceptUnix()
				if err != nil {
					return
				}
				msg, fds, err := wire.Recv(c, wire.MaxRequest, role.MaxSpawnFDs)
				if err == nil {
					f.reads.Add(1)
					if req, err := wire.DecodeRequest(msg); err == nil {
						resp, out := answer(r, req, fds)
						if b, err := wire.EncodeResponse(resp); err == nil {
							_ = wire.Send(c, b, out)
						}
						wire.CloseFDs(out)
					} else {
						wire.CloseFDs(fds)
					}
				}
				_ = c.Close()
			}
		}()
	}
	t.Cleanup(func() {
		cancel()
		for i := 0; i < n; i++ {
			<-done
		}
	})
	return f
}

// honest answers IDENTIFY as the dialled role with the expected digest.
func honest(r role.Role, req *pb.Request) *pb.Response {
	return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_OK, Result: &pb.Response_Identity{Identity: &pb.Identity{
		ProtocolVersion: 1, Role: r.String(), HelperVersion: "test", ConfigDigest: digest,
	}}}
}

// rootServer pretends the server end is root with the given label.
func rootServer(label string) (func(*net.UnixConn) (uint32, error), func(*net.UnixConn) (string, error)) {
	return func(*net.UnixConn) (uint32, error) { return 0, nil }, func(*net.UnixConn) (string, error) { return label, nil }
}

// TestClientServerAuth: the agent sends nothing to a server end that is not
// root, or that lacks the configured label; it identifies an authenticated
// one.
func TestClientServerAuth(t *testing.T) {
	f := startFake(t, honest)
	uid0, label := rootServer("system_u:system_r:vrtg_helper_vmm_t:s0")
	ok := New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label,
		Labels: config.HelperLabels{VMM: "system_u:system_r:vrtg_helper_vmm_t:s0"}})
	for _, r := range role.All() {
		if id, err := ok.Identify(context.Background(), r); err != nil || id.Role != r.String() {
			t.Errorf("%s: %v, %v", r, id, err)
		}
	}
	reads := f.reads.Load()
	for _, tc := range []struct {
		name string
		o    Options
		r    role.Role
	}{
		{"non-root server", Options{ServerUID: func(*net.UnixConn) (uint32, error) { return 1000, nil }}, role.Scope},
		{"server uid unreadable", Options{ServerUID: func(*net.UnixConn) (uint32, error) { return 0, errors.New("EBADF") }}, role.FS},
		{"wrong label", Options{ServerUID: uid0, ServerLabel: func(*net.UnixConn) (string, error) { return "unconfined_t", nil },
			Labels: config.HelperLabels{VMM: "vrtg_helper_vmm_t"}}, role.VMM},
		{"no label shown", Options{ServerUID: uid0, ServerLabel: func(*net.UnixConn) (string, error) { return "", nil },
			Labels: config.HelperLabels{FS: "vrtg_helper_fs_t"}}, role.FS},
		{"label unreadable", Options{ServerUID: uid0, ServerLabel: func(*net.UnixConn) (string, error) { return "", errors.New("EINVAL") },
			Labels: config.HelperLabels{Scope: "x"}}, role.Scope},
	} {
		tc.o.Dir, tc.o.ExpectedDigest = f.dir, digest
		_, err := New(tc.o).Identify(context.Background(), tc.r)
		if !errors.Is(err, ErrUnauthenticated) || Reason(err) != ReasonHelperUnauthenticated {
			t.Errorf("%s: %v, want ErrUnauthenticated", tc.name, err)
		}
	}
	if got := f.reads.Load(); got != reads {
		t.Errorf("the client sent %d requests to unauthenticated servers", got-reads)
	}
	// With the real reader, a test server run by this (non-root) user is
	// refused.
	if os.Getuid() != 0 {
		if _, err := New(Options{Dir: f.dir, ExpectedDigest: digest}).Identify(context.Background(), role.VMM); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("real reader against a non-root server: %v", err)
		}
	}
}

// TestClientIdentifyMismatch: another protocol version or role, another
// configuration digest, a refusal, a response to another request or with a
// reason outside the closed set are all errors.
func TestClientIdentifyMismatch(t *testing.T) {
	uid0, label := rootServer("")
	for _, tc := range []struct {
		name   string
		answer func(r role.Role, req *pb.Request) *pb.Response
		want   error
		reason string
	}{
		{"protocol version", func(r role.Role, req *pb.Request) *pb.Response {
			resp := honest(r, req)
			resp.GetIdentity().ProtocolVersion = 2
			return resp
		}, ErrVersion, ReasonHelperVersion},
		{"role", func(r role.Role, req *pb.Request) *pb.Response {
			resp := honest(r, req)
			resp.GetIdentity().Role = "fs"
			return resp
		}, ErrVersion, ReasonHelperVersion},
		{"digest", func(r role.Role, req *pb.Request) *pb.Response {
			resp := honest(r, req)
			resp.GetIdentity().ConfigDigest = bytes.Repeat([]byte{1}, 32)
			return resp
		}, ErrConfig, ReasonHelperConfig},
		{"no digest", func(r role.Role, req *pb.Request) *pb.Response {
			resp := honest(r, req)
			resp.GetIdentity().ConfigDigest = nil
			return resp
		}, ErrConfig, ReasonHelperConfig},
		{"other request", func(r role.Role, req *pb.Request) *pb.Response {
			resp := honest(r, req)
			resp.RequestId = bytes.Repeat([]byte{3}, 16)
			return resp
		}, ErrProtocol, ReasonHelperUnavailable},
		{"no identity", func(r role.Role, req *pb.Request) *pb.Response {
			return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_OK}
		}, ErrProtocol, ReasonHelperUnavailable},
		{"free-text reason", func(r role.Role, req *pb.Request) *pb.Response {
			return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_PEER_REFUSED, Reason: "because"}
		}, ErrProtocol, ReasonHelperUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startFake(t, tc.answer)
			_, err := New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label}).Identify(context.Background(), role.VMM)
			if !errors.Is(err, tc.want) || Reason(err) != tc.reason {
				t.Errorf("Identify = %v, want %v (%s)", err, tc.want, tc.reason)
			}
		})
	}
	// A refusal is a StatusError.
	f := startFake(t, func(r role.Role, req *pb.Request) *pb.Response {
		return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_PEER_REFUSED, Reason: role.ReasonUnit}
	})
	_, err := New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label}).Identify(context.Background(), role.Scope)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != pb.Status_PEER_REFUSED || se.Reason != role.ReasonUnit || Reason(err) != ReasonHelperUnavailable {
		t.Errorf("refusal: %v", err)
	}
	// No expected digest is never a match.
	f2 := startFake(t, honest)
	if _, err := New(Options{Dir: f2.dir, ServerUID: uid0, ServerLabel: label}).Identify(context.Background(), role.FS); !errors.Is(err, ErrConfig) {
		t.Errorf("no expected digest: %v", err)
	}
	// A missing socket is unavailable.
	if _, err := New(Options{Dir: t.TempDir(), ExpectedDigest: digest}).Identify(context.Background(), role.FS); err == nil || Reason(err) != ReasonHelperUnavailable {
		t.Errorf("missing socket: %v", err)
	}
}
