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

package fsx

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestACLCodecRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		acl  ACL
	}{
		{"disk", ModelAFileACL(4242, PermR|PermW)},
		{"seed", ModelAFileACL(4242, PermR)},
		{"dir", ModelADirACL(7)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := EncodeACL(tt.acl)
			require.Equal(t, 4+5*8, len(raw))
			assert.Equal(t, uint32(2), binary.LittleEndian.Uint32(raw))
			got, err := DecodeACL(raw)
			require.NoError(t, err)
			assert.True(t, got.Equal(tt.acl))
			require.NoError(t, tt.acl.validate())
		})
	}
}

func TestACLEncodeIsCanonicalOrderAndUndefinedIDs(t *testing.T) {
	// Input order is scrambled; the xattr must be sorted by tag.
	a := ACL{
		{Tag: TagOther},
		{Tag: TagMask, Perm: PermR},
		{Tag: TagUser, Perm: PermR, ID: 9},
		{Tag: TagGroupObj},
		{Tag: TagUserObj, Perm: PermR | PermW},
	}
	raw := EncodeACL(a)
	var tags []ACLTag
	for i := 0; i < 5; i++ {
		o := 4 + i*8
		tags = append(tags, ACLTag(binary.LittleEndian.Uint16(raw[o:])))
		id := binary.LittleEndian.Uint32(raw[o+4:])
		if tags[i] == TagUser {
			assert.Equal(t, uint32(9), id)
		} else {
			assert.Equal(t, uint32(0xFFFFFFFF), id)
		}
	}
	assert.Equal(t, []ACLTag{TagUserObj, TagUser, TagGroupObj, TagMask, TagOther}, tags)
}

func TestACLDecodeRejects(t *testing.T) {
	good := EncodeACL(ModelAFileACL(1, PermR))
	badVersion := append([]byte(nil), good...)
	binary.LittleEndian.PutUint32(badVersion, 1)
	badTag := append([]byte(nil), good...)
	binary.LittleEndian.PutUint16(badTag[4:], 0x40)
	tests := []struct {
		name string
		in   []byte
	}{
		{"empty", nil},
		{"short", []byte{2, 0}},
		{"ragged", good[:len(good)-3]},
		{"version", badVersion},
		{"tag", badTag},
		{"oversized", make([]byte, 4+33*8)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeACL(tt.in)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrACLMalformed)
		})
	}
}

func TestACLValidateShape(t *testing.T) {
	good := ModelAFileACL(5, PermR|PermW)
	tests := []struct {
		name string
		acl  ACL
		ok   bool
	}{
		{"good", good, true},
		{"no mask", ACL{good[0], good[1], good[2], good[4]}, false},
		{"two users", append(append(ACL(nil), good...), ACLEntry{Tag: TagUser, Perm: PermR, ID: 6}), false},
		{"no named user", ACL{good[0], good[2], good[3], good[4]}, false},
		{"group entry", append(append(ACL(nil), good...), ACLEntry{Tag: TagGroup, ID: 3}), false},
		{"perm out of range", ACL{good[0], {Tag: TagUser, Perm: 9, ID: 5}, good[2], good[3], good[4]}, false},
		{"id on mask", ACL{good[0], good[1], good[2], {Tag: TagMask, Perm: 6, ID: 1}, good[4]}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.acl.validate()
			if tt.ok {
				require.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, ErrACLMalformed)
		})
	}
}

func TestACLEqualDetectsEveryDifference(t *testing.T) {
	base := ModelAFileACL(5, PermR|PermW)
	assert.True(t, base.Equal(base.Canonical()))
	assert.False(t, base.Equal(ModelAFileACL(6, PermR|PermW)), "wrong uid")
	assert.False(t, base.Equal(ModelAFileACL(5, PermR)), "wrong perms and mask")
	mask := append(ACL(nil), base...)
	mask[3].Perm = PermR
	assert.False(t, base.Equal(mask), "wrong mask")
	assert.False(t, base.Equal(append(append(ACL(nil), base...), ACLEntry{Tag: TagGroup, ID: 1})), "extra entry")
	assert.Contains(t, base.String(), "user:5:rw-")
}

func TestBindingLockOffset(t *testing.T) {
	id := make([]byte, 16)
	for i := range id {
		id[i] = byte(i + 1)
	}
	off, err := BindingLockOffset("vm-1", id)
	require.NoError(t, err)
	sum := sha256.Sum256(append([]byte("vm-1"), id...))
	assert.Equal(t, int64(binary.BigEndian.Uint64(sum[:8])>>4), off)
	assert.GreaterOrEqual(t, off, int64(0))
	assert.Less(t, off, int64(1)<<60, "60 bits")

	other, err := BindingLockOffset("vm-2", id)
	require.NoError(t, err)
	assert.NotEqual(t, off, other)

	_, err = BindingLockOffset("vm-1", id[:15])
	require.Error(t, err)
}

func TestSortDedupeOffsets(t *testing.T) {
	in := []int64{9, 3, 9, 1, 3, 3}
	assert.Equal(t, []int64{1, 3, 9}, SortDedupeOffsets(in))
	assert.Equal(t, []int64{9, 3, 9, 1, 3, 3}, in, "input untouched")
	assert.Empty(t, SortDedupeOffsets(nil))
}

func TestSemaphoreBoundsHolders(t *testing.T) {
	s := NewSemaphore(2)
	ctx := context.Background()
	require.NoError(t, s.Acquire(ctx))
	require.NoError(t, s.Acquire(ctx))
	assert.Equal(t, 2, s.InUse())

	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	err := s.Acquire(short)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded))

	var wg sync.WaitGroup
	wg.Add(1)
	got := make(chan struct{})
	go func() {
		defer wg.Done()
		if s.Acquire(ctx) == nil {
			close(got)
		}
	}()
	select {
	case <-got:
		t.Fatal("acquired a slot beyond the bound")
	case <-time.After(30 * time.Millisecond):
	}
	s.Release()
	wg.Wait()
	assert.Equal(t, 2, s.InUse())
	s.Release()
	s.Release()
	s.Release() // an extra release is ignored
	assert.Equal(t, 0, s.InUse())
}

func TestLatchKeepsFirstFault(t *testing.T) {
	l := NewLatch(nil)
	require.NoError(t, l.Check())
	first := l.Record("fsync", "disk", errors.New("first"))
	second := l.Record("fsync-dir", "dir", errors.New("second"))
	assert.Same(t, first, second)
	err := l.Check()
	require.ErrorIs(t, err, ErrFaulted)
	assert.Contains(t, err.Error(), "first")
	assert.Nil(t, NewLatch(nil).Record("x", "y", nil))
	assert.NotNil(t, NewLatch(&Fault{Op: "restored"}).Fault())
}
