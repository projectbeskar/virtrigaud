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

package fencing

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// The custody sources' keys of the clock-floor reset: a reset record
// carries the key digest of each custody source, so that a host judges
// independence by key and not by name alone; the manager refuses one key
// configured under two names (guards fencing-reset-record-keys,
// fencing-reset-source-keys, fencing-reset-flags-keys).

// A reset record carries one key digest per custody source, in the order
// of the names, in the stored record the RESET grant is minted from; a
// reset record without them, with one too few, or with one key twice, is
// refused (guard fencing-reset-record-keys).
func TestReset_RecordCarriesSourceKeys(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Nanosecond)
	ch := string(f.provider.UID)
	req := f.runToAdvance(t)
	f.hosts.resetErr = errors.New("the host did not answer")
	require.Error(t, f.reconcile(req), "transient")
	require.Equal(t, infrav1alpha1.PhaseExecuting, f.get(req).Status.Phase)

	rec := f.resetRecord(ch, string(req.UID))
	require.NotNil(t, rec)
	// The fixture's sources are roughtime-a and hsm-b: sorted, hsm-b first.
	assert.Equal(t, "hsm-b,roughtime-a", rec.Reset.CustodySource)
	assert.Equal(t, []string{hex.EncodeToString(f.times[1].KeyDigest()), hex.EncodeToString(f.times[0].KeyDigest())},
		rec.Reset.CustodySourceKeyDigests)
	blob, err := f.olog.ResetRecord(ctx, ch, 2, rec.Position)
	require.NoError(t, err)
	sb, _, err := operation.CeremonyRecordOf(blob)
	require.NoError(t, err)
	m, err := operation.DecodeAuthorityRecord(sb.GetBody())
	require.NoError(t, err)
	assert.Equal(t, [][]byte{f.times[1].KeyDigest(), f.times[0].KeyDigest()}, m.GetClockFloorReset().GetCustodySourceKeyDigests(),
		"the stored record carries the digests")

	// Another challenge, recorded without key digests, with one too few,
	// or with one key twice: refused.
	again := *rec
	again.Reset = cloneReset(rec.Reset)
	again.Reset.ChallengeNonce = hex.EncodeToString(make([]byte, 16))
	again.Reset.CustodySourceKeyDigests = nil
	_, err = f.auth.AppendClockFloorReset(ctx, ch, 2, again)
	require.ErrorIs(t, err, errRecordInvalid)
	require.ErrorContains(t, err, "no custody source key digests")
	again.Reset.CustodySourceKeyDigests = rec.Reset.CustodySourceKeyDigests[:1]
	_, err = f.auth.AppendClockFloorReset(ctx, ch, 2, again)
	require.ErrorIs(t, err, errRecordInvalid)
	again.Reset.CustodySourceKeyDigests = []string{rec.Reset.CustodySourceKeyDigests[0], rec.Reset.CustodySourceKeyDigests[0]}
	_, err = f.auth.AppendClockFloorReset(ctx, ch, 2, again)
	require.ErrorIs(t, err, errRecordInvalid)
	assert.Equal(t, 1, f.kinds(ch)[LogRecordClockFloorReset], "nothing appended")

	f.hosts.resetErr = nil
	require.NoError(t, f.reconcile(req))
	require.Equal(t, infrav1alpha1.PhaseCompleted, f.get(req).Status.Phase)
}

// writeTimeKey writes an Ed25519 PKCS#8 key file (mode 0600) in dir.
func writeTimeKey(t *testing.T, dir, name string, key ed25519.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	p := filepath.Join(dir, name+".pem")
	require.NoError(t, os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return p
}

// The manager refuses one time source key under two names, across the
// reset and the proof sources: one key file (Check) or the same key in two
// files (LoadTimeSources); distinct keys load, each with the digest of its
// public key (guard fencing-reset-flags-keys).
func TestResetFlags_OneKeyTwoNames(t *testing.T) {
	dir := t.TempDir()
	gen := func() ed25519.PrivateKey {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		return k
	}
	ka, kb, kc := gen(), gen(), gen()
	a, b, c := writeTimeKey(t, dir, "a", ka), writeTimeKey(t, dir, "b", kb), writeTimeKey(t, dir, "c", kc)
	copyOfA := writeTimeKey(t, dir, "copy-of-a", ka)

	ok := ResetFlags{IssuerFile: "issuer", TimeSources: []string{"src-a=" + a, "src-b=" + b}, ProofSources: []string{"proof-c=" + c}}
	require.NoError(t, ok.Check(true))
	reset, proof, err := ok.LoadTimeSources()
	require.NoError(t, err)
	require.Len(t, reset, 2)
	require.Len(t, proof, 1)
	pub, _ := ka.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	assert.Equal(t, sum[:], reset[0].KeyDigest(), "the digest of the public key hosts pin")

	for name, fl := range map[string]ResetFlags{
		"one file, a reset and a proof name": {IssuerFile: "issuer", TimeSources: []string{"src-a=" + a, "src-b=" + b},
			ProofSources: []string{"proof-a=" + a}},
		"one file, two reset names": {IssuerFile: "issuer", TimeSources: []string{"src-a=" + a, "src-a2=" + a}},
	} {
		require.ErrorContains(t, fl.Check(true), "name one key file", name)
	}
	for name, fl := range map[string]ResetFlags{
		"one key, a reset and a proof name": {IssuerFile: "issuer", TimeSources: []string{"src-a=" + a, "src-b=" + b},
			ProofSources: []string{"proof-a=" + copyOfA}},
		"one key, two reset names": {IssuerFile: "issuer", TimeSources: []string{"src-a=" + a, "src-a2=" + copyOfA}},
	} {
		require.NoError(t, fl.Check(true), name)
		_, _, err := fl.LoadTimeSources()
		require.ErrorContains(t, err, "the same public key", name)
	}
}
