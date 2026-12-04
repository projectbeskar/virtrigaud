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
	"errors"
	"net"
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
	if r == nil || len(r.Marks) != len(marks) || r.Image.Digest == "" || len(r.Ops) < 2 || r.Ops[1].Task == "" ||
		len(r.Ops[1].Request) == 0 || len(r.Ops[1].Salt) == 0 || len(r.Ops[1].EpochHolder) == 0 {
		t.Fatalf("record %+v", r)
	}

	if !strings.HasPrefix(r.Image.URL, "http://127.0.0.1:") {
		t.Fatalf("image source %q not recorded", r.Image.URL)
	}
	// Two crash images of the same end state: one per observation below.
	copyState := func() (string, string) {
		dir := t.TempDir()
		st, pl := filepath.Join(dir, "state"), filepath.Join(dir, "pool")
		if err := replay.CopyTree(state, st); err != nil {
			t.Fatal(err)
		}
		if err := replay.CopyTree(pool, pl); err != nil {
			t.Fatal(err)
		}
		return st, pl
	}
	stateA, poolA := copyState()
	stateB, poolB := copyState()

	// The creates were accepted and stopped with the agent: after a restart
	// they keep no request and stay RUNNING. The checker delivers each again
	// (the same attempt, a fresh grant, expect_known as they were accepted),
	// with the recorded image source served again; the agent takes them and
	// ends them (on this unregistered pool, definitely not performed). The
	// acknowledged registration the fake admin never made is a FAIL.
	k := len(r.Marks) - 1
	obs, err := replay.Observe(ctx(t), f, r, replay.ObserveOptions{StateDir: stateA, PoolDir: poolA, Settle: 8 * time.Second, CrashMark: k})
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Redelivered) == 0 || obs.Redelivered[0] != "c1" {
		t.Fatalf("redelivered %v (before %+v, after %+v)", obs.Redelivered, obs.TasksBeforeRedelivery, obs.Tasks)
	}
	for _, n := range obs.Redelivered {
		if obs.TasksBeforeRedelivery[n].Outcome != check.TaskRunning {
			t.Fatalf("%s delivered again though it answered %+v", n, obs.TasksBeforeRedelivery[n])
		}
		if got := obs.Tasks[n]; got.Outcome == check.TaskRunning || got.Outcome == check.TaskNoAnswer {
			t.Fatalf("%s: no terminal outcome after its redelivery: %+v", n, got)
		}
	}
	c := check.Classify(r, k, "", obs)
	if c.Verdict != check.VerdictFail || !strings.Contains(strings.Join(c.Failures, "|"), "not registered") {
		t.Fatalf("classification %+v", c)
	}

	// The same state with c1 taken as acknowledged before the crash (an
	// agent that reverted an acknowledged create to RUNNING): it is not
	// delivered again, and the case is a FAIL however recovery would end.
	acked := *r
	acked.Marks = append(append([]string(nil), r.Marks[:k]...), check.MarkText(k, check.MarkAck, "c1"), check.MarkEnd)
	obs, err = replay.Observe(ctx(t), f, &acked, replay.ObserveOptions{StateDir: stateB, PoolDir: poolB, Settle: 8 * time.Second, CrashMark: k})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range obs.Redelivered {
		if n == "c1" {
			t.Fatal("an acknowledged operation was delivered again")
		}
	}
	c = check.Classify(&acked, k, "", obs)
	if c.Verdict != check.VerdictFail || !strings.Contains(strings.Join(c.Failures, "|"), "c1: acknowledged before the crash") {
		t.Fatalf("classification %+v", c)
	}
}

// Observe serves the recorded image source at its address: a create
// delivered again fetches its image there. An address that cannot be served
// again is an observation error, never a silent change of source.
func TestObserveServesTheRecordedImageSource(t *testing.T) {
	f := fixture(t)
	state, pool := crashImage(t, f)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	rec := emptyRecord()
	rec.Image.URL = "http://" + busy.Addr().String() + "/img/golden.raw"
	if _, err := replay.Observe(ctx(t), f, rec, replay.ObserveOptions{StateDir: state, PoolDir: pool}); err == nil ||
		!strings.Contains(err.Error(), busy.Addr().String()) {
		t.Fatalf("observe with the recorded image address taken: %v", err)
	}
}

