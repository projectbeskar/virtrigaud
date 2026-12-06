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

package replay

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
)

// Only an answer in the agent's own error domain is an agent-side refusal;
// internal, unknown, authentication and transport errors are infrastructure.
func TestAgentRefusalNeedsTheAgentsErrorDomain(t *testing.T) {
	withInfo := func(code codes.Code, domain string) error {
		st, err := status.New(code, "x").WithDetails(&errdetails.ErrorInfo{Reason: "R", Domain: domain})
		if err != nil {
			t.Fatal(err)
		}
		return st.Err()
	}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{withInfo(codes.FailedPrecondition, server.ErrorInfoDomain), true},
		{withInfo(codes.Unavailable, server.ErrorInfoDomain), true},
		{withInfo(codes.FailedPrecondition, "example.org"), false},
		{status.Error(codes.Internal, "x"), false},
		{status.Error(codes.Unknown, "x"), false},
		{status.Error(codes.Unauthenticated, "x"), false},
		{status.Error(codes.InvalidArgument, "x"), false},
		{errors.New("dial: refused"), false},
	} {
		if got := agentRefusal(c.err); got != c.want {
			t.Errorf("%v: refusal %v, want %v", c.err, got, c.want)
		}
	}
}

// The image server serves the golden image at the URL the record names, on
// the loopback only, and admits exactly that source.
func TestServeImageAt(t *testing.T) {
	img := bytes.Repeat([]byte("golden"), 1000)
	srv, err := serveImageAt("http://127.0.0.1:0/img/golden.raw", img)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(srv.url) // #nosec G107 -- a loopback test server
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	srv.stop()
	if !bytes.Equal(got, img) {
		t.Fatalf("served %d bytes", len(got))
	}
	if len(srv.sources) != 1 || srv.sources[0].Host != "127.0.0.1" || srv.sources[0].Port == 0 || srv.sources[0].PathPrefix != "/img/" {
		t.Fatalf("sources %+v", srv.sources)
	}
	again, err := serveImageAt(srv.url, img) // the same address, served again
	if err != nil {
		t.Fatal(err)
	}
	again.stop()
	for _, bad := range []string{"http://192.0.2.1:8080/img/golden.raw", "https://127.0.0.1:1/img/golden.raw", "http://127.0.0.1:1/other"} {
		if s, err := serveImageAt(bad, img); err == nil {
			s.stop()
			t.Errorf("%s served", bad)
		}
	}
}
