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

package opstore

import (
	"context"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// TestBusyReleased: a VM's busy mark is taken for released only from the
// tombstone of the operation it names, and only when that tombstone is a
// dirty failure on a step definitely not performed (a mark an agent from
// before that rule kept). An operation without a tombstone (not over), a
// dirty failure in doubt, and a terminal operation that still marks its VM
// busy (an inconsistency) all hold.
func TestBusyReleased(t *testing.T) {
	ctx := context.Background()
	j, err := journal.Open(ctx, journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(), Buckets: buckets()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if err := j.EstablishContinuity(ctx); err != nil {
		t.Fatal(err)
	}
	enrolment := make([]byte, idLen)
	for i, tc := range []struct {
		name      string
		tombstone *pb.Tombstone
		want      bool
	}{
		{name: "no tombstone"},
		{name: "dirty not performed", tombstone: &pb.Tombstone{State: StateFailedDirty, Reason: ReasonNotPerformed, Irrev: true}, want: true},
		{name: "dirty in doubt", tombstone: &pb.Tombstone{State: StateFailedDirty, Reason: ReasonEffectError, Irrev: true}},
		{name: "dirty goal not observed", tombstone: &pb.Tombstone{State: StateFailedDirty, Reason: ReasonGoalNotObserved, Irrev: true}},
		{name: "completed but marked busy", tombstone: &pb.Tombstone{State: StateCompleted}},
		{name: "clean failure but marked busy", tombstone: &pb.Tombstone{State: StateFailedClean, Reason: ReasonNotPerformed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := make([]byte, idLen)
			op[0] = byte(i + 1)
			vm := &pb.VMRecord{VmUid: "vm", BusyOpId: op, BusyEnrolmentId: enrolment}
			if tc.tombstone != nil {
				tc.tombstone.Identity = &pb.OpIdentity{EnrolmentId: enrolment, OpId: op, VmUid: "vm"}
				if _, err := j.Update(ctx, func(tx *journal.Tx) error {
					return put(tx, bucketTombstones, opKey(enrolment, op), tc.tombstone)
				}); err != nil {
					t.Fatal(err)
				}
			}
			var got bool
			if err := j.View(ctx, func(tx *journal.Tx) error {
				var err error
				got, err = busyReleased(tx, vm)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("released %v, want %v", got, tc.want)
			}
		})
	}
}
