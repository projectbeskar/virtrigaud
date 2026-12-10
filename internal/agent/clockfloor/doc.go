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

// Package clockfloor keeps a per-host agent's own clock floor: a persisted
// lower bound on the time that never moves backwards. The agent verifies
// operation grants against the floor's reading (Floor.Now, a
// grantverify.Clock), so rolling the wall clock back past the expiry of a
// grant-signing key does not make the expired key valid again.
//
// # Rules
//
//   - The floor is raised only from the agent's own clocks: the wall clock
//     and CLOCK_BOOTTIME. It is never raised from a timestamp inside a grant
//     or any other message, so no peer can push it forward.
//   - Within one boot, the floor also advances with CLOCK_BOOTTIME, which a
//     wall-clock change cannot move and which keeps counting across suspend.
//     That credit is keyed on the kernel's boot_id: a persisted
//     (floor, boot time) pair is credited only when the current boot_id equals
//     the persisted one, so a boot-time reading from another boot is never
//     replayed as elapsed time.
//   - The floor is persisted, in the agent's operation store. After a restart or a reboot it holds even when
//     the wall clock is behind it. Within the new boot the floor keeps
//     advancing with CLOCK_BOOTTIME, so a wall clock that restarted behind
//     stays behind: the host refuses grants (floor ahead of the wall clock
//     beyond Config.MaxAhead, or issued_at beyond the verifier's skew from the
//     floor) until the wall clock is corrected past the floor.
//   - The floor is bounded: it is after the epoch and not after the start of
//     MaxFloorYear. A wall-clock or boot-credit reading beyond the bound is a
//     source failure (ErrClockOutOfRange): the floor is not raised to it, the
//     Floor fails closed (StateFailed, Now returns the zero time) and the
//     persisted floor is untouched, so no encoding can wrap and roll it back.
//     StateFailed is sticky for the life of the process: it ends when the
//     process restarts and Open succeeds (the wall clock back in range), and
//     needs no re-enrolment because the saved floor was never changed. The
//     agent wiring should report StateFailed with its error and rely on its
//     supervisor to restart the process.
//   - There is no reset path. If the floor is ahead of the wall clock by more
//     than Config.MaxAhead, the host refuses every grant and reports
//     StateClockFloorAhead until the wall clock catches up. A wall clock that
//     was rolled back heals as soon as it is corrected, with no restart. A
//     clock that jumped forward and was corrected leaves the floor at the
//     jump, within a boot and across restarts and reboots: recovery is
//     re-enrolment (which starts a new floor), or a power-off longer than the
//     lead. That is a documented residual, not something this package works
//     around. Status.Ahead should be exported as a metric with an alert, and
//     that alert is the primary control: it makes a forward jump visible
//     before the clock is corrected.
//   - It fails closed. A floor that cannot be read, that does not decode, that
//     is missing without Config.FirstUse, or whose clock sources fail makes
//     Open return an error, and a floor that fails to persist, whose boot
//     clock regresses or whose clock reading is out of range turns the Floor
//     to StateFailed. In a failed or ahead state Floor.Now returns the zero
//     time, which grantverify refuses.
//   - Open refuses a process in a time namespace with a non-zero clock offset
//     (ProcTimeNS reads /proc/self/timens_offsets, which needs no privilege,
//     and requires exactly one well-formed monotonic and boottime line; a
//     missing file is accepted only on a kernel without /proc/self/ns/time).
//     The agent must run in the host's own time and mount namespaces, so that
//     /proc is the host's:
//     the namespace's creator could otherwise inflate the CLOCK_BOOTTIME
//     credit, which is keyed on boot_id and boot_id is not namespaced.
//
// # Persistence
//
// The floor is stored through the Store interface. A Store must replace the
// floor atomically and durably (write a temporary file, fsync it, rename it,
// fsync the directory; or one committed transaction) before a Save returns,
// and must return an error rather than an older value when it cannot read
// what it stored. MemStore is an in-memory Store for tests. The agent's Store
// keeps the floor as one record in its chain-anchored operation store (one
// committed transaction per Save, which also refuses a value below the stored
// one), so the floor is covered by the store's record trailers and live-state
// digest, and rolling the floor back is rolling the store back, which the
// store's continuity checks detect.
//
// That store must not commit before its continuity is established, so a
// Floor has two phases. Open only reads: it starts from the stored floor,
// raises it in memory from the agent's own clocks, and writes nothing. The
// in-memory floor is never lower than the stored one, so grant verification
// is never given an older floor, whatever the store holds. StartPersisting,
// called as the first write after continuity is established, saves the raised
// floor; from then on Observe saves it when it advanced by
// Config.PersistInterval, and Flush saves it at shutdown. Every value saved is
// at least the one Open read, because the floor only moves up, so no Save
// lowers what was stored. A crash loses an unsaved raise, never a saved one:
// the floor after a restart is at least the last saved value, and in the same
// boot the boot-time credit restores the rest. StopPersisting returns a Floor
// to memory only when the store can no longer commit. Config.NewBootSlack
// covers the unsaved advance across a reboot after an unclean end: Drain, the
// clean-shutdown save, marks the record so that a clean end adds nothing, and
// the raise stops at the wall clock plus MaxAhead (repeated unclean fast
// reboots that each commit can climb to that bound, no further).
//
// A Floor that is ahead leaves the ahead state only when the lead is
// AheadHysteresis below MaxAhead.
//
// The record carries a CRC-32 that detects accidental corruption only. The
// floor's resistance to rollback of the whole store (an older, consistent
// copy restored) is that of the Store: the agent's store detects an older
// store against its anchor log, and the manager-side check that a host's
// reported position does not go backwards covers a restore of both.
//
// # Calling pattern
//
// The agent calls Observe at a period no longer than Config.PersistInterval,
// StartPersisting once after its store's continuity is established, and
// Flush on graceful shutdown. A restart in another boot loses the boot-time
// credit accumulated since the last successful save: up to PersistInterval
// plus the Observe period, or all of the time since the last save when the
// process is killed without Flush or the host loses power. The floor itself
// is never lost below what was saved. Floor.Now does no I/O and never blocks
// on a Save.
//
// # Corroborated rules
//
// A host enrolled in host-scoped fencing (development builds) opens its
// Floor with Config.Corroborated, which replaces the rules above:
//
//   - The floor advances only from the agent's own raw clock: one
//     CLOCK_MONOTONIC_RAW anchor per boot, kept in milliseconds, and
//     F_eff = anchor + raw time since it, derated by 500 ppm (rounded to
//     less credit). The wall clock never raises it, and no timestamp of a
//     grant does by itself. Suspend earns nothing.
//   - Every grant is verified at max(wall clock, F_eff), computed at
//     verification time (Now). A floor ahead of the wall clock beyond
//     MaxAhead still refuses every grant.
//   - Only a corroboration moves the anchor: an accepted attestation or a
//     time synchronisation, each bound to a fresh challenge of the agent's
//     (BeginCatchUp with the challenge's Stamp). A challenge older than
//     CorroborationEpsilon of raw time, or an issued_at outside the
//     challenge's window or more than CorroborationEpsilon from the wall
//     clock, moves nothing and raises an alarm. Otherwise the floor rises
//     towards min(wall clock, issued_at + ε): the first catch-up sets it,
//     unbounded; later ones spend a budget that refills one for one with
//     credited uptime while the floor is set, capped at MaxCatchUpBudget,
//     and never with downtime. The catch-up is committed in the same
//     transaction as the grant it belongs to (Merge, then Commit); a
//     refused or uncommitted grant changes nothing.
//   - The floor is unset until the first catch-up: grants are verified at
//     the wall clock, and the agent refuses an attestation that would leave
//     it unset.
//   - The periodic tick (Observe) refills the budget, keeps F_eff as the
//     next boot's starting floor and saves it every PersistInterval of raw
//     time; it never moves the anchor. A new boot anchors at the saved floor
//     with no credit for the downtime; a restart in the same boot keeps the
//     anchor.
//   - Alarms are a set (Alarms): a stale or disagreeing corroboration, a
//     floor still lagging the wall clock after a catch-up, a wall clock
//     drifting from the raw clock by more than 1000 ppm plus two seconds,
//     an unreadable raw clock, and no fresh, agreeing corroboration for
//     CorroborationOverdueAfter of raw time in this boot (raised by the
//     tick). A fresh, agreeing catch-up clears every alarm but the
//     unreadable raw clock. Alarms are informational.
//
// The record of the corroborated rules is record version 3. A floor kept
// under the own-clock rules opens as a set floor under the corroborated
// ones, and the reverse keeps the saved floor; neither carries credit across
// the switch.
//
// This package must not import controller-runtime, the API types or
// Kubernetes client packages (importboundary_test.go).
package clockfloor
