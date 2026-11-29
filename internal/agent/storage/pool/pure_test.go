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
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

const sampleMountInfo = `30 1 252:0 / / rw,relatime shared:1 - ext4 /dev/mapper/vg-root rw
36 30 8:17 / /srv/pool\040a rw,relatime shared:9 master:2 - xfs /dev/sdb1 rw,attr2,inode64,prjquota
37 30 8:17 /sub /mnt/bind rw,relatime - xfs /dev/sdb1 rw,attr2
38 30 0:40 / /srv/pool\040a rw,relatime - tmpfs tmpfs rw
`

func TestParseMountInfo(t *testing.T) {
	ms, err := ParseMountInfo(strings.NewReader(sampleMountInfo))
	require.NoError(t, err)
	require.Len(t, ms, 4)
	m := ms[1]
	assert.Equal(t, "/srv/pool a", m.MountPoint, "octal escapes are undone")
	assert.Equal(t, uint32(8), m.Major)
	assert.Equal(t, uint32(17), m.Minor)
	assert.Equal(t, "xfs", m.FSType)
	assert.Equal(t, "8:17", m.DevKey())
	assert.True(t, m.HasSuperOption("prjquota"))
	assert.False(t, ms[2].HasSuperOption("prjquota"))
	assert.Equal(t, "/sub", ms[2].Root)

	top, ok := FindMount(ms, "/srv/pool a")
	require.True(t, ok)
	assert.Equal(t, "tmpfs", top.FSType, "the last mount stacked on a path is the visible one")
	_, ok = FindMount(ms, "/srv")
	assert.False(t, ok)

	for _, bad := range []string{"1 2 3", "x 30 8:1 / /a rw - xfs /d rw", "1 30 8 / /a rw - xfs /d rw", "1 30 8:1 / /a\\04 rw - xfs /d rw",
		"1 30 8:1 / /a rw xfs /d rw x y z"} {
		_, err := ParseMountInfo(strings.NewReader(bad + "\n"))
		assert.Error(t, err, bad)
	}
}

// Project quotas count only when enforced: XFS pqnoenforce accounts without
// enforcing (guard pool-quota-enforced).
func TestQuotaEnforced(t *testing.T) {
	m := func(opts ...string) Mount { return Mount{SuperOptions: opts} }
	assert.True(t, quotaEnforced(m("rw", "prjquota")))
	assert.True(t, quotaEnforced(m("rw", "pquota")))
	assert.False(t, quotaEnforced(m("rw", "pqnoenforce")))
	assert.False(t, quotaEnforced(m("rw", "prjquota", "pqnoenforce")), "accounting only is not enforcement")
	assert.False(t, quotaEnforced(m("rw", "usrquota")))
}

func testMarker() *Marker {
	return &Marker{PoolUUID: strings.Repeat("ab", 16), PoolName: "pool-a", HostID: "host-1", FSType: "xfs",
		FSUUID: "4a6ae911-9ea9-4c80-9368-151307c6d8f5", Device: Device{Kind: "dm-uuid", ID: "LVM-abc"},
		Epoch: 7, EnrolmentID: bytes.Repeat([]byte{1}, 16), OpID: bytes.Repeat([]byte{2}, 16), Step: 3, JournalSeq: 42}
}

func TestMarkerRoundTripAndCanonicalForm(t *testing.T) {
	m := testMarker()
	b, err := EncodeMarker(m)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"epoch":"7"`, "integers are decimal strings")
	assert.Contains(t, string(b), `"journal_seq":"42"`)
	assert.True(t, strings.HasPrefix(string(b), `{"v":1,"pool_uuid":`))
	got, err := DecodeMarker(b)
	require.NoError(t, err)
	assert.Equal(t, m, got)
	again, err := EncodeMarker(got)
	require.NoError(t, err)
	assert.Equal(t, b, again, "deterministic encoding")

	adm := testMarker()
	adm.EnrolmentID, adm.OpID, adm.Step, adm.JournalSeq = nil, nil, 0, 0
	b, err = EncodeMarker(adm)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"enrolment_id":"`+hex.EncodeToString(zeroEnrolment)+`","op_id":""`)
	got, err = DecodeMarker(b)
	require.NoError(t, err)
	assert.True(t, got.sameWriter(&pb.StorageMarker{Epoch: 7}), "an administration marker matches a record with an empty writer")
}

