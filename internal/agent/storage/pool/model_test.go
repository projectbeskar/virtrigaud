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

package pool

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// The epoch concurrency model: three binding operations on one pool, each a
// marker bump (re-read, rename, pool-root fsync) followed by its terminal
// commit, in every interleaving, with a crash after every step (and, when a
// rename is not yet fsynced, with that rename surviving or lost) and an
// fsync fault at every pool-root fsync. The start-up decision is the real
// table (Decide); the bump's re-read is the real comparison (sameWriter);
// the fault commit is the real absorbing rule (unconfirmed).
//
// With the pool mutex (one operation's bump and commit at a time), no
// interleaving ever reaches MARKER_INVALID, JOURNAL_LOST or POOL_ROLLED_BACK
// or latches MARKER_CHANGED without a real rollback or change; a crash after
// the rename and before the commit always repairs forward, and the repair's
// commit makes the next start consistent; a pool restored to any earlier
// marker is POOL_ROLLED_BACK. Without the mutex (positive control), the
// model reaches the state the mutex exists for.

const modelOps = 3

type mStep int

const (
	stRead mStep = iota
	stRename
	stFsync
	stCommit
	stEnd
)

type mState struct {
	durable  *Marker
	volatile *Marker
	rec      *pb.StoragePool
	done     [modelOps]bool
	epoch    [modelOps]uint64
	pc       [modelOps]mStep
	latched  bool
	faulted  bool
	history  []*Marker
}

func (s *mState) clone() *mState {
	c := *s
	c.rec = proto.Clone(s.rec).(*pb.StoragePool)
	c.history = append([]*Marker(nil), s.history...)
	return &c
}

func (s *mState) visible() *Marker {
	if s.volatile != nil {
		return s.volatile
	}
	return s.durable
}

var modelEnrol = bytes.Repeat([]byte{7}, 16)

func modelOpID(i int) []byte { return bytes.Repeat([]byte{byte(i + 1)}, 16) }

func modelMarker(i int, e uint64) *Marker {
	m := testMarker()
	m.Epoch, m.EnrolmentID, m.OpID, m.Step, m.JournalSeq = e, modelEnrol, modelOpID(i), 1, uint64(100+i)
	return m
}

func (s *mState) lookup(ref opstore.OpRef, step uint16) (*pb.StorageOp, bool, error) {
	for i := range modelOps {
		if bytes.Equal(ref.OpID, modelOpID(i)) && bytes.Equal(ref.EnrolmentID, modelEnrol) && step == 1 {
			sub := pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED
			if s.done[i] {
				sub = pb.StorageSubStep_STORAGE_SUB_STEP_DONE
			}
			return &pb.StorageOp{Pool: "pool-a", SubStep: sub, LastSeq: uint64(100 + i)}, true, nil
		}
	}
	return nil, false, nil
}

// step advances operation i by one step; fault makes its pool-root fsync
// fail. It reports false when the step cannot run.
func (s *mState) step(i int, fault bool) bool {
	if s.latched && s.pc[i] == stRead {
		return false
	}
	switch s.pc[i] {
	case stRead:
		if !s.visible().sameWriter(s.rec.GetLastMarker()) {
			s.latched = true // MARKER_CHANGED: nothing is written
			s.pc[i] = stEnd
			return true
		}
		s.epoch[i] = s.rec.GetEpochHw() + 1
	case stRename:
		s.volatile = modelMarker(i, s.epoch[i])
	case stFsync:
		if fault {
			mk := modelMarker(i, s.epoch[i])
			s.rec.EpochHw, s.rec.LastMarker = s.epoch[i], unconfirmed(mk, s.rec.GetLastMarker())
			s.rec.Fault = &pb.StorageFault{Kind: pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR}
			s.latched, s.faulted = true, true
			s.pc[i] = stEnd
			return true
		}
		s.durable, s.volatile = s.visible(), nil
		s.history = append(s.history, s.durable)
	case stCommit:
		s.rec.EpochHw, s.rec.LastMarker = s.epoch[i], modelMarker(i, s.epoch[i]).record()
		s.done[i] = true
	case stEnd:
		return false
	}
	s.pc[i]++
	return true
}

