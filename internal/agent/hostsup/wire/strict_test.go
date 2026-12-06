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

package wire

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
)

// id16 is a valid 16-byte id.
var id16 = bytes.Repeat([]byte{7}, IDLen)

// unknown is one unknown varint field (number 99).
func unknown() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
}

// raw encodes m with the version byte, bypassing the encoder's checks.
func raw(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte{ProtocolVersion}, b...)
}

// spawnRequest is a request with nested messages: a list of params and
// limits.
func spawnRequest() *pb.Request {
	return &pb.Request{RequestId: id16, Verb: &pb.Request_Spawn{Spawn: &pb.Spawn{
		Kind: pb.LeafKind_LEAF_KIND_HELPER, Leaf: "x",
		Params: []*pb.SpawnParam{{Slot: 1, Value: &pb.SpawnParam_Number{Number: 2}}, {Slot: 2, Value: &pb.SpawnParam_EnumValue{EnumValue: 1}}},
		Limits: &pb.SpawnLimits{RlimitAs: 1},
	}}}
}

// relabelRequest is a request with a nested target.
func relabelRequest() *pb.Request {
	return &pb.Request{RequestId: id16, Verb: &pb.Request_Relabel{Relabel: &pb.Relabel{
		Target: &pb.Target{Pool: "default", Rel: "a/b"}, Type: pb.LabelType_LABEL_TYPE_VM_IMAGE,
	}}}
}

// TestStrictDecodeRecursive: an unknown field or an undefined enum value is
// refused at the top level, in a list element and in a nested message.
func TestStrictDecodeRecursive(t *testing.T) {
	for _, m := range []*pb.Request{spawnRequest(), relabelRequest()} {
		if _, err := DecodeRequest(raw(t, m)); err != nil {
			t.Fatalf("valid %v refused: %v", m, err)
		}
	}
	for _, tc := range []struct {
		name string
		mod  func() *pb.Request
		want error
	}{
		{"top level", func() *pb.Request {
			r := spawnRequest()
			r.ProtoReflect().SetUnknown(unknown())
			return r
		}, ErrUnknownField},
		{"verb body", func() *pb.Request {
			r := spawnRequest()
			r.GetSpawn().ProtoReflect().SetUnknown(unknown())
			return r
		}, ErrUnknownField},
		{"Spawn.params[1]", func() *pb.Request {
			r := spawnRequest()
			r.GetSpawn().Params[1].ProtoReflect().SetUnknown(unknown())
			return r
		}, ErrUnknownField},
		{"Relabel.target", func() *pb.Request {
			r := relabelRequest()
			r.GetRelabel().Target.ProtoReflect().SetUnknown(unknown())
			return r
		}, ErrUnknownField},
		{"undefined enum in verb body", func() *pb.Request {
			r := relabelRequest()
			r.GetRelabel().Type = pb.LabelType(9)
			return r
		}, ErrUnknownEnum},
		{"unset oneof in a list element", func() *pb.Request {
			r := spawnRequest()
			r.GetSpawn().Params[0].Value = nil
			return r
		}, ErrUnsetOneof},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeRequest(raw(t, tc.mod())); !errors.Is(err, tc.want) {
				t.Errorf("DecodeRequest = %v, want %v", err, tc.want)
			}
		})
	}
	// A response is checked the same way.
	resp := &pb.Response{RequestId: id16, Status: pb.Status_OK, Result: &pb.Response_Scan{Scan: &pb.ScanResult{
		Entries: []*pb.ScanEntry{{Pid: 1}},
	}}}
	resp.GetScan().Entries[0].ProtoReflect().SetUnknown(unknown())
	if _, err := DecodeResponse(raw(t, resp)); !errors.Is(err, ErrUnknownField) {
		t.Errorf("response with a nested unknown field: %v", err)
	}
}

// TestStrictDecodeUnsetOneof: a request without a verb is refused; a
// response without a result (a refusal) is not.
func TestStrictDecodeUnsetOneof(t *testing.T) {
	if _, err := DecodeRequest(raw(t, &pb.Request{RequestId: id16})); !errors.Is(err, ErrUnsetOneof) {
		t.Errorf("request without a verb: %v", err)
	}
	if _, err := DecodeResponse(raw(t, &pb.Response{RequestId: id16, Status: pb.Status_PEER_REFUSED, Reason: "uid"})); err != nil {
		t.Errorf("refusal without a result: %v", err)
	}
}

