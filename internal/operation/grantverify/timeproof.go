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

package grantverify

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"time"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Time proofs (host-scoped fencing, development builds): an authenticated
// time source's Ed25519 signature over a host's time challenge nonce and
// its time, carried beside a time synchronisation grant
// (TimeSyncRequest.time_proofs). A host in clock probation after a reset
// leaves it only on a proof from a current pinned source that the reset's
// time sources do not include. This is a Roughtime-style stand-in, not the
// Roughtime protocol: one signature, a midpoint and a radius.

// Time proof constants.
const (
	// TimeProofDomain starts the signature input of every time proof.
	TimeProofDomain = "virtrigaud.time-proof.v1\x00"
	// MaxTimeProofs bounds the proofs one time synchronisation carries.
	MaxTimeProofs = 4
	// MaxTimeProofRadius is the largest radius a proof may have.
	MaxTimeProofRadius = 10 * time.Second
)

// RuleTimeProof is the rule of a time proof that does not verify.
const RuleTimeProof Rule = "time_proof"

// TimeProofSignatureInput is the input a time source signs: TimeProofDomain,
// the source's length (1 byte) and name, the nonce, the midpoint as Unix
// nanoseconds (8 bytes, big-endian) and the radius in milliseconds (4
// bytes, big-endian).
func TimeProofSignatureInput(source string, nonce []byte, midpoint time.Time, radiusMs uint32) []byte {
	m := make([]byte, 0, len(TimeProofDomain)+1+len(source)+len(nonce)+12)
	m = append(m, TimeProofDomain...)
	m = append(m, byte(len(source)))
	m = append(m, source...)
	m = append(m, nonce...)
	m = binary.BigEndian.AppendUint64(m, uint64(midpoint.UnixNano())) // #nosec G115 -- two's complement by definition
	return binary.BigEndian.AppendUint32(m, radiusMs)
}

// VerifiedTimeProof is a verified time proof.
type VerifiedTimeProof struct {
	// Source names the time source.
	Source string
	// Midpoint and Radius bound the proven time.
	Midpoint time.Time
	Radius   time.Duration
}

// VerifyTimeProof verifies p as a proof for the time challenge nonce by a
// time source pinned in pins and current at wall: a valid source name, the
// nonce, a valid midpoint, a radius of at most MaxTimeProofRadius and an
// Ed25519 signature by the pinned key over TimeProofSignatureInput. The
// agreement of the proven time with the host's clocks is the caller's.
func VerifyTimeProof(p *providerv1.TimeProof, pins []ClockPin, nonce []byte, wall time.Time) (VerifiedTimeProof, *Refusal) {
	if r := walkMessage(p.ProtoReflect(), "TimeProof"); r != nil {
		return VerifiedTimeProof{}, r
	}
	src := p.GetSource()
	switch {
	case !ValidTimeSourceName(src):
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof names no valid time source")
	case len(nonce) != IDLen || !bytes.Equal(p.GetNonce(), nonce):
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof is for another challenge")
	case p.GetMidpoint() == nil || p.GetMidpoint().CheckValid() != nil:
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof has no valid midpoint")
	case time.Duration(p.GetRadiusMs())*time.Millisecond > MaxTimeProofRadius:
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof's radius is above %s", MaxTimeProofRadius)
	}
	var key []byte
	for _, pin := range pins {
		if pin.Name == src && pin.Current(wall) && len(pin.Key) == ed25519.PublicKeySize {
			key = pin.Key
		}
	}
	if key == nil {
		return VerifiedTimeProof{}, unauthenticated(RuleTimeProof, "the time proof's source is not a current pinned time source")
	}
	in := TimeProofSignatureInput(src, p.GetNonce(), p.GetMidpoint().AsTime(), p.GetRadiusMs())
	if !ed25519.Verify(ed25519.PublicKey(key), in, p.GetSignature()) {
		return VerifiedTimeProof{}, unauthenticated(RuleTimeProof, "the time proof's signature does not verify")
	}
	return VerifiedTimeProof{Source: src, Midpoint: p.GetMidpoint().AsTime(),
		Radius: time.Duration(p.GetRadiusMs()) * time.Millisecond}, nil
}
