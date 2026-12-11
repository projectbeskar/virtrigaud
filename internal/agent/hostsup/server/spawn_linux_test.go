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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// TestSpawnStarted: a SPAWN with a live reservation, the profile's
// descriptors and a slot ACL starts the verified launcher in its
// operation's leaf as the slot uid, with the profile's argv, reads the
// ready record, samples the running child and answers started with the
// pid, start time, slot uid, readiness report and a pidfd.
func TestSpawnStarted(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(1)
	o := h.spawn(op)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	uid := h.cfg.SlotUIDs.Base
	st := o.started
	if st.GetSlotUid() != uid || st.GetPid() != 40001 || st.GetStartTime() != 777 {
		t.Errorf("started %v", st)
	}
	rd := st.GetReadiness()
	want := selftestFilter(t)
	if !slices.Equal(rd.GetFilterSha256(), want[:]) || rd.GetFilterId() != h.b.filterIDs["selftest/1"] || rd.GetFilterId() == "" ||
		rd.GetLandlockAbi() != 6 || !rd.GetPostExecSampled() {
		t.Errorf("readiness %v", rd)
	}
	if o.pidfd < 0 {
		t.Fatal("no pidfd")
	}
	_ = unix.Close(o.pidfd)
	s := h.l.lastSpec()
	name, _ := layout.HelperLeafName(op)
	wantArgv := []string{launcherArgv0, "--profile=selftest", "--version=1", fmt.Sprintf("--uid=%d", uid), fmt.Sprintf("--gid=%d", uid),
		"--p-mode=all", fmt.Sprintf("--p-fsize=%d", testFSize)}
	if s.path != launcherExecPath || !slices.Equal(s.argv, wantArgv) || len(s.files) != 7 {
		t.Errorf("spec path %q argv %q files %d", s.path, s.argv, len(s.files))
	}
	if filepath.Base(s.files[launcherFD].Name()) != "vrtg-launcher" {
		t.Errorf("descriptor %d is %q, not the verified launcher", launcherFD, s.files[launcherFD].Name())
	}
	if got := h.k.where(40001); got != filepath.Join(h.k.scopePath(), layout.HelpersDir, name) {
		t.Errorf("the child runs in %q", got)
	}
	// The helper reaps the workload when it exits.
	h.l.exitChild(40001, &pb.WaitResult{Exited: true, ExitCode: 0})
	waitFor(t, "the reap", h.l.child(40001).wasReaped)
}

