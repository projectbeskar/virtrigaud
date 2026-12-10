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

package fencing

import "github.com/projectbeskar/virtrigaud/internal/operation"

// HeldReason says why a fencing Provider is held. Held is computed on every
// evaluation, never stored.
type HeldReason string

// Held reasons.
const (
	// HeldNotLeader: this manager does not hold a current term.
	HeldNotLeader HeldReason = "not_leader"
	// HeldOperator: the operator asked the manager to hold every fencing
	// Provider.
	HeldOperator HeldReason = "operator_hold"
	// HeldPolicyMissing: the admission policy protecting the authority
	// objects, or its binding, is missing or not as expected.
	HeldPolicyMissing HeldReason = "authority_policy_missing"
	// HeldAuthorityUnreadable: an authority object could not be read.
	HeldAuthorityUnreadable HeldReason = "authority_unreadable"
	// HeldStateMissing: the initialised marker exists but the floor
	// record, or a committed epoch on the Lease, is gone.
	HeldStateMissing HeldReason = "authority_state_missing"
	// HeldStateMismatch: the authority objects disagree with each other or
	// with this install (another install's marker, a floor record without
	// a marker, a generation that does not match).
	HeldStateMismatch HeldReason = "authority_state_mismatch"
	// HeldRetired: the Provider has a retirement tombstone.
	HeldRetired HeldReason = "retired"
	// HeldLogUnconfigured: no authority log is configured, or its backend
	// lacks a property it needs.
	HeldLogUnconfigured HeldReason = "eal_unconfigured"
	// HeldLogUnreadable: the authority log cannot be read or written.
	HeldLogUnreadable HeldReason = "eal_unreadable"
	// HeldLogJammed: the authority log holds something no legitimate
	// writer leaves.
	HeldLogJammed HeldReason = "eal_jammed"
	// HeldLogAhead: the authority log is ahead of the floor record by more
	// than one absorbable record (for example after an etcd restore).
	HeldLogAhead HeldReason = "eal_ahead"
	// HeldLogBehind: the authority log is behind the floor record.
	HeldLogBehind HeldReason = "eal_behind"
	// HeldLogAheadUninitialised: there is no initialised marker but the
	// authority log holds history other than this install's genesis (an
	// etcd restore to before genesis, or a reinstall); only a restore
	// ceremony brings the Provider back.
	HeldLogAheadUninitialised HeldReason = "eal_ahead_uninitialised"
	// HeldRegionExhausted: the next counter would reach the next
	// generation's region.
	HeldRegionExhausted HeldReason = "region_exhausted"
	// HeldLogBehindHostPosition: a host reported, with a grant this
	// manager's authority signed, an authority log position beyond the
	// log's head: the log (with etcd) was taken back.
	HeldLogBehindHostPosition HeldReason = "eal_behind_host_position"
)

// State is the outcome of evaluating a fencing Provider.
type State struct {
	// Held reports whether the Provider is held; Reason says why.
	Held   bool
	Reason HeldReason
	// Message is a human-readable detail (no secret).
	Message string
	// Epoch is the term's epoch for the Provider, set when not held.
	Epoch operation.Epoch
	// TermNonce is the nonce of the term the epoch belongs to, set when
	// not held.
	TermNonce string
	// Generation is the install's authority generation.
	Generation uint64
	// LogConfigured reports whether an authority log is configured.
	LogConfigured bool
	// LogHead is the position of the external authority log head the
	// evaluation verified (its Seq is what a grant's eal_seq names), set
	// when not held.
	LogHead LogPosition
	// IssuedFloor is the floor record's issued counter as the evaluation
	// read it (what an attestation's issued_floor names), set when not
	// held.
	IssuedFloor uint64
	// LogGrace reports that the authority log could not be read and the
	// evaluation used the head this term last verified, within the
	// configured outage grace.
	LogGrace bool
	// LogObjectLock is the retention mode the authority log's store
	// applied when it last qualified ("" when not qualified, or when the
	// log does not report one).
	LogObjectLock string
	// LogStaticCredentials reports that the authority log's store is
	// reached with static credentials (a development convenience).
	LogStaticCredentials bool
	// RevocationsUnlogged counts the host revocations whose effect was
	// applied during an authority log outage and whose record is still
	// queued in the floor record (as the evaluation read it).
	RevocationsUnlogged int
}

// held returns a held State.
func held(reason HeldReason, msg string) State {
	return State{Held: true, Reason: reason, Message: msg}
}

// HeldAwaitingIssuer is the hold of a restore ceremony on a Provider, from the
// consumption of its request until the grant key moves to the new
// generation (the ceremony principal certifies the new generation's issuer
// in between).
const HeldAwaitingIssuer HeldReason = "awaiting_issuer_certification"
