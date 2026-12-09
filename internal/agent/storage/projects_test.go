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

package storage_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

var testCreateOp = &pb.StorageOpRef{EnrolmentId: make([]byte, 16), OpId: make([]byte, 16)}

func projectOf(vm string, b []byte) *pb.StorageProject {
	return &pb.StorageProject{Pool: "p1", VmUid: vm, BindingId: b, CreateOp: testCreateOp}
}

func TestProjects_AllocateLowestFreeReleaseAndReuse(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	r := storage.ProjectRange{Base: 100, Count: 3}
	b1, b2, b3, b4 := rid(), rid(), rid(), rid()
	alloc := func(vm string, b []byte) (uint32, error) {
		var id uint32
		_, err := f.j.Update(ctx, func(tx *journal.Tx) error {
			var err error
			id, err = storage.AllocateProject(tx, r, projectOf(vm, b))
			return err
		})
		return id, err
	}
	id1, err := alloc("vm-a", b1)
	require.NoError(t, err)
	id2, err := alloc("vm-b", b2)
	require.NoError(t, err)
	id3, err := alloc("vm-c", b3)
	require.NoError(t, err)
	assert.Equal(t, []uint32{100, 101, 102}, []uint32{id1, id2, id3})

	// The same binding keeps its id.
	again, err := alloc("vm-b", b2)
	require.NoError(t, err)
	assert.EqualValues(t, 101, again)

	// Another create of the same binding is refused.
	_, err = f.j.Update(ctx, func(tx *journal.Tx) error {
		other := projectOf("vm-b", b2)
		other.CreateOp = &pb.StorageOpRef{EnrolmentId: rid(), OpId: rid()}
		_, err := storage.AllocateProject(tx, r, other)
		return err
	})
	assert.ErrorIs(t, err, storage.ErrProjectHeld)

	// The range is exhausted.
	_, err = alloc("vm-d", b4)
	assert.ErrorIs(t, err, storage.ErrNoProjectID)

	// A released id is the lowest free one again.
	_, err = f.j.Update(ctx, func(tx *journal.Tx) error { return storage.ReleaseProject(tx, 101) })
	require.NoError(t, err)
	id4, err := alloc("vm-d", b4)
	require.NoError(t, err)
	assert.EqualValues(t, 101, id4)

	require.NoError(t, f.j.View(ctx, func(tx *journal.Tx) error {
		id, p, ok, err := storage.ProjectOfBinding(tx, "vm-d", b4)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.EqualValues(t, 101, id)
		assert.Equal(t, "vm-d", p.GetVmUid())
		_, _, ok, err = storage.ProjectOfBinding(tx, "vm-b", b2)
		require.NoError(t, err)
		assert.False(t, ok, "the released binding holds no id")
		return nil
	}))
}

func TestProjects_RefusesMalformed(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	_, err := f.j.Update(ctx, func(tx *journal.Tx) error {
		_, err := storage.AllocateProject(tx, storage.ProjectRange{}, projectOf("vm-a", rid()))
		return err
	})
	assert.ErrorIs(t, err, storage.ErrInvalidRecord)
	_, err = f.j.Update(ctx, func(tx *journal.Tx) error {
		return storage.PutProject(tx, 0, projectOf("vm-a", rid()))
	})
	assert.ErrorIs(t, err, storage.ErrInvalidRecord)
	_, err = f.j.Update(ctx, func(tx *journal.Tx) error {
		return storage.PutProject(tx, 5, &pb.StorageProject{Pool: "p1", VmUid: "vm-a"})
	})
	assert.ErrorIs(t, err, storage.ErrInvalidRecord)

	assert.False(t, storage.ProjectRange{Base: 0, Count: 4}.Valid())
	assert.False(t, storage.ProjectRange{Base: 1<<32 - 2, Count: 4}.Valid())
	assert.True(t, storage.ProjectRange{Base: 1<<32 - 4, Count: 4}.Valid())
	assert.True(t, storage.ProjectRange{Base: 10, Count: 2}.Contains(11))
	assert.False(t, storage.ProjectRange{Base: 10, Count: 2}.Contains(12))
}
