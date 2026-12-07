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
	"fmt"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/golden"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/report"
)

// qemuImgOutputSize is the convert requests' output size.
const qemuImgOutputSize = 64 << 20

// qemuImgFilter is the qemu-img-convert profile's compiled filter digest.
func qemuImgFilter(t *testing.T) [32]byte {
	t.Helper()
	f, err := golden.Load("qemu-img-convert-v1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := hex.DecodeString(f.SHA256)
	if err != nil || len(b) != 32 {
		t.Fatalf("golden digest %q", f.SHA256)
	}
	var s [32]byte
	copy(s[:], b)
	return s
}

// qemuImgConvertReq is a qemu-img-convert SPAWN for op.
func qemuImgConvertReq(op, id []byte, nfds int) *pb.Spawn {
	name, _ := layout.HelperLeafName(op)
	return &pb.Spawn{
		Kind: pb.LeafKind_LEAF_KIND_HELPER, Leaf: name, ReservationId: id,
		Profile: pb.Profile_PROFILE_QEMU_IMG_CONVERT, ProfileVersion: 1,
		Params: []*pb.SpawnParam{
			{Slot: 0, Value: &pb.SpawnParam_EnumValue{EnumValue: 0}},
			{Slot: 1, Value: &pb.SpawnParam_Number{Number: qemuImgOutputSize}},
		},
		FdCount: uint32(nfds), // #nosec G115 -- a test count
	}
}

// qemuImgLauncher makes the fake launcher report the qemu-img-convert
// profile and show its limits in /proc; limit, when set, changes them.
func qemuImgLauncher(t *testing.T, h *spawnHarness, uid uint32, limit func(map[profile.Resource]uint64)) {
	t.Helper()
	rec := report.Record{
		Kind: report.KindReady, Step: report.StepReport, LauncherVersion: 1, ProfileID: profile.IDQemuImgConvert,
		ProfileVersion: 1, FilterSHA256: qemuImgFilter(t), LandlockABI: 4, UID: uid, GID: uid, NFDs: 2,
	}
	lims := map[profile.Resource]uint64{profile.RlimitCPU: 3600, profile.RlimitFSIZE: qemuImgOutputSize, profile.RlimitCORE: 0,
		profile.RlimitNPROC: 64, profile.RlimitNOFILE: 32, profile.RlimitMEMLOCK: 0, profile.RlimitAS: 2 << 30}
	if limit != nil {
		limit(lims)
	}
	h.l.mu.Lock()
	h.l.records = [][]byte{encodeRecord(rec)}
	h.l.state = func(st *procState) {
		st.limits = map[string][2]string{}
		for res, v := range lims {
			st.limits[limitNames[res]] = [2]string{fmt.Sprint(v), fmt.Sprint(v)}
		}
	}
	h.l.mu.Unlock()
}

// TestSpawnQemuImgConvert: the helper spawns the qemu-img-convert profile
// (compiled into this build, not test-only) with fd 3 read-only and fd 4
// read-write carrying the slot ACL, passes the typed format and output size
// to the launcher, and samples the running workload's status and limits
// (the output size as RLIMIT_FSIZE, RLIMIT_NOFILE 32): a sampled limit
// unlike the profile's fails the readiness; fd 4 write-only is refused.
func TestSpawnQemuImgConvert(t *testing.T) {
	h := newSpawnHarness(t, nil)
	uid := h.cfg.SlotUIDs.Base
	qemuImgLauncher(t, h, uid, nil)
	op := testOpID(40)
	info := h.reserve(op)
	fds := h.spawnFDs()
	o := h.b.spawn(context.Background(), h.gen, op, qemuImgConvertReq(op, info.GetReservationId(), len(fds)), fds)
	expectSpawn(t, "qemu-img-convert", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	rd := o.started.GetReadiness()
	want := qemuImgFilter(t)
	if !slices.Equal(rd.GetFilterSha256(), want[:]) || rd.GetFilterId() != h.b.filterIDs["qemu-img-convert/1"] || !rd.GetPostExecSampled() {
		t.Errorf("readiness %v", rd)
	}
	s := h.l.lastSpec()
	wantArgv := []string{launcherArgv0, "--profile=qemu-img-convert", "--version=1", fmt.Sprintf("--uid=%d", uid),
		fmt.Sprintf("--gid=%d", uid), "--p-format=qcow2", fmt.Sprintf("--p-size=%d", qemuImgOutputSize)}
	if !slices.Equal(s.argv, wantArgv) {
		t.Errorf("argv %q, want %q", s.argv, wantArgv)
	}
	h.l.exitChild(40001, &pb.WaitResult{Exited: true})
	waitFor(t, "the reap", h.l.child(40001).wasReaped)

	// A limit in /proc unlike the profile's fails the readiness.
	h2 := newSpawnHarness(t, nil)
	qemuImgLauncher(t, h2, uid, func(l map[profile.Resource]uint64) { l[profile.RlimitNOFILE] = 64 })
	op = testOpID(41)
	info = h2.reserve(op)
	fds = h2.spawnFDs()
	expectSpawn(t, "a sampled limit unlike the profile's",
		h2.b.spawn(context.Background(), h2.gen, op, qemuImgConvertReq(op, info.GetReservationId(), len(fds)), fds),
		pb.Status_READINESS_FAILED, role.ReasonReadiness)

	// fd 4 must be read-write: qemu's raw driver reopens a writable image
	// O_RDWR.
	op = testOpID(42)
	info = h.reserve(op)
	h.aclFor(info.GetSlotUid())
	fds = h.spawnFDs(unix.O_RDONLY, unix.O_WRONLY)
	expectSpawn(t, "output write-only",
		h.b.spawn(context.Background(), h.gen, op, qemuImgConvertReq(op, info.GetReservationId(), len(fds)), fds),
		pb.Status_BAD_REQUEST, role.ReasonFDMap)
}