// TestSpawnRequestRefusals: the request is checked before any reservation
// is used: kind, leaf, profile, parameters, limits and descriptor count.
func TestSpawnRequestRefusals(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(2)
	info := h.reserve(op)
	fds := h.spawnFDs()
	for name, c := range map[string]struct {
		mod    func(*pb.Spawn)
		op     []byte
		nfds   int
		status pb.Status
		reason string
	}{
		"vm kind":         {mod: func(s *pb.Spawn) { s.Kind = pb.LeafKind_LEAF_KIND_VM }, status: pb.Status_NOT_YET, reason: role.ReasonLeafKindVM},
		"no kind":         {mod: func(s *pb.Spawn) { s.Kind = 0 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"other leaf":      {mod: func(s *pb.Spawn) { s.Leaf = testOp }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"no op":           {op: []byte{}, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"vm uid":          {mod: func(s *pb.Spawn) { s.VmUid = 1000000 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"no profile":      {mod: func(s *pb.Spawn) { s.Profile = 0 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"later profile":   {mod: func(s *pb.Spawn) { s.Profile = pb.Profile(99) }, status: pb.Status_NOT_YET, reason: role.ReasonProfile},
		"profile version": {mod: func(s *pb.Spawn) { s.ProfileVersion = 2 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"missing param":   {mod: func(s *pb.Spawn) { s.Params = s.Params[:1] }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"repeated param": {mod: func(s *pb.Spawn) { s.Params[1] = &pb.SpawnParam{Slot: 0, Value: &pb.SpawnParam_EnumValue{}} },
			status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"decimal range": {mod: func(s *pb.Spawn) { s.Params[1].Value = &pb.SpawnParam_Number{Number: 1} },
			status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"enum range": {mod: func(s *pb.Spawn) { s.Params[0].Value = &pb.SpawnParam_EnumValue{EnumValue: 2} },
			status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"type mismatch": {mod: func(s *pb.Spawn) { s.Params[0].Value = &pb.SpawnParam_Number{Number: 4096} },
			status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"rlimit asked": {mod: func(s *pb.Spawn) { s.Limits = &pb.SpawnLimits{RlimitAs: 1} }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		"memory above": {mod: func(s *pb.Spawn) { s.Limits = &pb.SpawnLimits{MemoryMax: h.cfg.Leaves.MemoryMaxBytes + 1} },
			status: pb.Status_OUT_OF_RANGE, reason: role.ReasonRange},
		"fd count":    {mod: func(s *pb.Spawn) { s.FdCount = 3 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		"too few fds": {nfds: 3, status: pb.Status_BAD_REQUEST, reason: role.ReasonFDMap},
		"bad reservation": {mod: func(s *pb.Spawn) { s.ReservationId = make([]byte, 16) },
			status: pb.Status_NO_RESERVATION, reason: role.ReasonReservation},
	} {
		req := spawnReq(op, info.GetReservationId(), len(fds))
		if c.mod != nil {
			c.mod(req)
		}
		use := fds
		if c.nfds != 0 {
			use = fds[:c.nfds]
			req.FdCount = uint32(c.nfds) // #nosec G115 -- a test count
		}
		reqOp := op
		if c.op != nil {
			reqOp = c.op
		}
		expectSpawn(t, name, h.b.spawn(context.Background(), h.gen, reqOp, req, use), c.status, c.reason)
	}
	if h.l.starts() != 0 {
		t.Errorf("%d launchers started", h.l.starts())
	}
	// None of the refusals used the reservation.
	expectSpawn(t, "after the refusals", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_OK, "")
}

// TestSpawnRequiresLiveReservation: a SPAWN needs its operation's live
// reservation, by id, unused: none, another id, an expired one and a used
// one are NO_RESERVATION, and nothing starts.
func TestSpawnRequiresLiveReservation(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(3)
	fds := h.spawnFDs()
	expectSpawn(t, "none", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, make([]byte, 16), len(fds)), fds), pb.Status_NO_RESERVATION, role.ReasonReservation)
	info := h.reserve(op)
	other := slices.Clone(info.GetReservationId())
	other[0] ^= 1
	expectSpawn(t, "other id", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, other, len(fds)), fds), pb.Status_NO_RESERVATION, role.ReasonReservation)
	h.now.add(role.ReservationTTL + time.Second)
	expectSpawn(t, "expired", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_NO_RESERVATION, role.ReasonReservation)
	if h.l.starts() != 0 {
		t.Fatalf("%d starts", h.l.starts())
	}
	info = h.reserve(op)
	h.aclFor(info.GetSlotUid())
	expectSpawn(t, "fresh", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_OK, "")
	expectSpawn(t, "used", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_NO_RESERVATION, role.ReasonReservation)
	if h.l.starts() != 1 {
		t.Errorf("%d starts", h.l.starts())
	}
}

// TestSpawnChecksFDAccessModes: every descriptor has the type and access
// mode of the profile's map: write-only pipes for standard output and
// error, the source read-only and the output read-write (the converter
// reopens it read-write).
func TestSpawnChecksFDAccessModes(t *testing.T) {
	h := newSpawnHarness(t, nil)
	for name, modes := range map[string][]int{
		"output read-only":   {unix.O_RDONLY, unix.O_RDONLY},
		"output write-only":  {unix.O_RDONLY, unix.O_WRONLY},
		"source read-write":  {unix.O_RDWR, unix.O_RDWR},
		"source as O_PATH":   {unix.O_PATH, unix.O_RDWR},
		"output as O_PATH":   {unix.O_RDONLY, unix.O_PATH | unix.O_RDWR},
		"source write-only":  {unix.O_WRONLY, unix.O_RDWR},
		"swapped directions": {unix.O_RDWR, unix.O_RDONLY},
	} {
		op := testOpID(10)
		info := h.reserve(op)
		fds := h.spawnFDs(modes...)
		expectSpawn(t, name, h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_BAD_REQUEST, role.ReasonFDMap)
	}
	// A regular file as standard output, a pipe as the source.
	op := testOpID(11)
	info := h.reserve(op)
	fds := h.spawnFDs()
	bad := slices.Clone(fds)
	bad[0] = fds[3]
	expectSpawn(t, "stdout a file", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(bad)), bad), pb.Status_BAD_REQUEST, role.ReasonFDMap)
	bad = slices.Clone(fds)
	bad[2] = fds[0]
	expectSpawn(t, "source a pipe", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(bad)), bad), pb.Status_BAD_REQUEST, role.ReasonFDMap)
	if h.l.starts() != 0 {
		t.Errorf("%d starts", h.l.starts())
	}
}

// TestSpawnRefusesPoolFDWithoutSlotACL: each pool descriptor must carry
// exactly one named-user access entry, for the reserved slot uid: no ACL,
// an entry for another uid, or a second named user is refused before
// anything starts.
func TestSpawnRefusesPoolFDWithoutSlotACL(t *testing.T) {
	h := newSpawnHarness(t, nil)
	uid := h.cfg.SlotUIDs.Base
	for name, f := range map[string]func(int) ([]byte, error){
		"no ACL":        func(int) ([]byte, error) { return nil, errFake },
		"another uid":   func(int) ([]byte, error) { return aclBytes(uid + 1), nil },
		"two users":     func(int) ([]byte, error) { return aclBytes(uid, uid+1), nil },
		"no named user": func(int) ([]byte, error) { return aclBytes(), nil },
		"malformed":     func(int) ([]byte, error) { return []byte{2, 0, 0}, nil },
		"mode 0644": func(int) ([]byte, error) {
			return aclWith(aclRead, aclRead, aclRead, aclEnt{aclUser, aclRead, uid}), nil
		},
		"named group": func(int) ([]byte, error) {
			return aclWith(aclRead, 0, 0, aclEnt{aclUser, aclRead, uid}, aclEnt{aclGroup, aclRead, 36}), nil
		},
	} {
		h.setACL(f)
		op := testOpID(20)
		info := h.reserve(op)
		fds := h.spawnFDs()
		expectSpawn(t, name, h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_TARGET_MISMATCH, role.ReasonSlotACL)
	}
	// Only the output lacks it.
	h.setACL(func(fd int) ([]byte, error) {
		var st unix.Stat_t
		_ = unix.Fstat(fd, &st)
		fl, _ := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if fl&unix.O_ACCMODE == unix.O_RDWR {
			return aclBytes(), nil
		}
		return aclBytes(uid), nil
	})
	op := testOpID(20)
	info := h.reserve(op)
	fds := h.spawnFDs()
	expectSpawn(t, "output only", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_TARGET_MISMATCH, role.ReasonSlotACL)
	if h.l.starts() != 0 {
		t.Fatalf("%d starts", h.l.starts())
	}
	h.setACL(nil)
	expectSpawn(t, "slot entry", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_OK, "")
}

// TestSpawnRefusesFileOffPool: a regular descriptor must be on a configured
// pool's device.
func TestSpawnRefusesFileOffPool(t *testing.T) {
	h := newSpawnHarness(t, nil)
	h.b.o.PoolDevices = func() (map[uint64]bool, error) { return map[uint64]bool{1<<40 + 7: true}, nil }
	o := h.spawn(testOpID(21))
	expectSpawn(t, "off pool", o, pb.Status_TARGET_MISMATCH, role.ReasonTarget)
	h.b.o.PoolDevices = func() (map[uint64]bool, error) { return nil, errFake }
	expectSpawn(t, "pools unreadable", h.spawn(testOpID(22)), pb.Status_INTERNAL, role.ReasonInternal)
}

// TestSlotACL parses access ACLs.
func TestSlotACL(t *testing.T) {
	rw := aclRead | aclWrite
	slotRW := aclEnt{aclUser, uint16(rw), 7}
	for name, c := range map[string]struct {
		b      []byte
		access profile.Access
	}{
		"read":            {aclBytes(7), profile.AccessRead},
		"read on rw":      {aclBytes(7), profile.AccessReadWrite},
		"rw":              {aclWith(uint16(rw), 0, 0, slotRW), profile.AccessReadWrite},
		"no mask granted": {aclWith(0, 0, 0, aclEnt{aclUser, 0, 7}), profile.AccessRead},
	} {
		if err := slotACL(c.b, 7, c.access); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		b      []byte
		access profile.Access
	}{
		"empty": {nil, profile.AccessRead}, "header only wrong version": {[]byte{1, 0, 0, 0}, profile.AccessRead},
		"truncated": {aclBytes(7)[:10], profile.AccessRead}, "none": {aclBytes(), profile.AccessRead},
		"other uid": {aclBytes(8), profile.AccessRead}, "two": {aclBytes(7, 7), profile.AccessRead},
		// Mode 0644 with one named user: the group (through the mask)
		// and others can read.
		"mode 0644":            {aclWith(aclRead, aclRead, aclRead, aclEnt{aclUser, aclRead, 7}), profile.AccessRead},
		"group readable":       {aclWith(aclRead, aclRead, 0, aclEnt{aclUser, aclRead, 7}), profile.AccessRead},
		"other readable":       {aclWith(aclRead, 0, aclRead, aclEnt{aclUser, aclRead, 7}), profile.AccessRead},
		"named group":          {aclWith(aclRead, 0, 0, aclEnt{aclUser, aclRead, 7}, aclEnt{aclGroup, aclRead, 9}), profile.AccessRead},
		"write on a read fd":   {aclWith(uint16(rw), 0, 0, slotRW), profile.AccessRead},
		"mask wider than need": {aclWith(uint16(rw), 0, 0, aclEnt{aclUser, aclRead, 7}), profile.AccessRead},
		"execute":              {aclWith(uint16(rw|1), 0, 0, aclEnt{aclUser, uint16(rw | 1), 7}), profile.AccessReadWrite},
		"unknown tag":          {aclWith(aclRead, 0, 0, aclEnt{aclUser, aclRead, 7}, aclEnt{0x40, 0, 0}), profile.AccessRead},
	} {
		if slotACL(c.b, 7, c.access) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestSpawnRefusesPopulatedLeaf: a leaf that already holds a process is
// LEAF_BUSY and nothing starts; the reservation stays usable.
func TestSpawnRefusesPopulatedLeaf(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(30)
	name, _ := layout.HelperLeafName(op)
	if o := h.b.createLeaf(h.gen, helperReq(name, nil)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	leaf := filepath.Join(h.k.scopePath(), layout.HelpersDir, name)
	h.k.place(leaf, 777)
	info := h.reserve(op)
	fds := h.spawnFDs()
	expectSpawn(t, "populated", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	if h.l.starts() != 0 {
		t.Fatal("a launcher started")
	}
	h.k.exit(777)
	expectSpawn(t, "emptied", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_OK, "")
}

// TestSpawnLeafAtomic: the check that the leaf is empty and the start into
// it happen under the leaf's lock, so two starts racing for one leaf never
// both run: exactly one starts and the other is LEAF_BUSY.
func TestSpawnLeafAtomic(t *testing.T) {
	h := newSpawnHarness(t, nil)
	name := testOp
	// Each start waits (bounded) for the other to arrive, so that without
	// the lock both pass the emptiness check before either starts.
	var mu sync.Mutex
	arrived := 0
	both := make(chan struct{})
	h.l.records = [][]byte{}
	h.l.arrive = func() {
		mu.Lock()
		arrived++
		if arrived == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(300 * time.Millisecond):
		}
	}
	var wg sync.WaitGroup
	outs := make([]leafOutcome, 2)
	kids := make([]child, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, leaf, o := h.b.startInLeaf(context.Background(), h.gen, pb.LeafKind_LEAF_KIND_HELPER, name, nil, nil, func(fd int) (child, error) {
				return h.l.start(&startSpec{argv: []string{"--uid=3000000"}, files: make([]*os.File, 4), cgroupFD: fd})
			})
			if leaf != nil {
				_ = leaf.Close()
			}
			outs[i], kids[i] = o, c
		}()
	}
	wg.Wait()
	ok, busy := 0, 0
	for _, o := range outs {
		switch o.status {
		case pb.Status_OK:
			ok++
		case pb.Status_LEAF_BUSY:
			busy++
		}
	}
	if ok != 1 || busy != 1 {
		t.Fatalf("outcomes %v %v: want one started and one LEAF_BUSY", outs[0].status, outs[1].status)
	}
	if procs := h.k.readProcs(filepath.Join(h.k.scopePath(), layout.HelpersDir, name)); len(procs) != 1 {
		t.Errorf("the leaf holds %v", procs)
	}
}

// TestSpawnPostCloneCheck: a process that appears in the leaf between the
// check and the start (or with it) makes the SPAWN LEAF_BUSY; the new
// child and the leaf are killed and the child reaped.
func TestSpawnPostCloneCheck(t *testing.T) {
	h := newSpawnHarness(t, nil)
	h.l.intruder = 999
	op := testOpID(31)
	expectSpawn(t, "intruder", h.spawn(op), pb.Status_LEAF_BUSY, role.ReasonLeafPopulated)
	c := h.l.child(40001)
	if c == nil || !c.wasKilled() {
		t.Fatal("the new child was not killed")
	}
	waitFor(t, "the reap", c.wasReaped)
	name, _ := layout.HelperLeafName(op)
	if h.k.kills[filepath.Join(h.k.scopePath(), layout.HelpersDir, name)] == 0 {
		t.Error("the leaf was not killed")
	}
	// The process ran under the slot: the reservation is used, and WAIT
	// reports the kill.
	res, so := h.b.wait(context.Background(), op, &pb.Wait{TimeoutMs: 1000})
	if so != nil || !res.GetExited() || res.GetSignal() != int32(unix.SIGKILL) {
		t.Errorf("wait %v %+v", res, so)
	}
}

// TestSpawnLauncherOutcomes: the launcher's report and the child's state
// decide: an error record, no record, an exit with 127 after the ready
// record, a report for another profile, slot, descriptor count or filter,
// or from a test build, and a readiness mismatch all refuse (killing and
// reaping the child); an exit before the sample with another status is
// started, not sampled.
func TestSpawnLauncherOutcomes(t *testing.T) {
	uid := uint32(3000000)
	mut := func(f func(*report.Record)) func(t *testing.T) [][]byte {
		return func(t *testing.T) [][]byte {
			r := readyRecord(t, uid)
			f(&r)
			return [][]byte{encodeRecord(r)}
		}
	}
	for name, c := range map[string]struct {
		records func(t *testing.T) [][]byte
		exit    *pb.WaitResult
		state   func(*procState)
		status  pb.Status
		reason  string
		sampled bool
	}{
		"error record": {records: func(*testing.T) [][]byte {
			return [][]byte{encodeRecord(report.Record{Kind: report.KindError, Step: 3, Errno: 13})}
		}, status: pb.Status_SPAWN_FAILED, reason: role.ReasonExec},
		"no record":   {records: func(*testing.T) [][]byte { return [][]byte{} }, status: pb.Status_SPAWN_FAILED, reason: role.ReasonExec},
		"torn record": {records: func(*testing.T) [][]byte { return [][]byte{make([]byte, 100)} }, status: pb.Status_SPAWN_FAILED, reason: role.ReasonExec},
		"exec failed": {records: func(t *testing.T) [][]byte {
			return [][]byte{encodeRecord(readyRecord(t, uid)), encodeRecord(report.Record{Kind: report.KindError, Step: report.StepExec, Errno: 8})}
		}, status: pb.Status_SPAWN_FAILED, reason: role.ReasonExec},
		"exit 127 after ready": {exit: &pb.WaitResult{Exited: true, ExitCode: 127}, state: func(s *procState) { s.noEntry = true },
			status: pb.Status_SPAWN_FAILED, reason: role.ReasonExec},
		"exit 127 sampled": {exit: &pb.WaitResult{Exited: true, ExitCode: 127}, status: pb.Status_SPAWN_FAILED, reason: role.ReasonExec},
		"other profile":    {records: mut(func(r *report.Record) { r.ProfileID = 2 }), status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"other uid":        {records: mut(func(r *report.Record) { r.UID = uid + 1 }), status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"groups":           {records: mut(func(r *report.Record) { r.NGroups = 1 }), status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"descriptors":      {records: mut(func(r *report.Record) { r.NFDs = 3 }), status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"test build":       {records: mut(func(r *report.Record) { r.Flags = report.FlagTestBuild }), status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"other filter":     {records: mut(func(r *report.Record) { r.FilterSHA256[0] ^= 1 }), status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"capability left":  {state: func(s *procState) { s.caps["CapBnd:"] = "00000000000001c0" }, status: pb.Status_READINESS_FAILED, reason: role.ReasonReadiness},
		"exited before sample": {exit: &pb.WaitResult{Exited: true, ExitCode: 0}, state: func(s *procState) { s.noEntry = true },
			status: pb.Status_OK},
		"exited during sample": {exit: &pb.WaitResult{Exited: true, ExitCode: 1}, status: pb.Status_OK},
		"running":              {status: pb.Status_OK, sampled: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSpawnHarness(t, nil)
			if c.records != nil {
				h.l.records = c.records(t)
			}
			h.l.exitAtStart, h.l.state = c.exit, c.state
			o := h.spawn(testOpID(40))
			expectSpawn(t, name, o, c.status, c.reason)
			ch := h.l.child(40001)
			if c.status != pb.Status_OK {
				if c.exit == nil && !ch.wasKilled() {
					t.Error("the refused child was not killed")
				}
				waitFor(t, "the reap", ch.wasReaped)
				return
			}
			_ = unix.Close(o.pidfd)
			if o.started.GetReadiness().GetPostExecSampled() != c.sampled {
				t.Errorf("post_exec_sampled %v", o.started.GetReadiness().GetPostExecSampled())
			}
			ch.end(&pb.WaitResult{Exited: true})
			waitFor(t, "the reap", ch.wasReaped)
		})
	}
}

// TestSpawnReportTimeout: a launcher that never ends its report is killed
// at the request's deadline.
func TestSpawnReportTimeout(t *testing.T) {
	h := newSpawnHarness(t, nil)
	var hold *os.File
	inner := h.b.o.start
	h.b.o.start = func(s *startSpec) (child, error) {
		// Keep a copy of the report pipe open: no end arrives.
		d, err := unix.Dup(int(s.files[3].Fd()))
		if err != nil {
			return nil, err
		}
		hold = os.NewFile(uintptr(d), "hold")
		return inner(s)
	}
	t.Cleanup(func() {
		if hold != nil {
			_ = hold.Close()
		}
	})
	op := testOpID(41)
	info := h.reserve(op)
	fds := h.spawnFDs()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	expectSpawn(t, "timeout", h.b.spawn(ctx, h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_SPAWN_FAILED, role.ReasonExec)
	if !h.l.child(40001).wasKilled() {
		t.Error("not killed")
	}
}

// TestSpawnStartFailure: a start that fails leaves the reservation usable.
func TestSpawnStartFailure(t *testing.T) {
	h := newSpawnHarness(t, nil)
	h.l.startErr = errFake
	op := testOpID(42)
	info := h.reserve(op)
	fds := h.spawnFDs()
	expectSpawn(t, "start", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_SPAWN_FAILED, role.ReasonExec)
	h.l.startErr = nil
	expectSpawn(t, "again", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_OK, "")
}

// TestSpawnScopeGeneration: a SPAWN for another scope generation starts
// nothing.
func TestSpawnScopeGeneration(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(43)
	info := h.reserve(op)
	fds := h.spawnFDs()
	expectSpawn(t, "generation", h.b.spawn(context.Background(), h.gen+1, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_SCOPE_GENERATION, role.ReasonGeneration)
	if h.l.starts() != 0 {
		t.Error("started")
	}
}

// TestSpawnLauncherUnverified: a launcher that does not verify refuses the
// SPAWN and makes the helper drain for a restart (the launcher changed with
// a new helper build).
func TestSpawnLauncherUnverified(t *testing.T) {
	h := newSpawnHarness(t, nil)
	h.launcherErr = ErrLauncherUnverified
	expectSpawn(t, "unverified", h.spawn(testOpID(44)), pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest)
	if !h.b.draining.Load() {
		t.Error("not draining")
	}
	if _, so := h.b.reserve(testOpID(45)); so == nil || so.status != pb.Status_BUSY || so.reason != role.ReasonDraining {
		t.Errorf("reserve while draining: %+v", so)
	}
}

// TestSpawnHelperBinaryChanged: a helper whose own binary changed on disk
// refuses the SPAWN (no workload it could not see through) and drains.
func TestSpawnHelperBinaryChanged(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(46)
	info := h.reserve(op)
	h.self.set(true)
	fds := h.spawnFDs()
	expectSpawn(t, "changed", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperChanged)
	expectSpawn(t, "draining", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_BUSY, role.ReasonDraining)
	if h.l.starts() != 0 {
		t.Error("started")
	}
}

// TestReserveSlot: the same operation gets the same slot and reservation;
// operations get distinct slot uids from the configured range; at most
// "slots" live reservations; uids processes in helper leaves still run as
// are skipped; a reservation expires without a SPAWN.
func TestReserveSlot(t *testing.T) {
	h := newSpawnHarness(t, func(c *config.Config) { c.Slots = 3 })
	base := h.cfg.SlotUIDs.Base
	a := h.reserve(testOpID(1))
	if a.GetSlotUid() != base || len(a.GetReservationId()) != 16 || a.GetExpiresUnix() != h.now.now().Add(role.ReservationTTL).Unix() {
		t.Errorf("first %v", a)
	}
	again := h.reserve(testOpID(1))
	if again.GetSlotUid() != a.GetSlotUid() || !slices.Equal(again.GetReservationId(), a.GetReservationId()) {
		t.Errorf("same op: %v vs %v", again, a)
	}
	h.inUse[base+1] = true
	b := h.reserve(testOpID(2))
	if b.GetSlotUid() != base+2 {
		t.Errorf("second %d, want %d (uid %d still in use)", b.GetSlotUid(), base+2, base+1)
	}
	delete(h.inUse, base+1)
	c := h.reserve(testOpID(3))
	if c.GetSlotUid() != base+1 {
		t.Errorf("third %d", c.GetSlotUid())
	}
	if _, so := h.b.reserve(testOpID(4)); so == nil || so.status != pb.Status_BUSY || so.reason != role.ReasonSlotsFull {
		t.Errorf("over the slot count: %+v", so)
	}
	if _, so := h.b.reserve(nil); so == nil || so.status != pb.Status_BAD_REQUEST {
		t.Errorf("no op: %+v", so)
	}
	// Expiry frees the slots (each one swept first); a uid never released
	// comes before the ones released just now.
	h.now.add(role.ReservationTTL + time.Second)
	d := h.reserve(testOpID(4))
	if d.GetSlotUid() != base+3 {
		t.Errorf("after expiry %d, want %d (never used)", d.GetSlotUid(), base+3)
	}
	if len(h.swept) != 3 {
		t.Errorf("swept %v", h.swept)
	}
	// No slot configured.
	z := newSpawnHarness(t, func(c *config.Config) { c.SlotUIDs = config.Range{} })
	if _, so := z.b.reserve(testOpID(1)); so == nil || so.status != pb.Status_OUT_OF_RANGE {
		t.Errorf("no slots: %+v", so)
	}
}

// TestSlotReuseLeastRecentlyReleased: among the free slot uids, the one
// released longest ago is handed out first.
func TestSlotReuseLeastRecentlyReleased(t *testing.T) {
	h := newSpawnHarness(t, func(c *config.Config) { c.SlotUIDs.Count = 3; c.Slots = 3 })
	base := h.cfg.SlotUIDs.Base
	ctx := context.Background()
	for i := range 3 {
		h.reserve(testOpID(i))
	}
	for _, i := range []int{2, 0, 1} {
		if err := h.b.slots.release(ctx, opKey(testOpID(i))); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []uint32{base + 2, base, base + 1} {
		got := h.reserve(testOpID(10 + int(want-base))).GetSlotUid()
		if got != want {
			t.Fatalf("got %d, want %d", got, want)
		}
		if err := h.b.slots.release(ctx, opKey(testOpID(10+int(want-base)))); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSlotSweepOutsideLock: a sweep runs without the table's lock, and its
// uid is not handed out meanwhile.
func TestSlotSweepOutsideLock(t *testing.T) {
	h := newSpawnHarness(t, func(c *config.Config) { c.SlotUIDs.Count = 1; c.Slots = 1 })
	entered, release := make(chan struct{}), make(chan struct{})
	h.b.slots.sweep = func(uint32) error {
		close(entered)
		<-release
		return nil
	}
	h.reserve(testOpID(1))
	done := make(chan error, 1)
	go func() { done <- h.b.slots.release(context.Background(), opKey(testOpID(1))) }()
	<-entered
	// The table answers while the sweep runs; the uid is not free.
	if _, so := h.b.reserve(testOpID(2)); so == nil || so.status != pb.Status_BUSY {
		t.Errorf("reserve during the sweep: %+v", so)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := h.reserve(testOpID(2)).GetSlotUid(); got != h.cfg.SlotUIDs.Base {
		t.Errorf("after the sweep %d", got)
	}
}

// TestSlotReleasedOnlyAfterSweep: a released slot uid is reused only after
// its files were swept; while the sweep fails it stays out of use.
func TestSlotReleasedOnlyAfterSweep(t *testing.T) {
	h := newSpawnHarness(t, func(c *config.Config) { c.SlotUIDs.Count = 1; c.Slots = 1 })
	base := h.cfg.SlotUIDs.Base
	op := testOpID(1)
	h.reserve(op)
	h.sweepErr = errFake
	ctx := context.Background()
	if o := h.b.killHelpers(ctx, h.gen, &pb.KillHelpers{OpId: op}); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if err := h.b.slots.release(ctx, opKey(op)); err != nil {
		t.Fatal(err)
	}
	if !h.b.slots.isQuarantined(base) {
		t.Fatal("a slot whose sweep failed is not held back")
	}
	if _, so := h.b.reserve(testOpID(2)); so == nil || so.status != pb.Status_BUSY {
		t.Fatalf("the unswept slot was handed out: %+v", so)
	}
	h.sweepErr = nil
	if got := h.reserve(testOpID(2)); got.GetSlotUid() != base {
		t.Errorf("after a good sweep: %d", got.GetSlotUid())
	}
}

// TestSlotReleaseWaitsForReap: KILL_HELPERS releases the slot only once
// the workload was reaped (the kill ends it); a release whose workload is
// still running is deferred.
func TestSlotReleaseWaitsForReap(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(5)
	o := h.spawn(op)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := h.b.slots.release(ctx, opKey(op)); err == nil {
		t.Fatal("released while the workload runs")
	}
	if _, so := h.b.slots.workloadOf(opKey(op)); so != nil {
		t.Fatal("the reservation went")
	}
	if o := h.b.killHelpers(context.Background(), h.gen, &pb.KillHelpers{OpId: op}); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if err := h.b.slots.release(context.Background(), opKey(op)); err != nil {
		t.Fatal(err)
	}
	if _, so := h.b.slots.workloadOf(opKey(op)); so == nil || so.status != pb.Status_NO_RESERVATION {
		t.Errorf("after release: %+v", so)
	}
	if !slices.Contains(h.swept, h.cfg.SlotUIDs.Base) {
		t.Error("not swept")
	}
}

// TestWaitKeepsStatus: WAIT returns a finished workload's exit status, and
// again on every later WAIT (an answer lost on its way loses nothing), until
// KILL_HELPERS or REMOVE_LEAF releases the slot.
func TestWaitKeepsStatus(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(6)
	o := h.spawn(op)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	h.l.exitChild(40001, &pb.WaitResult{Exited: true, ExitCode: 3})
	for i := range 3 {
		res, so := h.b.wait(context.Background(), op, &pb.Wait{TimeoutMs: 5000})
		if so != nil || !res.GetExited() || res.GetExitCode() != 3 {
			t.Fatalf("wait %d: %v %+v", i, res, so)
		}
	}
	if h.b.slots.idle() != true {
		t.Error("an exited, collected workload keeps the helper busy")
	}
	name, _ := layout.HelperLeafName(op)
	if lo := h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: name}); lo.status != pb.Status_OK {
		t.Fatal(lo.err)
	}
	if err := h.b.slots.release(context.Background(), opKey(op)); err != nil {
		t.Fatal(err)
	}
	if _, so := h.b.wait(context.Background(), op, &pb.Wait{}); so == nil || so.status != pb.Status_NO_RESERVATION {
		t.Errorf("after release: %+v", so)
	}
}

// TestWaitRunning: WAIT long-polls a running workload: "running" at its
// timeout, the status as soon as it exits; a timeout above 30 s and an
// operation without a workload are refused.
func TestWaitRunning(t *testing.T) {
	h := newSpawnHarness(t, nil)
	op := testOpID(7)
	if _, so := h.b.wait(context.Background(), op, &pb.Wait{}); so == nil || so.status != pb.Status_NO_RESERVATION || so.reason != role.ReasonReservation {
		t.Errorf("no reservation: %+v", so)
	}
	h.reserve(op)
	if _, so := h.b.wait(context.Background(), op, &pb.Wait{}); so == nil || so.reason != role.ReasonNothingSpawned {
		t.Errorf("nothing spawned: %+v", so)
	}
	if _, so := h.b.wait(context.Background(), op, &pb.Wait{TimeoutMs: 30001}); so == nil || so.status != pb.Status_OUT_OF_RANGE {
		t.Errorf("long timeout: %+v", so)
	}
	if _, so := h.b.wait(context.Background(), []byte{1}, &pb.Wait{}); so == nil || so.status != pb.Status_BAD_REQUEST {
		t.Errorf("bad op: %+v", so)
	}
	info, _ := h.b.slots.reserve(opKey(op))
	fds := h.spawnFDs()
	o := h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds)
	expectSpawn(t, "spawn", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	res, so := h.b.wait(context.Background(), op, &pb.Wait{TimeoutMs: 20})
	if so != nil || res.GetExited() {
		t.Fatalf("running: %v %+v", res, so)
	}
	if h.b.slots.idle() {
		t.Error("a running workload counts as idle")
	}
	// The exit arrives during the long-poll.
	timer := time.AfterFunc(30*time.Millisecond, func() { h.l.exitChild(40001, &pb.WaitResult{Exited: true, Signal: 9}) })
	defer timer.Stop()
	start := time.Now()
	res, so = h.b.wait(context.Background(), op, &pb.Wait{TimeoutMs: 10000})
	if so != nil || !res.GetExited() || res.GetSignal() != 9 || time.Since(start) > 5*time.Second {
		t.Errorf("exit during the poll: %v %+v", res, so)
	}
}

// TestSlotsInUse: the uids of the processes in the helper leaves are read
// from the scope and /proc; an absent scope holds none.
func TestSlotsInUse(t *testing.T) {
	h := newSpawnHarness(t, nil)
	name := testOp
	if o := h.b.createLeaf(h.gen, helperReq(name, nil)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	h.k.place(filepath.Join(h.k.scopePath(), layout.HelpersDir, name), 4242)
	h.l.writeProc(4242, &procState{uid: "3000005", gid: "3000005", caps: map[string]string{}, limits: map[string][2]string{}})
	got, err := h.b.slotsInUse()
	if err != nil || !got[3000005] {
		t.Errorf("in use %v %v", got, err)
	}
	h.b.o.OpenScope = func() (cgroupfs.Dir, error) { return nil, os.ErrNotExist }
	if got, err := h.b.slotsInUse(); err != nil || len(got) != 0 {
		t.Errorf("no scope: %v %v", got, err)
	}
}

// TestSpawnArgsRlimits: the rlimits a readiness sample expects resolve the
// profile's slot-valued limits from the parameters.
func TestSpawnArgsRlimits(t *testing.T) {
	p, bad := spawnProfile(pb.Profile_PROFILE_SELFTEST, 1)
	if bad != nil {
		t.Fatal(bad.err)
	}
	args, rl, err := spawnArgs(p, spawnReq(testOpID(1), nil, 4).GetParams())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(args, " ") != fmt.Sprintf("--p-mode=all --p-fsize=%d", testFSize) || len(rl) != 7 || rl[1] != testFSize || rl[9] != 256<<20 {
		t.Errorf("args %q rlimits %v", args, rl)
	}
}

// TestSpawnLauncherNeverVerified: a launcher that did not verify when the
// helper started (none pinned, not installed) is refused at every SPAWN
// without a drain: a restart could not fix it, and a loop of restarts would
// take the kills down with the unit's start limit. The other verbs keep
// working. A launcher that verifies later is used, and from then on a
// change of it drains.
func TestSpawnLauncherNeverVerified(t *testing.T) {
	t.Run("unpinned", func(t *testing.T) {
		launcher := filepath.Join(t.TempDir(), "vrtg-launcher")
		h := newSpawnHarnessOpts(t, nil, func(o *VMMOptions) {
			o.verifyLauncher, o.LauncherSHA256, o.LauncherPath = nil, nil, launcher
			lc := launcherCheck{path: launcher}
			o.verifyLauncher = lc.open
		})
		op := testOpID(60)
		info := h.reserve(op)
		fds := h.spawnFDs()
		for range 3 {
			expectSpawn(t, "unpinned", h.b.spawn(context.Background(), h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds),
				pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest)
		}
		if h.b.draining.Load() {
			t.Fatal("an unpinned helper drains")
		}
		if o := h.b.killHelpers(context.Background(), h.gen, &pb.KillHelpers{OpId: testOpID(60)}); o.status != pb.Status_OK {
			t.Errorf("kill: %v", o.err)
		}
	})
	t.Run("missing at start, installed later, then changed", func(t *testing.T) {
		var mu sync.Mutex
		var lerr error = ErrLauncherUnverified
		launcher := filepath.Join(t.TempDir(), "vrtg-launcher")
		if err := os.WriteFile(launcher, []byte("l"), 0o755); err != nil {
			t.Fatal(err)
		}
		h := newSpawnHarnessOpts(t, nil, func(o *VMMOptions) {
			o.verifyLauncher = func() (*os.File, error) {
				mu.Lock()
				defer mu.Unlock()
				if lerr != nil {
					return nil, lerr
				}
				return os.Open(launcher)
			}
		})
		expectSpawn(t, "missing", h.spawn(testOpID(70)), pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest)
		if h.b.draining.Load() {
			t.Fatal("a launcher missing at start drains")
		}
		mu.Lock()
		lerr = nil
		mu.Unlock()
		h.aclFor(h.cfg.SlotUIDs.Base + 1)
		o := h.spawn(testOpID(71))
		expectSpawn(t, "installed", o, pb.Status_OK, "")
		_ = unix.Close(o.pidfd)
		mu.Lock()
		lerr = ErrLauncherUnverified
		mu.Unlock()
		h.aclFor(h.cfg.SlotUIDs.Base + 2)
		expectSpawn(t, "changed", h.spawn(testOpID(72)), pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest)
		if !h.b.draining.Load() {
			t.Error("a launcher that verified and then changed does not drain")
		}
		h.l.exitChild(40001, &pb.WaitResult{Exited: true})
	})
	t.Run("own binary unreadable at start", func(t *testing.T) {
		h := newSpawnHarnessOpts(t, nil, func(o *VMMOptions) { o.SelfExe = filepath.Join(t.TempDir(), "missing") })
		expectSpawn(t, "unidentified", h.spawn(testOpID(80)), pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperIdentity)
		if h.b.draining.Load() {
			t.Error("an unidentified helper drains")
		}
	})
}

// TestKillHelpersSerialisedWithSpawn: a KILL_HELPERS of an operation whose
// SPAWN is starting waits for the start and then kills it; a SPAWN after a
// successful kill (of the operation, of every operation, or a removal of
// its leaf) never starts, even one whose reservation was claimed before
// the kill.
func TestKillHelpersSerialisedWithSpawn(t *testing.T) {
	ctx := context.Background()
	t.Run("kill during a start", func(t *testing.T) {
		h := newSpawnHarness(t, nil)
		op := testOpID(90)
		info := h.reserve(op)
		fds := h.spawnFDs()
		entered, proceed := make(chan struct{}), make(chan struct{})
		h.l.arrive = func() { close(entered); <-proceed }
		spawned := make(chan spawnOutcome, 1)
		go func() { spawned <- h.b.spawn(ctx, h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds) }()
		<-entered
		killed := make(chan leafOutcome, 1)
		go func() { killed <- h.b.killHelpers(ctx, h.gen, &pb.KillHelpers{OpId: op}) }()
		select {
		case o := <-killed:
			close(proceed)
			<-spawned
			t.Fatalf("the kill answered %s while a start was in flight", o.status)
		case <-time.After(150 * time.Millisecond):
		}
		close(proceed)
		if o := <-killed; o.status != pb.Status_OK {
			t.Fatalf("kill: %s %v", o.status, o.err)
		}
		if o := <-spawned; o.pidfd >= 0 {
			_ = unix.Close(o.pidfd)
		}
		c := h.l.child(40001)
		waitFor(t, "the kill of the started child", func() bool { r, _ := c.Peek(); return r != nil })
		name, _ := layout.HelperLeafName(op)
		if p := h.k.readProcs(filepath.Join(h.k.scopePath(), layout.HelpersDir, name)); len(p) != 0 {
			t.Errorf("the leaf still holds %v", p)
		}
	})
	for name, kill := range map[string]func(h *spawnHarness, op []byte) leafOutcome{
		"KILL_HELPERS of the operation": func(h *spawnHarness, op []byte) leafOutcome {
			return h.b.killHelpers(ctx, h.gen, &pb.KillHelpers{OpId: op})
		},
		"KILL_HELPERS of every operation": func(h *spawnHarness, _ []byte) leafOutcome {
			return h.b.killHelpers(ctx, h.gen, &pb.KillHelpers{})
		},
		"REMOVE_LEAF": func(h *spawnHarness, op []byte) leafOutcome {
			leaf, _ := layout.HelperLeafName(op)
			return h.b.removeLeaf(h.gen, &pb.RemoveLeaf{Kind: pb.LeafKind_LEAF_KIND_HELPER, Name: leaf})
		},
	} {
		t.Run(name+" before the claim", func(t *testing.T) {
			h := newSpawnHarness(t, nil)
			op := testOpID(91)
			info := h.reserve(op)
			if o := kill(h, op); o.status != pb.Status_OK {
				t.Fatal(o.err)
			}
			fds := h.spawnFDs()
			expectSpawn(t, "after the kill", h.b.spawn(ctx, h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_NO_RESERVATION, role.ReasonReservation)
			if h.l.starts() != 0 {
				t.Error("a workload started after the kill")
			}
		})
		t.Run(name+" after the claim", func(t *testing.T) {
			h := newSpawnHarness(t, nil)
			op := testOpID(92)
			info := h.reserve(op)
			// The launcher's verification runs after the claim and before
			// the start: the kill lands there.
			verify := h.b.o.verifyLauncher
			h.b.o.verifyLauncher = func() (*os.File, error) {
				if o := kill(h, op); o.status != pb.Status_OK {
					return nil, o.err
				}
				return verify()
			}
			fds := h.spawnFDs()
			expectSpawn(t, "killed after the claim", h.b.spawn(ctx, h.gen, op, spawnReq(op, info.GetReservationId(), len(fds)), fds), pb.Status_NO_RESERVATION, role.ReasonReservation)
			if h.l.starts() != 0 {
				t.Error("a workload started after the kill")
			}
		})
	}
}
