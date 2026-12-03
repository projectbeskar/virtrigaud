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

package daemon_test

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// storageOf asks GetHostInfo for the storage state and returns the signed
// state (nil when the answer has none) and the unsigned allocatable storage.
func (r *running) storageOf(requested uint32) (*providerv1.HostStorage, int64) {
	r.h.t.Helper()
	info, err := providerv1.NewProviderClient(r.conn()).GetHostInfo(callCtx(r.h.t),
		&providerv1.GetHostInfoRequest{AnswerNonce: bytes.Repeat([]byte{9}, 16), StorageVersion: requested})
	if err != nil {
		r.h.t.Fatal(err)
	}
	if info.GetHostAnswer() == nil {
		r.h.t.Fatal("no signed host answer")
	}
	a := &providerv1.HostAnswer{}
	if err := proto.Unmarshal(info.GetHostAnswer().GetBody(), a); err != nil {
		r.h.t.Fatal(err)
	}
	return a.GetStorage(), info.GetAllocatableStorage()
}

// TestStorageStateWithoutLocalStorage: an agent that runs no local storage
// (a release build, or any executor but fakestorage) answers a request that
// asks for the storage state with an empty one, never with none, and reports
// no allocatable storage; to a request that asks for none it answers none.
func TestStorageStateWithoutLocalStorage(t *testing.T) {
	h := newHost(t)
	r, _ := h.run()
	st, alloc := r.storageOf(1)
	if st == nil || len(st.GetPools()) != 0 || st.GetRequestedVersion() != 1 || alloc != 0 {
		t.Fatalf("storage state %v, allocatable %d; want an empty state echoing 1 and no allocatable storage", st, alloc)
	}
	if st, _ := r.storageOf(0); st != nil {
		t.Fatalf("an answer to a request that asked for none carries a storage state: %v", st)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
}
