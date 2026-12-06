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

package binding

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// labelCall is one call of a recording labeler.
type labelCall struct {
	verify bool
	at     fsx.Location
	key    label.Key
}

// recLabeler records its calls and accepts every label.
type recLabeler struct {
	mu    sync.Mutex
	calls []labelCall
}

func (r *recLabeler) Apply(_ context.Context, _ *fsx.File, at fsx.Location, k label.Key) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, labelCall{at: at, key: k})
	return nil
}

func (r *recLabeler) Verify(_ *fsx.File, k label.Key) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, labelCall{verify: true, key: k})
	return nil
}

// TestCreateLabelsWithStructuredKeys: the binding layer hands the labeler
// a structured key, never a string: the staging directory gets the VM
// directory type and each file the VM image type, each with its location
// on the pool (pool name and path below the pool root) so a helper can
// open it itself; verification checks the image type.
func TestCreateLabelsWithStructuredKeys(t *testing.T) {
	x := newBx(t)
	lb := &recLabeler{}
	x.o.Labeler = lb
	x.o.LabelFor = func(vm string, uid uint32) (label.Key, bool) {
		return label.Key{Type: label.TypeVMDir, C1: 7, C2: 8}, vm != "" // the type is the caller's
	}
	x.open()
	s := x.spec(64 << 10)
	ref := x.mustCreate(s)
	name := stagingName(s.VMUID, s.BindingID, ref.OpID)

	lb.mu.Lock()
	applied := append([]labelCall(nil), lb.calls...)
	lb.calls = nil
	lb.mu.Unlock()
	want := map[string]label.Type{
		"staging/" + name:                         label.TypeVMDir,
		"staging/" + name + "/disk.raw.part":      label.TypeVMImage,
		"staging/" + name + "/data-data.raw.part": label.TypeVMImage,
		"staging/" + name + "/data-logs.raw.part": label.TypeVMImage,
		"staging/" + name + "/seed.iso.part":      label.TypeVMImage,
	}
	got := map[string]label.Type{}
	for _, c := range applied {
		require.False(t, c.verify)
		assert.Equal(t, s.Pool, c.at.Pool)
		assert.Equal(t, uint16(7), c.key.C1)
		assert.Equal(t, uint16(8), c.key.C2)
		got[c.at.Rel] = c.key.Type
	}
	assert.Equal(t, want, got)

	_, err := x.m.Verify(context.Background(), s.VMUID, s.BindingID)
	require.NoError(t, err)
	lb.mu.Lock()
	defer lb.mu.Unlock()
	require.NotEmpty(t, lb.calls)
	for _, c := range lb.calls {
		assert.True(t, c.verify)
		assert.Equal(t, label.TypeVMImage, c.key.Type)
	}
}
