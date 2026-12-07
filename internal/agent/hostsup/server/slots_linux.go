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

package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Workload slots. Every workload runs under its own slot uid, taken from the
// configured slot range for one operation (RESERVE_SLOT) and never shared
// by two live reservations, so that two workloads can never reach each
// other's processes or files as the same uid. A reservation is keyed by
// its operation id: asking again for the same operation returns the same
// reservation. It expires after role.ReservationTTL without a SPAWN, and
// it is released by KILL_HELPERS or REMOVE_LEAF of its operation.
//
// A slot uid becomes free again only after its workload was reaped and the
// helper's private /tmp and /dev/shm were swept of every file that uid
// owns; a slot whose sweep failed stays out of use until a later sweep
// succeeds. A uid that any process in a helper leaf still runs as (a
// workload left by an earlier helper process) is never handed out.
//
// The exit status of a workload is kept with its reservation until the
// reservation is released: WAIT reads it as often as asked, so an answer
// lost on its way to the agent loses nothing.

// opKey is an operation id.
type opKey [16]byte

// workload is a started workload's exit record.
type workload struct {
	// pid is the workload's process id (unreaped until done is closed).
	pid int
	// done is closed once the workload was reaped and result is set.
	done chan struct{}
	// result is the exit status (valid once done is closed).
	result *pb.WaitResult
	// collected is set once a WAIT returned the exit status.
	collected bool
}

// exited reports whether the workload was reaped.
func (w *workload) exited() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// reservation is one operation's slot.
type reservation struct {
	op      opKey
	id      [16]byte
	uid     uint32
	expires time.Time
	// spawning is set while a SPAWN of this reservation runs.
	spawning bool
	// child is the started workload (nil until a SPAWN started one).
	child *workload
}

// slotTable allocates and releases slot uids.
type slotTable struct {
	mu   sync.Mutex
	base uint32
	n    uint32
	max  int
	now  func() time.Time
	rand io.Reader
	// sweep removes a slot uid's files; inUse lists the uids processes in
	// the helper leaves run as.
	sweep func(uid uint32) error
	inUse func() (map[uint32]bool, error)

	byOp map[opKey]*reservation
	// quarantined are released slot uids whose sweep failed.
	quarantined map[uint32]bool
	// changed is signalled when a workload exits or a reservation goes.
	changed chan struct{}
}

// slotOutcome is a refused slot verb.
type slotOutcome struct {
	status pb.Status
	reason string
	err    error
}

func slotFail(s pb.Status, reason string, err error) *slotOutcome {
	return &slotOutcome{status: s, reason: reason, err: err}
}

// newSlotTable returns the table of the slot range [base, base+n), with
// at most max live reservations.
func newSlotTable(base, n uint32, max int, now func() time.Time, sweep func(uint32) error, inUse func() (map[uint32]bool, error)) *slotTable {
	return &slotTable{
		base: base, n: n, max: max, now: now, rand: rand.Reader, sweep: sweep, inUse: inUse,
		byOp: map[opKey]*reservation{}, quarantined: map[uint32]bool{}, changed: make(chan struct{}, 1),
	}
}

// signal wakes a watcher of the table (the drain).
func (t *slotTable) signal() {
	select {
	case t.changed <- struct{}{}:
	default:
	}
}

// reserve serves RESERVE_SLOT for op.
func (t *slotTable) reserve(op opKey) (*pb.SlotInfo, *slotOutcome) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked()
	if r, ok := t.byOp[op]; ok {
		return slotInfo(r), nil
	}
	if t.max <= 0 || t.n == 0 {
		return nil, slotFail(pb.Status_OUT_OF_RANGE, role.ReasonRange, errors.New("no workload slot is configured"))
	}
	if len(t.byOp) >= t.max {
		return nil, slotFail(pb.Status_BUSY, role.ReasonSlotsFull, nil)
	}
	t.retryQuarantineLocked()
	used, err := t.inUse()
	if err != nil {
		return nil, slotFail(pb.Status_SCOPE_UNKNOWN, role.ReasonUnreadable, fmt.Errorf("the slot uids in use: %w", err))
	}
	held := map[uint32]bool{}
	for _, r := range t.byOp {
		held[r.uid] = true
	}
	for i := uint32(0); i < t.n; i++ {
		uid := t.base + i
		if held[uid] || t.quarantined[uid] || used[uid] {
			continue
		}
		r := &reservation{op: op, uid: uid, expires: t.now().Add(role.ReservationTTL)}
		if _, err := io.ReadFull(t.rand, r.id[:]); err != nil {
			return nil, slotFail(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("reservation id: %w", err))
		}
		t.byOp[op] = r
		return slotInfo(r), nil
	}
	return nil, slotFail(pb.Status_BUSY, role.ReasonSlotsFull, errors.New("every slot uid is reserved, in use or not yet swept"))
}

// slotInfo describes a reservation.
func slotInfo(r *reservation) *pb.SlotInfo {
	return &pb.SlotInfo{SlotUid: r.uid, ReservationId: r.id[:], ExpiresUnix: r.expires.Unix()}
}