// A marker whose seal or canonical form does not verify is refused (guard
// pool-marker-seal).
func TestMarkerSealRefusesCorruption(t *testing.T) {
	b, err := EncodeMarker(testMarker())
	require.NoError(t, err)
	flipped := bytes.Replace(b, []byte(`"epoch":"7"`), []byte(`"epoch":"8"`), 1)
	_, err = DecodeMarker(flipped)
	require.ErrorIs(t, err, ErrMarker, "a changed field breaks the seal")
	spaced := bytes.Replace(b, []byte(`"v":1,`), []byte(`"v": 1,`), 1)
	_, err = DecodeMarker(spaced)
	require.ErrorIs(t, err, ErrMarker, "a non-canonical form is refused")
	zero := bytes.Replace(b, []byte(`"epoch":"7"`), []byte(`"epoch":"07"`), 1)
	_, err = DecodeMarker(zero)
	require.ErrorIs(t, err, ErrMarker)

	for _, bad := range [][]byte{nil, []byte("{}"), append(b, ' '), bytes.Replace(b, []byte(`{"v":1,`), []byte(`{"v":1,"x":1,`), 1),
		bytes.Repeat([]byte{' '}, MaxMarkerSize+1)} {
		_, err := DecodeMarker(bad)
		assert.ErrorIs(t, err, ErrMarker)
	}
	for _, edit := range []func(*Marker){
		func(m *Marker) { m.PoolUUID = "x" }, func(m *Marker) { m.FSType = "btrfs" }, func(m *Marker) { m.Epoch = 0 },
		func(m *Marker) { m.HostID = "" }, func(m *Marker) { m.OpID = []byte{1} }, func(m *Marker) { m.PoolName = "Bad_Name" },
		func(m *Marker) { m.Device = Device{} },
	} {
		m := testMarker()
		edit(m)
		_, err := EncodeMarker(m)
		assert.ErrorIs(t, err, ErrMarker)
	}
}

func FuzzDecodeMarker(f *testing.F) {
	b, err := EncodeMarker(testMarker())
	require.NoError(f, err)
	f.Add(b)
	f.Add([]byte(`{"v":1}`))
	f.Fuzz(func(t *testing.T, in []byte) {
		m, err := DecodeMarker(in)
		if err != nil {
			return
		}
		out, err := EncodeMarker(m)
		require.NoError(t, err)
		require.Equal(t, in, out, "a marker that decodes is canonical")
	})
}

// opsTable is an OpLookup over a map.
type opsTable map[string]*pb.StorageOp

func (o opsTable) key(ref opstore.OpRef, step uint16) string {
	return hex.EncodeToString(ref.EnrolmentID) + hex.EncodeToString(ref.OpID) + string(rune(step))
}

func (o opsTable) lookup(ref opstore.OpRef, step uint16) (*pb.StorageOp, bool, error) {
	op, ok := o[o.key(ref, step)]
	return op, ok, nil
}

