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

package replay_test

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/check"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/replay"
)

// noAdmin registers nothing: without root (CI) the pool cannot be
// registered, so the workload's first create cannot run.
type noAdmin struct{ called bool }

func (n *noAdmin) Register(context.Context, string, string, string, uint32) error {
	n.called = true
	return nil
}

// Without root the pool stays unregistered: the workload still starts the
// real agent with the journal point hook, marks every commit before its
// first page and after its anchor, and sends a create with a grant the
// agent accepts; the create then cannot prepare storage, which ends the
// workload with an error naming it.
func TestWorkloadMarksCommitsAndSendsGrantedOperations(t *testing.T) {
	f := fixture(t)
	state, pool := crashImage(t, f)
	rec := &replay.Recorder{}
	admin := &noAdmin{}
	r, err := replay.Workload(ctx(t), replay.WorkloadOptions{Fixture: f, StateDir: state, PoolDir: pool, Marker: rec, Admin: admin,
		ImageSize: 256 << 10, OpTimeout: 3 * time.Second})
	if err == nil {
		t.Fatal("the workload succeeded on an unregistered pool")
	}
	if !strings.Contains(err.Error(), "c1") || !admin.called {
		t.Fatalf("err %v (admin called %v)", err, admin.called)
	}
	marks := rec.Marks()
	if len(marks) < 4 || marks[0] != check.MarkStart {
		t.Fatalf("marks %v", marks)
	}
	kinds := map[string]bool{}
	for i, m := range marks[1:] {
		kind, arg := check.ParseMark(m)
		if !strings.HasPrefix(m, check.MarkText(i+1, kind, arg)[:6]) {
			t.Fatalf("mark %d is %q", i+1, m)
		}
		kinds[kind+":"+strings.SplitN(arg, "/", 2)[0]] = true
	}
	for _, want := range []string{"journal:before-store-commit", "journal:after-anchor", "submit:reg", "ack:reg", "submit:c1", "accepted:c1"} {
		if !kinds[want] {
			t.Errorf("no %s mark in %v", want, marks)
		}
	}
	if r == nil || len(r.Marks) != len(marks) || r.Image.Digest == "" || len(r.Ops) < 2 || r.Ops[1].Task == "" {
		t.Fatalf("record %+v", r)
	}
}

// The pipe helper speaks the guest helper's protocol: one request line, one
// reply line, marks and registrations alike.
func TestPipeHelperProtocol(t *testing.T) {
	dir := t.TempDir()
	reqPath, repPath := filepath.Join(dir, "req"), filepath.Join(dir, "rep")
	for _, p := range []string{reqPath, repPath} {
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan []string, 1)
	go func() {
		// The fake helper ends when the client closes its request pipe.
		req, err := os.Open(reqPath)
		if err != nil {
			got <- nil
			return
		}
		defer func() { _ = req.Close() }()
		rep, err := os.OpenFile(repPath, os.O_WRONLY, 0)
		if err != nil {
			got <- nil
			return
		}
		defer func() { _ = rep.Close() }()
		var lines []string
		sc := bufio.NewScanner(req)
		for sc.Scan() {
			lines = append(lines, sc.Text())
			reply := "OK\n"
			if strings.HasPrefix(sc.Text(), "REGISTER") {
				reply = "ERR not root\n"
			}
			_, _ = rep.WriteString(reply)
		}
		got <- lines
	}()
	h, err := replay.OpenPipeHelper(reqPath, repPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Mark(context.Background(), "000001.ack:c1"); err != nil {
		t.Fatal(err)
	}
	if err := h.Register(context.Background(), "/run/a.sock", "pool-a", "/mnt/p", 1000); err == nil || !strings.Contains(err.Error(), "not root") {
		t.Fatalf("register: %v", err)
	}
	if err := h.Register(context.Background(), "/run/a b.sock", "pool-a", "/mnt/p", 1000); err == nil {
		t.Fatal("a field with a space was sent")
	}
	if err := h.Mark(context.Background(), "two\nlines"); err == nil {
		t.Fatal("a mark with a line break was sent")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	lines := <-got
	want := []string{"MARK 000001.ack:c1", "REGISTER /run/a.sock pool-a /mnt/p 1000"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("helper saw %q", lines)
	}
}
