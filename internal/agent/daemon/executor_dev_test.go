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

package daemon_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fake"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/none"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// useFake runs the host with the fake executor.
func useFake(t *testing.T, h *host) *fake.Executor {
	t.Helper()
	exec, err := fake.New(filepath.Join(h.stateDir, config.FakeExecutorDirName))
	if err != nil {
		t.Fatal(err)
	}
	h.exec = exec
	h.cfg.Executor = config.ExecutorFake
	return exec
}

// useNone runs the host with the no-op executor.
func useNone(h *host) {
	h.exec = none.Executor{}
	h.cfg.Executor = config.ExecutorNone
}

// refusedStart starts the agent and expects it to refuse to start with
// reason.
func refusedStart(t *testing.T, h *host, reason string) {
	t.Helper()
	r := h.start()
	select {
	case err := <-r.done:
		if !errors.Is(err, daemon.ErrStartRefused) || !strings.Contains(err.Error(), reason) {
			t.Fatalf("Run = %v, want a refused start naming %s\n%s", err, reason, h.logs.text())
		}
	case s := <-r.started:
		t.Fatalf("the agent started (%v), want a refusal naming %s", s, reason)
	case <-time.After(10 * time.Second):
		t.Fatalf("the agent neither started nor refused\n%s", h.logs.text())
	}
}

// daemonPlanVersion is the plan version the daemon records for its executors
// (executorPlanVersion; 2 since the fakestorage Reconfigure plan gained a
// storage step).
const daemonPlanVersion = 2

// A check that cannot read the store refuses the start and records nothing:
// the executor the store remembers stays, so that the next start is judged
// against it.
func TestExecutorCheckThatCannotReadRefusesAndRecordsNothing(t *testing.T) {
	h := newHost(t)
	exec := useFake(t, h)
	r, _ := h.run()
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	// An operation record that does not decode (a valid record trailer around
	// bytes that are not an OpRecord), which the scan for open operations
	// cannot read.
	ctx := context.Background()
	st, err := opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: h.stateDir}, Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EstablishContinuity(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Journal().Update(ctx, func(tx *journal.Tx) error {
		return tx.Put("ops", randID(), []byte{0xff, 0xff, 0xff})
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Another executor needs the scan: refused as unverified, not started.
	useNone(h)
	refusedStart(t, h, daemon.ReasonExecutorUnverified)
	// Nothing was recorded: the store still remembers the fake executor, so
	// the none executor is still judged by the scan (which still cannot read)
	// and the fake one passes without it.
	st, err = opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: h.stateDir}, Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.CheckExecutor(ctx, opstore.ExecutorIdentity{Name: config.ExecutorFake, PlanVersion: daemonPlanVersion}, nil); err != nil {
		t.Fatalf("the recorded executor: %v", err)
	}
	if err := st.CheckExecutor(ctx, opstore.ExecutorIdentity{Name: config.ExecutorNone, PlanVersion: daemonPlanVersion}, nil); err == nil {
		t.Fatal("the none executor was recorded by a start that could not verify it")
	}
}

// acceptOp leaves one accepted operation, which never ran, in the store.
func acceptOp(t *testing.T, h *host, exec *fake.Executor) {
	t.Helper()
	ctx := context.Background()
	st, err := opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: h.stateDir}, Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.EstablishContinuity(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	d := sha256.Sum256(randID())
	req := opstore.Request{ProviderUID: trusttest.ProviderUID, EnrolmentID: h.pki.Record.EnrolmentID, OpID: randID(),
		VMUID: "vm-1", BindingID: randID(), Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1, IntentDigest: d[:],
		MintEpoch: opstore.Epoch{Counter: h.dev.StartEpoch, Holder: randID()}, Actor: "test"}
	if dec, err := st.Admit(ctx, req); err != nil || dec.Outcome != opstore.OutcomeAccepted {
		t.Fatalf("admit: %+v %v", dec, err)
	}
}

// An agent records the executor it ran with. Another executor starts on the
// store while no operation is open; once an operation is open, it is refused
// with ReasonExecutorChanged and the store is left alone, and the executor
// that recorded it starts again.
func TestExecutorChangeRefusedWhileAnOperationIsOpen(t *testing.T) {
	h := newHost(t)
	useFake(t, h)
	r, state := h.run()
	if state != providerv1.AgentState_AGENT_STATE_READY {
		t.Fatalf("state = %v\n%s", state, h.logs.text())
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}

	// No operation is open: another executor starts, and is recorded.
	useNone(h)
	r, state = h.run()
	if state != providerv1.AgentState_AGENT_STATE_READY {
		t.Fatalf("a change with nothing open: state = %v\n%s", state, h.logs.text())
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	exec := useFake(t, h)
	r, state = h.run()
	if state != providerv1.AgentState_AGENT_STATE_READY {
		t.Fatalf("back to the first executor: state = %v\n%s", state, h.logs.text())
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}

	// An operation is accepted and not finished.
	acceptOp(t, h, exec)
	useNone(h)
	refusedStart(t, h, daemon.ReasonExecutorChanged)

	// The executor the store remembers starts again and runs the operation.
	useFake(t, h)
	r, state = h.run()
	if state != providerv1.AgentState_AGENT_STATE_READY {
		t.Fatalf("the recorded executor: state = %v\n%s", state, h.logs.text())
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
}