type modelResult struct {
	bad       []string
	repairs   int
	crashes   int
	rollbacks int
}

// startUps evaluates every start-up after a crash in state s.
func (s *mState) startUps(t *testing.T, r *modelResult, check bool) {
	disks := []*Marker{s.durable}
	if s.volatile != nil {
		disks = append(disks, s.volatile)
	}
	for _, d := range disks {
		r.crashes++
		dec, err := Decide("pool-a", d, s.rec, s.lookup)
		require.NoError(t, err)
		switch dec.Row {
		case RowConsistent, RowRenameLost:
		case RowRepairForward:
			r.repairs++
			if check {
				// The repair's first commit absorbs the marker; the next
				// start is consistent.
				rec := proto.Clone(s.rec).(*pb.StoragePool)
				rec.EpochHw, rec.LastMarker = d.Epoch, d.record()
				next, err := Decide("pool-a", d, rec, s.lookup)
				require.NoError(t, err)
				require.Equal(t, RowConsistent, next.Row)
			}
		default:
			r.bad = append(r.bad, string(dec.Reason))
		}
		if check {
			// A crash after the rename reached the disk and before the commit
			// repairs forward.
			for i := range modelOps {
				if s.pc[i] >= stFsync && s.pc[i] <= stCommit && !s.done[i] && !s.faulted && d.Epoch == s.epoch[i] && bytes.Equal(d.OpID, modelOpID(i)) {
					require.Equal(t, RowRepairForward, dec.Row, "a crash between the bump and the commit of op %d", i)
				}
			}
		}
	}
	if check && s.volatile == nil && !s.faulted {
		for _, old := range s.history {
			if old.Epoch < s.rec.GetEpochHw() {
				dec, err := Decide("pool-a", old, s.rec, s.lookup)
				require.NoError(t, err)
				require.Equal(t, RowRolledBack, dec.Row, "a pool restored to epoch %d", old.Epoch)
				r.rollbacks++
			}
		}
	}
}

func runModel(t *testing.T, mutex bool, check bool) modelResult {
	var r modelResult
	first := testMarker()
	first.Epoch, first.EnrolmentID, first.OpID, first.Step, first.JournalSeq = 1, nil, nil, 0, 0
	root := &mState{durable: first, rec: &pb.StoragePool{EpochHw: 1, LastMarker: first.record()}, history: []*Marker{first}}
	var walk func(s *mState)
	walk = func(s *mState) {
		s.startUps(t, &r, check)
		if check && s.latched && !s.faulted {
			r.bad = append(r.bad, "MARKER_CHANGED latched")
		}
		inSection := -1
		for i := range modelOps {
			if s.pc[i] > stRead && s.pc[i] < stEnd {
				inSection = i
			}
		}
		for i := range modelOps {
			if mutex && inSection >= 0 && inSection != i {
				continue
			}
			faults := []bool{false}
			if s.pc[i] == stFsync {
				faults = append(faults, true)
			}
			for _, f := range faults {
				c := s.clone()
				if c.step(i, f) {
					walk(c)
				}
			}
		}
	}
	walk(root)
	return r
}

func TestEpochConcurrencyModel(t *testing.T) {
	r := runModel(t, true, true)
	require.Empty(t, r.bad, "with the pool mutex, no false alarm in any interleaving")
	require.Positive(t, r.repairs, "crashes between a bump and its commit occur and repair forward")
	require.Positive(t, r.rollbacks, "real rollbacks are detected")
	t.Logf("with the mutex: %d start-ups, %d repaired forward, %d rollbacks detected", r.crashes, r.repairs, r.rollbacks)

	ctrl := runModel(t, false, false)
	require.NotEmpty(t, ctrl.bad, "positive control: without the pool mutex the model reaches a false MARKER_INVALID, JOURNAL_LOST or POOL_ROLLED_BACK")
	t.Logf("without the mutex: %d false alarms over %d start-ups", len(ctrl.bad), ctrl.crashes)
}
