//go:build virtrigaud_dev && linux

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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// useFakeStorage runs the host with the fakestorage executor over one
// configured (unregistered) pool, with its administration socket in a
// private directory.
func useFakeStorage(t *testing.T, h *host) (pool, socket string) {
	t.Helper()
	root := t.TempDir()
	pool = filepath.Join(root, "pool")
	if err := os.Mkdir(pool, 0o711); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("", "vsa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socket = filepath.Join(sockDir, "admin.sock")
	cfgPath := filepath.Join(root, "storage.json")
	cfg := `{"pools":[{"name":"pool-a","path":"` + pool + `"}],"defaultPool":"pool-a","vmUIDBase":200000,"vmUIDCount":1000,"adminSocket":"` + socket + `"}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	h.cfg.Executor = config.ExecutorFakeStorage
	h.cfg.DevStorageConfig = cfgPath
	exec, err := fakestorage.New(fakestorage.Options{Dir: filepath.Join(h.stateDir, config.FakeStorageExecutorDirName), Pool: "pool-a", UIDBase: 200000, UIDCount: 1000})
	if err != nil {
		t.Fatal(err)
	}
	h.exec = exec
	return pool, socket
}

// An agent with the fakestorage executor starts its local storage in the
// recovery order after attestation: the binding lock file, the pool
// administration socket, the pool's start-up check (an unregistered pool
// is not ready), and it stops cleanly within the drain timeout. A store
// that then holds a storage record is refused to any other executor.
func TestFakeStorageAgentStartsItsStorage(t *testing.T) {
	h := newHost(t)
	_, socket := useFakeStorage(t, h)
	r, _ := h.run()
	if !exists(t, filepath.Join(h.stateDir, binding.DefaultLockFile)) {
		t.Fatal("the binding lock file was not created")
	}
	// The socket is listening before the start-up sequence ends.
	if !exists(t, socket) {
		t.Fatalf("the pool administration socket was not created\n%s", h.logs.text())
	}
	if !strings.Contains(h.logs.text(), "NOT_REGISTERED") {
		t.Fatalf("the unregistered pool is not reported\n%s", h.logs.text())
	}
	// The signed storage state names the pool, not ready for the contract's
	// reason, with no path.
	ss, alloc := r.storageOf(1)
	if len(ss.GetPools()) != 1 || ss.GetPools()[0].GetName() != "pool-a" ||
		ss.GetPools()[0].GetState() != providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY ||
		ss.GetPools()[0].GetReason() != hostidentity.StoragePoolNotRegistered || alloc != 0 {
		t.Fatalf("storage state %v, allocatable %d; want pool-a NOT_REGISTERED", ss, alloc)
	}
	if raw, _ := proto.Marshal(ss); bytes.Contains(raw, []byte(h.stateDir)) || bytes.Contains(raw, []byte("/")) {
		t.Fatalf("the storage state carries a path: %v", ss)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}

	// A storage record in the store: another executor is refused.
	ctx := context.Background()
	st, err := opstore.Open(ctx, opstore.Options{Journal: storage.JournalOptions(journal.Options{Dir: h.stateDir}), Executor: h.exec})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EstablishContinuity(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Journal().Update(ctx, func(tx *journal.Tx) error {
		return storage.PutBinding(tx, "vm-a", randID(), &pb.StorageBinding{Pool: "pool-a", State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE})
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	useFake(t, h)
	r = h.start()
	select {
	case err := <-r.done:
		if err == nil {
			t.Fatal("the fake executor started over storage records")
		}
	case <-r.started:
		t.Fatal("the fake executor started over storage records")
	case <-time.After(10 * time.Second):
		t.Fatal("the agent neither started nor refused")
	}

	_, _ = useFakeStorage(t, h)
	r, _ = h.run()
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	_ = daemon.ReasonStorageConfig
}
