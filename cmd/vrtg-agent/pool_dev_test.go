//go:build virtrigaud_dev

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

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/pool"
)

// self is this process's uid, as a flag value: the test serves the socket.
func self() string { return strconv.Itoa(os.Getuid()) }

// fakeAdmin answers one admin command per connection with resp and records
// the requests.
func fakeAdmin(t *testing.T, resp pool.AdminResponse) (string, *[]pool.AdminRequest) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "admin.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got []pool.AdminRequest
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var req pool.AdminRequest
			if err := json.NewDecoder(c).Decode(&req); err == nil {
				got = append(got, req)
			}
			_ = json.NewEncoder(c).Encode(resp)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	return sock, &got
}

// TestPoolCommandSendsTheRequest: each pool command maps its flags onto the
// admin request and reports the agent's answer.
func TestPoolCommandSendsTheRequest(t *testing.T) {
	sock, got := fakeAdmin(t, pool.AdminResponse{OK: true, Status: []pool.Status{{Name: "pool-a", Reason: pool.ReasonReady, Ready: true}}})
	cases := []struct {
		args []string
		want pool.AdminRequest
	}{
		{[]string{"register", "--name=pool-a", "--path=/srv/pool-a"}, pool.AdminRequest{Command: "register", Name: "pool-a", Path: "/srv/pool-a"}},
		{[]string{"reregister", "--name=pool-a", "--i-understand-ops-become-lost", "--take-over-from-host=h2", "--confirm-host-down"},
			pool.AdminRequest{Command: "reregister", Name: "pool-a", ConfirmOpsLost: true, TakeOverFromHost: "h2", ConfirmHostDown: true}},
		{[]string{"reregister", "--name=pool-a", "--i-understand-ops-become-lost", "--no-marker", "--confirm-host-down", "--replaced-device"},
			pool.AdminRequest{Command: "reregister", Name: "pool-a", ConfirmOpsLost: true, NoMarker: true, ConfirmHostDown: true, ReplacedDevice: true}},
		{[]string{"adopt", "--name=pool-a", "--purge"}, pool.AdminRequest{Command: "adopt", Name: "pool-a", Purge: true}},
		{[]string{"ack-fault", "--name=pool-a"}, pool.AdminRequest{Command: "ack-fault", Name: "pool-a"}},
		{[]string{"resume-grow", "--vm-uid=vm-a", "--binding=0123456789abcdef0123456789abcdef"},
			pool.AdminRequest{Command: "resume-grow", VMUID: "vm-a", BindingID: "0123456789abcdef0123456789abcdef"}},
		{[]string{"status"}, pool.AdminRequest{Command: "status"}},
	}
	for i, c := range cases {
		var stdout, stderr bytes.Buffer
		args := append([]string{"pool", c.args[0], "--socket=" + sock, "--agent-user=" + self()}, c.args[1:]...)
		if code := realMain(args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, stderr.String())
		}
		if len(*got) != i+1 || (*got)[i] != c.want {
			t.Errorf("%v: sent %+v, want %+v", args, (*got)[len(*got)-1], c.want)
		}
		if !strings.Contains(stdout.String(), `"ready": true`) {
			t.Errorf("%v: output %s", args, stdout.String())
		}
	}
}

// TestPoolCommandFailures: a refused command exits 1 with the agent's
// error; usage errors exit 2 without contacting the agent.
func TestPoolCommandFailures(t *testing.T) {
	sock, got := fakeAdmin(t, pool.AdminResponse{Error: `pool "pool-a": FOREIGN_HOST`, Reason: pool.ReasonForeignHost})
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"pool", "reregister", "--socket=" + sock, "--agent-user=" + self(), "--name=pool-a", "--i-understand-ops-become-lost"}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "FOREIGN_HOST") {
		t.Errorf("exit %d\n%s", code, stderr.String())
	}
	for _, args := range [][]string{
		{"pool"}, {"pool", "format"}, {"pool", "register", "--socket=" + sock, "--name=pool-a"}, {"pool", "ack-fault", "--socket=" + sock},
		{"pool", "adopt", "--socket=" + sock, "--name=pool-a", "--confirm-host-down"}, {"pool", "status", "--socket=" + sock, "extra"},
		{"pool", "resume-grow", "--socket=" + sock, "--vm-uid=vm-a"}, {"pool", "resume-grow", "--socket=" + sock, "--binding=00"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := realMain(args, &stdout, &stderr); code != 2 {
			t.Errorf("%v: exit %d\n%s", args, code, stderr.String())
		}
	}
	if len(*got) != 1 {
		t.Errorf("usage errors contacted the agent: %d requests", len(*got))
	}
	stderr.Reset()
	if code := realMain([]string{"pool", "status", "--agent-user=" + self(), "--socket=" + filepath.Join(t.TempDir(), "none.sock")}, &stdout, &stderr); code != 1 {
		t.Errorf("no agent: exit %d", code)
	}
	stderr.Reset()
	if code := realMain([]string{"pool", "status", "--agent-user=" + strconv.Itoa(os.Getuid()+1), "--socket=" + sock}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "not served by the agent's user") {
		t.Errorf("another server: exit %d\n%s", code, stderr.String())
	}
}
