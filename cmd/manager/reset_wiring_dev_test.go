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
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/controller"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// writeKey writes a development time source key for name into dir and
// returns its name=key-file flag value.
func writeKey(t *testing.T, dir, name string) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	p := filepath.Join(dir, name+".key")
	require.NoError(t, os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return name + "=" + p
}

// The reset executor is built only with a reset custody, the restore
// executor, an authority log and signed host answers; it reads the reset
// time sources, and the time proof sources go to the time synchronisation
// of hosts in probation.
func TestNewResetExecutor(t *testing.T) {
	dir := t.TempDir()
	issuer := filepath.Join(dir, "reset-issuer")
	pemBytes, err := operation.GenerateResetIssuer(time.Now())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(issuer, pemBytes, 0o600))
	f := fencing.ResetFlags{IssuerFile: issuer, TimeSources: []string{writeKey(t, dir, "src-a"), writeKey(t, dir, "src-b")},
		ProofSources: []string{writeKey(t, dir, "src-c")}}
	require.NoError(t, f.Check(true))
	answers := &controller.HostAnswers{}

	e, err := newResetExecutor(nil, &fencing.ObjectLog{}, fencing.ResetFlags{}, answers, nil, nil)
	require.NoError(t, err)
	assert.Nil(t, e, "no reset custody")
	e, err = newResetExecutor(nil, &fencing.ObjectLog{}, f, answers, nil, nil)
	require.NoError(t, err)
	assert.Nil(t, e, "no restore executor")

	x := &fencing.RestoreExecutor{}
	e, err = newResetExecutor(x, &fencing.ObjectLog{}, f, answers, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, e)
	assert.Same(t, x, e.Restore)
	require.Len(t, e.TimeSources, 2)
	assert.Equal(t, "src-a", e.TimeSources[0].Name())
	require.Len(t, answers.TimeProvers, 1)
	assert.Equal(t, "src-c", answers.TimeProvers[0].Name())
	h, ok := e.Hosts.(*controller.HostResets)
	require.True(t, ok)
	require.NotNil(t, h.Signer)
	assert.Len(t, h.Signer.IssuerPin(), grantverify.ClockPinKeyLen)

	// A time proof source signs proofs a host verifies against its pin.
	p, ok := answers.TimeProvers[0].(*fencing.DevTimeSource)
	require.True(t, ok)
	nonce := make([]byte, 16)
	proof, err := p.Prove(context.Background(), nonce)
	require.NoError(t, err)
	_, r := grantverify.VerifyTimeProof(proof, []grantverify.ClockPin{{Name: "src-c", Key: p.PublicKey(),
		NotAfter: time.Now().Add(time.Hour)}}, nonce, time.Now())
	require.Nil(t, r)

	bad := f
	bad.IssuerFile = filepath.Join(dir, "missing")
	_, err = newResetExecutor(x, &fencing.ObjectLog{}, bad, &controller.HostAnswers{}, nil, nil)
	require.Error(t, err)
}

// The reset flags need the fencing authority, a custody and its time
// sources together, well-formed name=key-file values, and no source named
// twice (a proof source is never a reset time source).
func TestResetFlagsCheck(t *testing.T) {
	ok := fencing.ResetFlags{IssuerFile: "i", TimeSources: []string{"a=x", "b=y"}, ProofSources: []string{"c=z"}}
	require.NoError(t, ok.Check(true))
	require.NoError(t, fencing.ResetFlags{}.Check(false))
	require.Error(t, ok.Check(false))
	for name, f := range map[string]fencing.ResetFlags{
		"no time source":     {IssuerFile: "i"},
		"no custody":         {TimeSources: []string{"a=x"}},
		"malformed":          {IssuerFile: "i", TimeSources: []string{"a"}},
		"bad name":           {IssuerFile: "i", TimeSources: []string{"A=x"}},
		"proof is reset too": {IssuerFile: "i", TimeSources: []string{"a=x"}, ProofSources: []string{"a=y"}},
	} {
		assert.Error(t, f.Check(true), name)
	}
}