// fifos makes a request and a reply pipe in dir.
func fifos(t *testing.T, dir, name string) (req, rep string) {
	t.Helper()
	req, rep = filepath.Join(dir, name+".req"), filepath.Join(dir, name+".rep")
	for _, p := range []string{req, rep} {
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return req, rep
}

// serve is a fake helper loop on one pipe pair: it answers each request
// line with handle's reply until the client closes the request pipe, and
// sends the lines it saw.
func serve(req, rep string, handle func(string) string) <-chan []string {
	got := make(chan []string, 1)
	go func() {
		// The fake helper ends when the client closes its request pipe.
		var lines []string
		defer func() { got <- lines }()
		r, err := os.Open(req)
		if err != nil {
			return
		}
		defer func() { _ = r.Close() }()
		w, err := os.OpenFile(rep, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		defer func() { _ = w.Close() }()
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			lines = append(lines, sc.Text())
			_, _ = w.WriteString(handle(sc.Text()) + "\n")
		}
	}()
	return got
}

// The helper's mark and admin pipes speak the guest helper's protocol: one
// request line, one reply line.
func TestPipeHelperProtocol(t *testing.T) {
	dir := t.TempDir()
	mreq, mrep := fifos(t, dir, "mark")
	areq, arep := fifos(t, dir, "admin")
	marks := serve(mreq, mrep, func(string) string { return "OK" })
	admins := serve(areq, arep, func(string) string { return "ERR not root" })
	m, err := replay.OpenPipeMarker(mreq, mrep)
	if err != nil {
		t.Fatal(err)
	}
	a, err := replay.OpenPipeAdmin(areq, arep)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Mark(context.Background(), "000001.ack:c1"); err != nil {
		t.Fatal(err)
	}
	if err := a.Register(context.Background(), "/run/a.sock", "pool-a", "/mnt/p", 1000); err == nil || !strings.Contains(err.Error(), "not root") {
		t.Fatalf("register: %v", err)
	}
	if err := a.Register(context.Background(), "/run/a b.sock", "pool-a", "/mnt/p", 1000); err == nil {
		t.Fatal("a field with a space was sent")
	}
	if err := m.Mark(context.Background(), "two words"); err == nil {
		t.Fatal("a mark with white space was sent")
	}
	if err := errors.Join(m.Close(), a.Close()); err != nil {
		t.Fatal(err)
	}
	if got := <-marks; strings.Join(got, "|") != "MARK 000001.ack:c1" {
		t.Fatalf("mark helper saw %q", got)
	}
	if got := <-admins; strings.Join(got, "|") != "REGISTER /run/a.sock pool-a /mnt/p 1000" {
		t.Fatalf("admin helper saw %q", got)
	}
}

// A registration commits to the agent's journal, whose commit marks must be
// written while the registration waits for its reply. The fake admin helper
// does what the agent does during a registration: it marks (as the journal
// point hook would, through the same marker) and replies only once the mark
// was written. With one shared pipe this deadlocked; with separate pipes
// both calls finish.
func TestRegistrationDoesNotBlockMarks(t *testing.T) {
	dir := t.TempDir()
	mreq, mrep := fifos(t, dir, "mark")
	areq, arep := fifos(t, dir, "admin")
	marks := serve(mreq, mrep, func(string) string { return "OK" })
	mready := make(chan *replay.PipeMarker, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	admins := serve(areq, arep, func(string) string {
		m := <-mready
		mready <- m
		if err := m.Mark(ctx, "000002.journal:before-store-commit/1"); err != nil {
			return "ERR " + err.Error()
		}
		return "OK"
	})
	m, err := replay.OpenPipeMarker(mreq, mrep)
	if err != nil {
		t.Fatal(err)
	}
	mready <- m
	a, err := replay.OpenPipeAdmin(areq, arep)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Register(ctx, "/run/a.sock", "pool-a", "/mnt/p", 1000); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := errors.Join(m.Close(), a.Close()); err != nil {
		t.Fatal(err)
	}
	if got := <-marks; len(got) != 1 || !strings.Contains(got[0], "before-store-commit") {
		t.Fatalf("marks %q", got)
	}
	<-admins
}

// Every helper call honours its context: a helper that never replies ends
// the call when the context ends, and the pipe refuses later calls.
func TestHelperCallsHonourTheirContext(t *testing.T) {
	dir := t.TempDir()
	mreq, mrep := fifos(t, dir, "mark")
	block := make(chan struct{})
	done := serve(mreq, mrep, func(string) string { <-block; return "OK" })
	m, err := replay.OpenPipeMarker(mreq, mrep)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := m.Mark(ctx, "000001.ack:c1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mark: %v", err)
	}
	if err := m.Mark(context.Background(), "000002.ack:c2"); !errors.Is(err, replay.ErrHelperBroken) {
		t.Fatalf("mark after a cut call: %v", err)
	}
	close(block)
	_ = m.Close()
	<-done
}
