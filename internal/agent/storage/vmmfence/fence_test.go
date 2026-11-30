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

package vmmfence

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDevServesOnlyTheDevExecutor(t *testing.T) {
	for _, name := range []string{"", "fake", "none", "cloudhypervisor"} {
		_, err := NewDev(name)
		assert.Error(t, err, name)
	}
	f, err := NewDev(DevExecutor)
	require.NoError(t, err)
	ok, err := f.Absent(context.Background(), "vm-a")
	require.NoError(t, err)
	assert.True(t, ok)
	require.NoError(t, f.KillAndWait(context.Background(), "vm-a"))
	require.NoError(t, f.KillHelpers(context.Background(), nil))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = f.Absent(ctx, "vm-a")
	assert.ErrorIs(t, err, ErrUnknown, "a cancelled probe is unknown, never absent")
	assert.ErrorIs(t, f.KillAndWait(ctx, "vm-a"), ErrUnknown)
}

func TestUnknownNeverReportsAbsent(t *testing.T) {
	var f Fence = Unknown{}
	ok, err := f.Absent(context.Background(), "vm-a")
	assert.False(t, ok)
	assert.ErrorIs(t, err, ErrUnknown)
	assert.ErrorIs(t, f.KillAndWait(context.Background(), "vm-a"), ErrUnknown)
	assert.NoError(t, f.KillHelpers(context.Background(), nil))
}
