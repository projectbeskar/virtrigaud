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

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// positionFencing is the fake authority that also judges host positions
// with a fixed verdict and records what it was asked.
type positionFencing struct {
	*fakeFencingAuthority
	verdict fencing.HostPositionVerdict
	asked   []fencing.LogPosition
	heads   []fencing.LogPosition
	grants  [][]byte
}

func (p *positionFencing) ReportHostPosition(_, _ string, head, claimed fencing.LogPosition, grant []byte) fencing.HostPositionVerdict {
	p.heads, p.asked, p.grants = append(p.heads, head), append(p.asked, claimed), append(p.grants, grant)
	return p.verdict
}

// TestFencingManager_HostPositionJudged: the activation driver hands the
// position a host reports, with the grant that set it, to the authority
// against the term's log head. A position proved beyond the head holds the
// Provider (the answer is not recorded); an unproven one quarantines only the
// host, which then gets nothing at grant version 3 under this enrolment even
// after a clean activation (guard host-position-quarantine); a consistent one
// changes nothing.
func TestFencingManager_HostPositionJudged(t *testing.T) {
	for _, c := range []struct {
		name    string
		verdict fencing.HostPositionVerdict
	}{{"consistent", fencing.HostPositionConsistent}, {"hold", fencing.HostPositionHoldProvider},
		{"quarantine", fencing.HostPositionQuarantineHost}} {
		t.Run(c.name, func(t *testing.T) {
			f := newActivationFixture(t)
			base, ok := f.h.Fencing.(*fakeFencingAuthority)
			require.True(t, ok)
			pf := &positionFencing{fakeFencingAuthority: base, verdict: c.verdict}
			f.h.Fencing = pf
			act := f.activator(t)
			act.pos, act.posGrant = &opstore.EALPosition{Generation: 1, Seq: 9}, []byte("kept grant")
			err := f.activate(act)
			require.Len(t, pf.asked, 1)
			assert.Equal(t, fencing.LogPosition{Incarnation: 1, Seq: 9}, pf.asked[0])
			assert.Equal(t, fencing.LogPosition{Incarnation: 1, Seq: 4}, pf.heads[0], "against the term's log head")
			assert.Equal(t, []byte("kept grant"), pf.grants[0])
			switch c.verdict {
			case fencing.HostPositionConsistent:
				require.NoError(t, err)
				assert.True(t, f.ready())
			case fencing.HostPositionHoldProvider:
				require.ErrorContains(t, err, "the Provider is held")
				assert.False(t, f.ready())
			case fencing.HostPositionQuarantineHost:
				require.ErrorContains(t, err, "quarantined")
				assert.False(t, f.ready())
				// A later clean activation does not lift the quarantine.
				f.later()
				pf.verdict = fencing.HostPositionConsistent
				act.pos, act.posGrant = nil, nil
				require.NoError(t, f.activate(act))
				assert.True(t, f.h.activatedAtTerm(f.provider, trusttest.HostName, f.p.Record.EnrolmentID))
				assert.False(t, f.ready(), "the host stays quarantined under this enrolment")
			}
		})
	}
}
