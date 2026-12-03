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

package pool

import (
	"context"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// The verification pass of a pool. An acknowledged fsync fault (AckFault)
// or a re-registration (Reregister) of a pool that holds bindings or cache
// entries records, in the commit that clears the fault or re-registers, the
// pass the pool owes (StoragePool.verify_pass) and holds every binding for
// reverification. While the pass is owed the pool is RECOVERING with detail
// verify_pass, at once and at every start: no storage work runs on it, only
// recovery, which runs the pass. The pass itself belongs to the storage
// layers above this package: the bindings verify every reverify-held
// binding again under its binding lock, the image cache deep-scrubs every
// entry; when both succeeded, FinishVerifyPass ends the request the pass
// started under and the pool becomes ready.

// owesPass reports a pool that owes a verification pass and so may not
// become ready (p.mu held).
func (p *pool) owesPass() bool {
	return p.verifyPass != 0 && !guard.Off(guard.PoolVerifyPassKeepsRecovering)
}

// VerifyWake is signalled when a verification pass is requested while the
// agent runs; the storage loop then runs the pass of every pool whose
// status reports VerifyPass. A signal may stand for several requests.
func (m *Manager) VerifyWake() <-chan struct{} { return m.wake }

// wakeVerify signals VerifyWake without blocking.
func (m *Manager) wakeVerify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// VerifyPass returns the request of the verification pass the pool owes,
// as the pool's last check read it from the store, and whether it owes one.
// The pass passes it back to FinishVerifyPass.
func (m *Manager) VerifyPass(name string) (uint64, bool) {
	p, ok := m.pools[name]
	if !ok {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.verifyPass, p.verifyPass != 0
}

// FinishVerifyPass ends the verification pass request of the pool once the
// pass has run to its end on it: the request is cleared from the pool record
// in one commit, audited, and the pool leaves RECOVERING (ready once
// recovery is done and no forward repair is pending). It refuses while a
// fault is latched (the pass met one, or one was met since) and when the
// store records another request than the one the pass started under (a
// newer acknowledgement or re-registration, whose pass runs next). A pool
// that owes no pass is left as it is.
func (m *Manager) FinishVerifyPass(ctx context.Context, name string, request uint64) error {
	p, err := m.pool(name)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok, err := m.readRecord(ctx, name)
	if err != nil {
		return err
	}
	if !ok {
		return refused(name, ReasonNotRegistered, "")
	}
	vp := rec.GetVerifyPass()
	if vp == nil {
		p.verifyPass = 0
		return nil
	}
	if rec.GetFault() != nil && !guard.Off(guard.PoolVerifyPassFaultKept) {
		return refused(name, ReasonFsyncFault, "a fault was latched during the verification pass")
	}
	if (p.root == nil || p.root.Latch().Check() != nil) && !guard.Off(guard.PoolVerifyPassLatchKept) {
		return refused(name, ReasonFsyncFault, "a fault was latched during the verification pass")
	}
	if vp.GetRequestedSeq() != request && !guard.Off(guard.PoolVerifyPassSameRequest) {
		return refused(name, ReasonRecovering, "a newer verification pass was requested")
	}
	next := clonePool(rec)
	next.VerifyPass = nil
	if _, err := m.update(ctx, "verify-pass-done", func(tx *journal.Tx) error { return storage.PutPool(tx, name, next) }); err != nil {
		return err
	}
	m.audit(AuditEvent{Event: "verify_pass", Pool: name, Result: resultOK, Detail: fmt.Sprintf("request=%d", vp.GetRequestedSeq())})
	p.verifyPass = 0
	defer m.statusChanged()
	m.mu.Lock()
	defer m.mu.Unlock()
	p.st.VerifyPass = false
	if p.st.Reason == ReasonRecovering && p.st.Detail == detailVerifyPass {
		p.st.Detail = ""
		if m.recovered && p.repair == nil {
			p.st.Ready, p.st.Reason = true, ReasonReady
		}
	}
	return nil
}