// TestStrictDecodeSizes: the version byte, the size bounds, the string,
// bytes and list bounds and the envelope are enforced.
func TestStrictDecodeSizes(t *testing.T) {
	ident := &pb.Request{RequestId: id16, Verb: &pb.Request_Identify{Identify: &pb.Identify{}}}
	ok := raw(t, ident)
	for _, tc := range []struct {
		name string
		b    []byte
		want error
	}{
		{"empty", nil, ErrSize},
		{"version", append([]byte{2}, ok[1:]...), ErrVersion},
		{"over 4 KiB", append(ok, make([]byte, MaxRequest)...), ErrSize},
		{"string", raw(t, &pb.Request{RequestId: id16, Verb: &pb.Request_RemoveLeaf{RemoveLeaf: &pb.RemoveLeaf{Name: strings.Repeat("a", MaxString+1)}}}), ErrTooLong},
		{"rel", raw(t, &pb.Request{RequestId: id16, Verb: &pb.Request_Relabel{Relabel: &pb.Relabel{Target: &pb.Target{Rel: strings.Repeat("a", MaxRel+1)}}}}), ErrTooLong},
		{"bytes", raw(t, &pb.Request{RequestId: id16, Verb: &pb.Request_KillHelpers{KillHelpers: &pb.KillHelpers{OpId: make([]byte, MaxBytes+1)}}}), ErrTooLong},
		{"list", raw(t, &pb.Request{RequestId: id16, Verb: &pb.Request_Spawn{Spawn: &pb.Spawn{Params: make17()}}}), ErrTooLong},
		{"request id", raw(t, &pb.Request{RequestId: id16[:15], Verb: &pb.Request_Identify{Identify: &pb.Identify{}}}), ErrEnvelope},
		{"op id", raw(t, &pb.Request{RequestId: id16, OpId: id16[:8], Verb: &pb.Request_Identify{Identify: &pb.Identify{}}}), ErrEnvelope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeRequest(tc.b); !errors.Is(err, tc.want) {
				t.Errorf("DecodeRequest = %v, want %v", err, tc.want)
			}
		})
	}
	// The longest allowed values pass.
	long := &pb.Request{RequestId: id16, OpId: id16, Verb: &pb.Request_Relabel{Relabel: &pb.Relabel{Target: &pb.Target{Pool: strings.Repeat("p", MaxString), Rel: strings.Repeat("a", MaxRel)}}}}
	if _, err := DecodeRequest(raw(t, long)); err != nil {
		t.Errorf("longest values refused: %v", err)
	}
	// A response list may hold 256 entries, not 257; a reason 64 bytes.
	scan := func(n int) *pb.Response {
		r := &pb.ScanResult{}
		for i := 0; i < n; i++ {
			r.Entries = append(r.Entries, &pb.ScanEntry{Pid: 1})
		}
		return &pb.Response{RequestId: id16, Status: pb.Status_OK, Result: &pb.Response_Scan{Scan: r}}
	}
	if _, err := DecodeResponse(raw(t, scan(MaxResponseList))); err != nil {
		t.Errorf("256 entries refused: %v", err)
	}
	if _, err := DecodeResponse(raw(t, scan(MaxResponseList+1))); !errors.Is(err, ErrTooLong) {
		t.Errorf("257 entries: %v", err)
	}
	if _, err := DecodeResponse(raw(t, &pb.Response{Status: pb.Status_BUSY, Reason: strings.Repeat("r", MaxReason+1)})); !errors.Is(err, ErrTooLong) {
		t.Errorf("long reason: %v", err)
	}
	// The encoder refuses a message over the bound.
	if _, err := EncodeRequest(&pb.Request{RequestId: id16, Verb: &pb.Request_RemoveLeaf{RemoveLeaf: &pb.RemoveLeaf{Name: strings.Repeat("a", MaxRequest)}}}); !errors.Is(err, ErrSize) {
		t.Errorf("EncodeRequest of an oversized request: %v", err)
	}
	// And Decode refuses anything but the two protocol messages.
	if err := Decode(ok, &pb.Identify{}); err == nil {
		t.Error("Decode into a nested message accepted")
	}
}

// make17 returns one more param than a request list may hold.
func make17() []*pb.SpawnParam {
	var out []*pb.SpawnParam
	for i := 0; i <= MaxRequestList; i++ {
		out = append(out, &pb.SpawnParam{Value: &pb.SpawnParam_Number{Number: 1}})
	}
	return out
}

// FuzzDecodeRequest: no input panics, and what decodes encodes back to a
// message that decodes to the same value.
func FuzzDecodeRequest(f *testing.F) {
	for _, m := range []*pb.Request{spawnRequest(), relabelRequest(), {RequestId: id16, Verb: &pb.Request_Identify{Identify: &pb.Identify{}}}} {
		b, err := EncodeRequest(m)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := DecodeRequest(b)
		if err != nil {
			return
		}
		again, err := EncodeRequest(r)
		if err != nil {
			t.Fatalf("decoded request does not encode: %v", err)
		}
		r2, err := DecodeRequest(again)
		if err != nil || !proto.Equal(r, r2) {
			t.Fatalf("decode(encode(decode)) differs: %v", err)
		}
	})
}

// FuzzDecodeResponse: as FuzzDecodeRequest, for responses.
func FuzzDecodeResponse(f *testing.F) {
	for _, m := range []*pb.Response{
		{RequestId: id16, Status: pb.Status_OK, Result: &pb.Response_Identity{Identity: &pb.Identity{ProtocolVersion: 1, Role: "vmm"}}},
		{RequestId: id16, Status: pb.Status_PEER_REFUSED, Reason: "uid"},
	} {
		b, err := EncodeResponse(m)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := DecodeResponse(b)
		if err != nil {
			return
		}
		again, err := EncodeResponse(r)
		if err != nil {
			t.Fatalf("decoded response does not encode: %v", err)
		}
		r2, err := DecodeResponse(again)
		if err != nil || !proto.Equal(r, r2) {
			t.Fatalf("decode(encode(decode)) differs: %v", err)
		}
	})
}
