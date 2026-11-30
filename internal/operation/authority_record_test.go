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

package operation

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// testRecordBody is a well-formed genesis record of install at g.
func testRecordBody(t *testing.T, install []byte, g uint64, mutate func(*providerv1.EALRecord)) []byte {
	t.Helper()
	rec := &providerv1.EALRecord{RecordVersion: AuthorityRecordVersion, InstallId: install, ProviderUid: "p",
		Incarnation: g, Seq: 1, Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_GENESIS, AuthorityGeneration: g}
	if mutate != nil {
		mutate(rec)
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(rec)
	require.NoError(t, err)
	return b
}

// The record signature input is framed like a host-signed message with the
// authority domain separator, and only a well-formed record of the install
// at the generation passes the record-role check.
func TestAuthorityRecordInput(t *testing.T) {
	install := bytes.Repeat([]byte{3}, 16)
	body := testRecordBody(t, install, 1, nil)
	in, err := AuthorityRecordSignatureInput(body)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(in, []byte("virtrigaud.authority-signed.v1\x00\x00\x15provider.v1.EALRecord")))
	assert.True(t, bytes.HasSuffix(in, body))
	require.NoError(t, CheckAuthorityRecordInput(in, install, 1))

	frame := func(b []byte) []byte {
		out, ferr := AuthorityRecordSignatureInput(b)
		require.NoError(t, ferr)
		return out
	}
	hostDS := append([]byte("virtrigaud.host-signed.v1\x00"), in[len(AuthorityDomainSeparator):]...)
	cases := map[string][]byte{
		"host separator":      hostDS,
		"truncated":           in[:len(in)-1],
		"trailing byte":       append(append([]byte(nil), in...), 0),
		"another install":     frame(testRecordBody(t, bytes.Repeat([]byte{4}, 16), 1, nil)),
		"another generation":  frame(testRecordBody(t, install, 2, nil)),
		"no provider":         frame(testRecordBody(t, install, 1, func(r *providerv1.EALRecord) { r.ProviderUid = "" })),
		"zero seq":            frame(testRecordBody(t, install, 1, func(r *providerv1.EALRecord) { r.Seq = 0 })),
		"unspecified kind":    frame(testRecordBody(t, install, 1, func(r *providerv1.EALRecord) { r.Kind = 0 })),
		"undefined kind":      frame(testRecordBody(t, install, 1, func(r *providerv1.EALRecord) { r.Kind = 99 })),
		"version 2":           frame(testRecordBody(t, install, 1, func(r *providerv1.EALRecord) { r.RecordVersion = 2 })),
		"short nonce":         frame(testRecordBody(t, install, 1, func(r *providerv1.EALRecord) { r.TermNonce = []byte{1} })),
		"short enrolment id":  frame(testRecordBody(t, install, 1, func(r *providerv1.EALRecord) { r.EnrolmentId = []byte{1} })),
		"unknown field":       frame(append(append([]byte(nil), body...), 0xf8, 0x07, 0x01)),
		"not a record at all": frame([]byte{0xff, 0xff, 0xff}),
		"empty":               nil,
	}
	for name, c := range cases {
		assert.Error(t, CheckAuthorityRecordInput(c, install, 1), name)
	}
	_, err = AuthorityRecordSignatureInput(nil)
	require.Error(t, err)
	_, err = AuthorityRecordSignatureInput(make([]byte, MaxAuthorityRecordBytes+1))
	require.Error(t, err)
}
