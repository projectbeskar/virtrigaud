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

package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// A manager that holds every fencing Provider because neither the Lease nor
// the custody tells the install's generation creates the Lease without a
// generation, so the next start holds again; without the hold the Lease
// carries the generation and the next start runs at it.
func TestHoldAllSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		omit     bool
		wantHold bool
		wantGen  uint64
	}{
		{name: "held start", omit: true, wantHold: true, wantGen: 1},
		{name: "ordinary start", omit: false, wantHold: false, wantGen: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := k8sfake.NewClientset()
			lock, err := fencing.NewLeaseLock(fencing.LeaseLockConfig{Client: cs.CoordinationV1(), Namespace: "ns",
				Identity: "first", Generation: 1, OmitGeneration: tc.omit, LeaseDuration: fencing.LeaseDuration})
			require.NoError(t, err)
			require.NoError(t, lock.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "first"}))

			read := func() (uint64, bool, error) { return leaseGenerationFrom(ctx, cs.CoordinationV1(), "ns") }
			s := &fakeGenSigner{held: []uint64{1, 2}}
			g, hold, err := decideStartGeneration(ctx, read, s, 2, time.Millisecond)
			require.NoError(t, err)
			assert.Equal(t, tc.wantHold, hold)
			assert.Equal(t, tc.wantGen, g)
		})
	}
}
