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

package providerv1

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// These tests pin the host storage wire shape: HostStorage and
// StoragePoolState, carried in HostAnswer.storage, asked for by
// GetHostInfoRequest.storage_version.

const (
	hostStorageMessageName      = "provider.v1.HostStorage"
	storagePoolStateMessageName = "provider.v1.StoragePoolState"
	storagePoolReadinessEnum    = "provider.v1.StoragePoolReadiness"
)

func fullStoragePoolState() *StoragePoolState {
	return &StoragePoolState{Name: "fast", State: StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY, Reason: "LOW_SPACE",
		FsType: "xfs", Reflink: true, CapacityBytes: 100 << 30, FreeBytes: 40 << 30, CacheBytes: 3 << 30, Bindings: 7, HeldBindings: 1}
}

func fullHostStorage() *HostStorage {
	return &HostStorage{RequestedVersion: 1, Version: 1, Pools: []*StoragePoolState{fullStoragePoolState()}}
}

func TestHostStorage_RoundTrip(t *testing.T) {
	for _, m := range []proto.Message{fullHostStorage(), fullStoragePoolState()} {
		assertEveryFieldSet(t, m)
		if got := roundTrip(t, m); !proto.Equal(got, m) {
			t.Errorf("round trip = %v, want %v", got, m)
		}
	}
	if got := roundTrip(t, &GetHostInfoRequest{HostId: "h"}).GetStorageVersion(); got != 0 {
		t.Errorf("unset storage_version = %d, want 0", got)
	}
	if got := roundTrip(t, &GetHostInfoRequest{HostId: "h", AnswerNonce: fill(0x01, 16), StorageVersion: 1}).GetStorageVersion(); got != 1 {
		t.Errorf("storage_version = %d, want 1", got)
	}
	if (&HostAnswer{}).GetStorage() != nil {
		t.Error("an unset storage state is not nil")
	}
	s := fullHostStorage()
	if got := roundTrip(t, &HostAnswer{Storage: s}).GetStorage(); !proto.Equal(got, s) {
		t.Errorf("HostAnswer.storage round trip = %v, want %v", got, s)
	}
	// An empty pool list (an agent that runs no local storage) still
	// round-trips as a present message: the verifier tells it from an absent
	// one.
	if got := roundTrip(t, &HostAnswer{Storage: &HostStorage{RequestedVersion: 1, Version: 1}}).GetStorage(); got == nil {
		t.Error("a storage state without pools decoded as absent")
	}
}

func TestHostStorage_FieldNumbersPinned(t *testing.T) {
	checkFields(t, (&HostStorage{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"requested_version", 1, protoreflect.Uint32Kind, "", false},
		{"version", 2, protoreflect.Uint32Kind, "", false},
		{"pools", 3, protoreflect.MessageKind, storagePoolStateMessageName, true},
	}, true)
	checkFields(t, (&StoragePoolState{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"name", 1, protoreflect.StringKind, "", false},
		{"state", 2, protoreflect.EnumKind, storagePoolReadinessEnum, false},
		{"reason", 3, protoreflect.StringKind, "", false},
		{"fs_type", 4, protoreflect.StringKind, "", false},
		{"reflink", 5, protoreflect.BoolKind, "", false},
		{"capacity_bytes", 6, protoreflect.Uint64Kind, "", false},
		{"free_bytes", 7, protoreflect.Uint64Kind, "", false},
		{"cache_bytes", 8, protoreflect.Uint64Kind, "", false},
		{"bindings", 9, protoreflect.Uint32Kind, "", false},
		{"held_bindings", 10, protoreflect.Uint32Kind, "", false},
	}, true)
	if got := string((&HostStorage{}).ProtoReflect().Descriptor().FullName()); got != hostStorageMessageName {
		t.Errorf("HostStorage full name = %q", got)
	}
	checkEnum(t, StoragePoolReadiness(0).Descriptor(), []protoreflect.Name{
		"STORAGE_POOL_READINESS_UNSPECIFIED",
		"STORAGE_POOL_READINESS_READY",
		"STORAGE_POOL_READINESS_NOT_READY",
	})
}

// TestHostStorage_InSignedBody: the storage state is part of the HostAnswer
// body, the exact bytes a host signs, so any change to it changes what is
// signed; and a body without it encodes exactly as before, so an answer to a
// request that did not ask for it is byte for byte what an older agent signs.
func TestHostStorage_InSignedBody(t *testing.T) {
	det := proto.MarshalOptions{Deterministic: true}
	base := &HostAnswer{Context: fullAnswerContext(), AgentVersion: "v0.0.1", AgentApiVersion: 7, GrantVersions: []uint32{1},
		Mode: AgentMode_AGENT_MODE_IDENTITY, StoreCapacity: fullStoreCapacity()}
	plain, err := det.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	with := proto.CloneOf(base)
	with.Storage = fullHostStorage()
	signed, err := det.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(signed, plain) {
		t.Fatal("the storage state does not follow the older fields in the deterministic body")
	}
	num, typ, n := protowire.ConsumeTag(signed[len(plain):])
	if n < 0 || num != 14 || typ != protowire.BytesType {
		t.Fatalf("the body's trailing field is %d/%d, want storage (14, length-delimited)", num, typ)
	}
	for _, mutate := range []func(*HostStorage){
		func(s *HostStorage) { s.RequestedVersion = 2 },
		func(s *HostStorage) { s.Version = 0 },
		func(s *HostStorage) { s.Pools[0].Name = "slow" },
		func(s *HostStorage) { s.Pools[0].State = StoragePoolReadiness_STORAGE_POOL_READINESS_READY },
		func(s *HostStorage) { s.Pools[0].Reason = "RECOVERING" },
		func(s *HostStorage) { s.Pools[0].FsType = "ext4" },
		func(s *HostStorage) { s.Pools[0].Reflink = false },
		func(s *HostStorage) { s.Pools[0].CapacityBytes++ },
		func(s *HostStorage) { s.Pools[0].FreeBytes-- },
		func(s *HostStorage) { s.Pools[0].CacheBytes++ },
		func(s *HostStorage) { s.Pools[0].Bindings++ },
		func(s *HostStorage) { s.Pools[0].HeldBindings = 0 },
		func(s *HostStorage) { s.Pools = append(s.Pools, &StoragePoolState{Name: "b"}) },
	} {
		m := proto.CloneOf(with)
		mutate(m.Storage)
		b, err := det.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(signed, b) {
			t.Error("a changed storage state left the signed body unchanged")
		}
	}
}