// expireLocked releases the reservations that outlived their time without
// a SPAWN.
func (t *slotTable) expireLocked() {
	now := t.now()
	for op, r := range t.byOp {
		if r.child == nil && !r.spawning && now.After(r.expires) {
			t.dropLocked(op, r)
		}
	}
}

// retryQuarantineLocked sweeps the quarantined slot uids again.
func (t *slotTable) retryQuarantineLocked() {
	for uid := range t.quarantined {
		if t.sweep(uid) == nil {
			delete(t.quarantined, uid)
		}
	}
}

// dropLocked removes a reservation whose workload (if any) was reaped: its
// uid is swept, and quarantined when the sweep fails.
func (t *slotTable) dropLocked(op opKey, r *reservation) {
	delete(t.byOp, op)
	if err := t.sweep(r.uid); err != nil {
		t.quarantined[r.uid] = true
	}
	t.signal()
}

// claim marks op's reservation id as spawning, for one SPAWN. A missing,
// expired, mismatched or already used reservation is refused.
func (t *slotTable) claim(op opKey, id []byte) (*reservation, *slotOutcome) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked()
	r, ok := t.byOp[op]
	switch {
	case !ok:
		return nil, slotFail(pb.Status_NO_RESERVATION, role.ReasonReservation, errors.New("the operation holds no reservation"))
	case len(id) != len(r.id) || string(id) != string(r.id[:]):
		return nil, slotFail(pb.Status_NO_RESERVATION, role.ReasonReservation, errors.New("another reservation id"))
	case r.spawning || r.child != nil:
		return nil, slotFail(pb.Status_NO_RESERVATION, role.ReasonReservation, errors.New("the reservation was already used"))
	}
	r.spawning = true
	return r, nil
}

// unclaim ends a SPAWN that started nothing: the reservation can be used
// again.
func (t *slotTable) unclaim(r *reservation) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r.spawning = false
}

// started records a SPAWN's workload.
func (t *slotTable) started(r *reservation, w *workload) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r.spawning = false
	r.child = w
}

// reaped records a workload's exit status.
func (t *slotTable) reaped(w *workload, res *pb.WaitResult) {
	t.mu.Lock()
	w.result = res
	close(w.done)
	t.mu.Unlock()
	t.signal()
}

// workloadOf returns op's workload, or the refusal of a WAIT.
func (t *slotTable) workloadOf(op opKey) (*workload, *slotOutcome) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.byOp[op]
	if !ok {
		return nil, slotFail(pb.Status_NO_RESERVATION, role.ReasonReservation, errors.New("the operation holds no reservation"))
	}
	if r.child == nil {
		return nil, slotFail(pb.Status_NO_RESERVATION, role.ReasonNothingSpawned, nil)
	}
	return r.child, nil
}

// collect returns w's exit status and marks it collected. The status is
// kept: a later WAIT returns it again, until the reservation is released.
func (t *slotTable) collect(op opKey, w *workload) *pb.WaitResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	defer t.signal()
	w.collected = true
	res := w.result
	if guard.Off(guard.HelperWaitKeepsStatus) {
		if r, ok := t.byOp[op]; ok && r.child == w {
			r.child = nil
		}
	}
	return res
}

// release releases op's reservation once its workload was reaped (bounded
// by ctx; the caller killed the leaf first). A reservation whose SPAWN is
// still running, or whose workload did not exit in time, is kept: the next
// release takes it.
func (t *slotTable) release(ctx context.Context, op opKey) error {
	t.mu.Lock()
	r, ok := t.byOp[op]
	t.mu.Unlock()
	if !ok {
		return nil
	}
	return t.releaseOne(ctx, r)
}

// releaseAll releases every reservation (KILL_HELPERS of every operation).
func (t *slotTable) releaseAll(ctx context.Context) error {
	t.mu.Lock()
	rs := make([]*reservation, 0, len(t.byOp))
	for _, r := range t.byOp {
		rs = append(rs, r)
	}
	t.mu.Unlock()
	var errs []error
	for _, r := range rs {
		errs = append(errs, t.releaseOne(ctx, r))
	}
	return errors.Join(errs...)
}

// releaseOne releases r after its workload's exit.
func (t *slotTable) releaseOne(ctx context.Context, r *reservation) error {
	t.mu.Lock()
	spawning, w := r.spawning, r.child
	t.mu.Unlock()
	if spawning {
		return fmt.Errorf("slot %d: a SPAWN is running; released later", r.uid)
	}
	if w != nil {
		select {
		case <-w.done:
		case <-ctx.Done():
			return fmt.Errorf("slot %d: the workload was not reaped in time; released later", r.uid)
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur, ok := t.byOp[r.op]; ok && cur == r && !r.spawning {
		t.dropLocked(r.op, r)
	}
	return nil
}

// idle reports whether no workload runs and every exit status was
// collected: a draining helper can exit without losing one.
func (t *slotTable) idle() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.byOp {
		if r.spawning {
			return false
		}
		if w := r.child; w != nil && (!w.exited() || !w.collected) {
			return false
		}
	}
	return true
}

// isQuarantined reports whether uid awaits a successful sweep.
func (t *slotTable) isQuarantined(uid uint32) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.quarantined[uid]
}