// Every row of the start-up epoch table (it is total).
func TestDecideEveryRow(t *testing.T) {
	mk := testMarker() // epoch 7, writer (1.., 2.., 3)
	same := mk.record()
	other := mk.record()
	other.OpId = bytes.Repeat([]byte{9}, 16)
	prev := &pb.StorageMarker{Epoch: 7, EnrolmentId: zeroEnrolment}
	ops := opsTable{}
	ref := opstore.OpRef{EnrolmentID: mk.EnrolmentID, OpID: mk.OpID}
	unfinished := &pb.StorageOp{Pool: "pool-a", SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED, LastSeq: 42}

	cases := []struct {
		name   string
		rec    *pb.StoragePool
		ops    opsTable
		row    Row
		reason Reason
		recon  bool
	}{
		{"consistent", &pb.StoragePool{EpochHw: 7, LastMarker: same}, nil, RowConsistent, ReasonReady, false},
		{"reconciled after a lost rename", &pb.StoragePool{EpochHw: 8, LastMarker: same}, nil, RowConsistent, ReasonReady, false},
		{"same epoch, other writer", &pb.StoragePool{EpochHw: 7, LastMarker: other}, nil, RowSameEpochOther, ReasonMarkerInvalid, false},
		{"rename lost, fault latched", &pb.StoragePool{EpochHw: 8, LastMarker: &pb.StorageMarker{Epoch: 8, Previous: same, RenameUnconfirmed: true},
			Fault: &pb.StorageFault{Kind: pb.StorageFaultKind_STORAGE_FAULT_KIND_FSYNC_ERROR}}, nil, RowRenameLost, ReasonFsyncFault, false},
		{"rename lost, fault acknowledged", &pb.StoragePool{EpochHw: 8, LastMarker: &pb.StorageMarker{Epoch: 8, Previous: same, RenameUnconfirmed: true}},
			nil, RowRenameLost, ReasonFsyncFault, true},
		{"one behind without the unconfirmed rename", &pb.StoragePool{EpochHw: 8, LastMarker: &pb.StorageMarker{Epoch: 8, Previous: same}},
			nil, RowRolledBack, ReasonPoolRolledBack, false},
		{"one behind, another previous", &pb.StoragePool{EpochHw: 8, LastMarker: &pb.StorageMarker{Epoch: 8, Previous: prev, RenameUnconfirmed: true}},
			nil, RowRolledBack, ReasonPoolRolledBack, false},
		{"repair forward", &pb.StoragePool{EpochHw: 6}, opsTable{ops.key(ref, 3): unfinished}, RowRepairForward, ReasonRecovering, false},
		{"one ahead, operation finished", &pb.StoragePool{EpochHw: 6},
			opsTable{ops.key(ref, 3): {Pool: "pool-a", SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_DONE, LastSeq: 42}}, RowNextUnexplained, ReasonJournalLost, false},
		{"one ahead, another record", &pb.StoragePool{EpochHw: 6},
			opsTable{ops.key(ref, 3): {Pool: "pool-a", SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED, LastSeq: 41}}, RowNextUnexplained, ReasonJournalLost, false},
		{"one ahead, another pool", &pb.StoragePool{EpochHw: 6},
			opsTable{ops.key(ref, 3): {Pool: "pool-b", SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_PUBLISHED, LastSeq: 42}}, RowNextUnexplained, ReasonJournalLost, false},
		{"one ahead, no operation", &pb.StoragePool{EpochHw: 6}, nil, RowNextUnexplained, ReasonJournalLost, false},
		{"behind", &pb.StoragePool{EpochHw: 9, LastMarker: &pb.StorageMarker{Epoch: 9}}, nil, RowRolledBack, ReasonPoolRolledBack, false},
		{"ahead", &pb.StoragePool{EpochHw: 5}, nil, RowAhead, ReasonJournalLost, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.ops == nil {
				c.ops = opsTable{}
			}
			d, err := Decide("pool-a", mk, c.rec, c.ops.lookup)
			require.NoError(t, err)
			assert.Equal(t, c.row, d.Row)
			assert.Equal(t, c.reason, d.Reason)
			assert.Equal(t, c.recon, d.Reconcile)
			if c.row == RowRepairForward {
				require.NotNil(t, d.Repair)
				assert.Equal(t, uint16(3), d.Repair.Step)
				assert.Equal(t, mk.OpID, d.Repair.Ref.OpID)
			}
		})
	}
}
