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

package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// replaceIssuer writes generation g's issuer, valid for [notBefore,
// notAfter] and named for td, into the fixture's custody Secret.
func (f *certifyFixture) replaceIssuer(g uint64, td string, notBefore, notAfter time.Time) {
	f.t.Helper()
	ctx := context.Background()
	c, k, err := custody.IssueGeneration(f.anchor.Cert, f.anchor.Key, td, f.install, g, notBefore, notAfter)
	require.NoError(f.t, err)
	s := &corev1.Secret{}
	require.NoError(f.t, f.c.Get(ctx, client.ObjectKey{Namespace: mgrNS, Name: custodySecret}, s))
	s.Data[custody.IssuerCertFile(g)], s.Data[custody.IssuerKeyFile(g)] = c, k
	require.NoError(f.t, f.c.Update(ctx, s))
}

// An issuer of an earlier generation whose certificate expired (the
// install's first, a year after the install) does not block the
// certification of a new generation: its validity period is not checked,
// but its anchor, profile, name and generation still are.
func TestCertifyIssuer_ExpiredEarlierIssuer(t *testing.T) {
	f := newCertifyFixture(t, 2)
	f.replaceIssuer(1, testTD, f.now.Add(-400*24*time.Hour), f.now.Add(-35*24*time.Hour))
	out, err := f.run()
	require.NoError(t, err, out)
	require.NotNil(t, f.issuerCM(2), "generation 2 is certified")

	f = newCertifyFixture(t, 2)
	f.replaceIssuer(1, "other.test", f.now.Add(-400*24*time.Hour), f.now.Add(-35*24*time.Hour))
	_, err = f.run()
	require.ErrorIs(t, err, errCertify, "an earlier issuer naming another authority is still refused")
}

// The tool computes the proposal from what it reads itself: a generation a
// version of a covered log names above the certified ones moves it, so a
// status proposal below it is refused.
func TestCertifyIssuer_RecomputesTheProposal(t *testing.T) {
	f := newCertifyFixture(t, 2)
	f.logs.maxGen = 4
	_, err := f.run()
	require.ErrorIs(t, err, errCertify, "a log names generation 4: the next is 5")
	assert.ErrorContains(t, err, "computes at least 5")
}
