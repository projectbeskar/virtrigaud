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

package opstore

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The owner-filtered listing.
//
// Before a clustered VirtualMachine is scheduled for the first time, the
// manager asks every host of its Provider, through one owner-filtered
// ListVMs, whether a VM already exists for that VirtualMachine's namespace
// and name. A per-host agent names a VM by its owner's UID, not by its
// namespace and name, so its candidates are the VM placement records whose
// recorded owner is that namespace and name. The listing reads the VM
// records only; it never changes anything.
//
// A VM record names its owner from the accepted Create that made it
// (recordOwner): the Provider from the verified grant, the namespace and
// name from the verified request's owner. A record that names none — one
// written before owners were recorded — cannot be told apart from a
// candidate, so it is reported as unreadable: the manager holds the
// VirtualMachine rather than risk a second VM for it.

// MaxOwnerListVMs bounds the records one owner-filtered listing reports.
// One VirtualMachine normally has at most one record on a host. A listing
// with more candidates reports the first MaxOwnerListVMs and is marked
// Truncated: every reported record is a candidate (its owner is the one
// asked for, or cannot be read), and two of them already make the manager
// hold the VirtualMachine, so a truncated answer holds it exactly as the
// whole answer would.
const MaxOwnerListVMs = 16

// The owner-filtered listing relies on at least two records being reported:
// a negative constant does not convert to uint, so this does not compile
// below two.
const _ = uint(MaxOwnerListVMs - 2)

// Kubernetes object name shapes: a namespace is a DNS-1123 label, a
// VirtualMachine name a DNS-1123 subdomain.
const (
	maxNamespaceLen = 63
	maxObjectName   = 253
)

var (
	dnsLabelRE     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	dnsSubdomainRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

// ValidOwnerName reports whether namespace and name have the shape
// Kubernetes admits for a namespace and a VirtualMachine name.
func ValidOwnerName(namespace, name string) bool {
	return len(namespace) <= maxNamespaceLen && dnsLabelRE.MatchString(namespace) &&
		len(name) <= maxObjectName && dnsSubdomainRE.MatchString(name)
}

// recordOwner records, on vm, the owner of an accepted Create: r's Provider
// and owner namespace and name. Only a record that names no owner yet is
// changed (a record's owner never changes), and only with an owner of the
// shape Kubernetes admits; otherwise the record keeps naming none and the
// listing reports it unreadable.
func recordOwner(vm *pb.VMRecord, r Request) {
	if r.Kind != providerv1.OperationKind_OPERATION_KIND_CREATE || guard.Off(guard.OwnerRecordedOnCreate) {
		return
	}
	if vm.GetProviderUid() != "" || vm.GetOwnerNamespace() != "" || vm.GetOwnerName() != "" {
		return
	}
	if !ValidOwnerName(r.OwnerNamespace, r.OwnerName) {
		return
	}
	vm.ProviderUid, vm.OwnerNamespace, vm.OwnerName = r.ProviderUID, r.OwnerNamespace, r.OwnerName
}

// OwnerVM is one VM placement record an owner-filtered listing reports.
type OwnerVM struct {
	// VMUID is the VirtualMachine metadata.uid the record is kept under.
	VMUID string
	// Creating is set while the placement's Create has not completed.
	Creating bool
	// OwnerNamespace and OwnerName are the recorded owner; empty when
	// Unreadable.
	OwnerNamespace string
	OwnerName      string
	// Unreadable is set when the record names no owner, so whose VM it is
	// cannot be told.
	Unreadable bool
}

// OwnerListing is the answer of ListOwnerVMs, read in one read transaction.
type OwnerListing struct {
	// VMs are the candidates, in the store's key order.
	VMs []OwnerVM
	// Truncated is set when more than MaxOwnerListVMs records are
	// candidates; VMs holds the first MaxOwnerListVMs.
	Truncated bool
	// Enrolment is the active enrolment of the same read; nil when none is
	// active.
	Enrolment *ActiveEnrolment
}

// ListOwnerVMs lists the VM placement records of the VirtualMachine
// namespace/name for the Provider providerUID: every record whose recorded
// owner is that namespace and name under that Provider, and every record
// that names no owner (Unreadable). A record of another Provider is never
// reported. At most MaxOwnerListVMs records are reported. The active
// enrolment is read in the same transaction, so the caller can check that
// the store belongs to the Provider asking.
func (s *Store) ListOwnerVMs(ctx context.Context, providerUID, namespace, name string) (OwnerListing, error) {
	if providerUID == "" || !ValidOwnerName(namespace, name) {
		return OwnerListing{}, fmt.Errorf("%w: owner filter malformed", ErrInvalidRequest)
	}
	if err := s.ownerListState(); err != nil && !guard.Off(guard.OwnerListStateBeforeRead) {
		return OwnerListing{}, err
	}
	var out OwnerListing
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		out = OwnerListing{}
		e, err := activeEnrolment(tx)
		if err != nil {
			return err
		}
		if e != nil {
			out.Enrolment = &ActiveEnrolment{
				ID:          append([]byte(nil), e.GetEnrolmentId()...),
				ProviderUID: e.GetProviderUid(),
				HostID:      e.GetHostId(),
				InstallID:   append([]byte(nil), e.GetInstallId()...),
				StartEpoch:  e.GetStartEpoch(),
			}
		}
		return tx.ForEach(bucketVMs, nil, func(_, raw []byte) error {
			vm := &pb.VMRecord{}
			if err := unmarshalRecord(raw, vm); err != nil {
				return err
			}
			c, ok := ownerCandidate(vm, providerUID, namespace, name)
			if !ok {
				return nil
			}
			if len(out.VMs) >= MaxOwnerListVMs && !guard.Off(guard.OwnerListBounded) {
				out.Truncated = true
				return nil
			}
			out.VMs = append(out.VMs, c)
			return nil
		})
	})
	if err != nil {
		return OwnerListing{}, fmt.Errorf("list VMs of owner %s/%s: %w", namespace, name, err)
	}
	if ownerListAfterRead != nil {
		ownerListAfterRead()
	}
	// A quarantine or loss that landed while the records were read voids
	// the answer: the records may be what was lost.
	if err := s.ownerListState(); err != nil && !guard.Off(guard.OwnerListStateAfterRead) {
		return OwnerListing{}, err
	}
	return out, nil
}

// ErrStoreQuarantined is returned by ListOwnerVMs while the journal is lost
// (quarantined): what it records may not be what the host holds.
var ErrStoreQuarantined = errors.New("operation store quarantined")

// ownerListAfterRead, when set (tests only), runs after ListOwnerVMs read
// the records and before it checks the store's state again.
var ownerListAfterRead func()

// ownerListState applies the first rule of admission to a listing: a lost
// journal is ErrStoreQuarantined; a journal that is not ready, a store whose
// recovery has not run, or one whose re-enrolment freeze is incomplete is
// ErrNotReady. The listing answers only from a store that would admit
// operations.
func (s *Store) ownerListState() error {
	switch st, _ := s.j.State(); {
	case st == journal.StateLost:
		return ErrStoreQuarantined
	case st != journal.StateReady || !s.recovered.Load() || s.freezing.Load():
		return ErrNotReady
	}
	return nil
}

// ownerCandidate reports whether vm is a candidate of the VirtualMachine
// namespace/name of the Provider providerUID, and how it is reported.
func ownerCandidate(vm *pb.VMRecord, providerUID, namespace, name string) (OwnerVM, bool) {
	c := OwnerVM{VMUID: vm.GetVmUid(), Creating: vm.GetLifecycle() == pb.VMLifecycle_VM_LIFECYCLE_CREATING}
	recorded := vm.GetProviderUid() != "" && vm.GetOwnerNamespace() != "" && vm.GetOwnerName() != ""
	switch {
	case vm.GetProviderUid() != "" && vm.GetProviderUid() != providerUID && !guard.Off(guard.OwnerListProviderFilter):
		return OwnerVM{}, false
	case !recorded:
		if guard.Off(guard.OwnerListUnreadableReported) {
			return OwnerVM{}, false
		}
		c.Unreadable = true
		return c, true
	case (vm.GetOwnerNamespace() != namespace || vm.GetOwnerName() != name) && !guard.Off(guard.OwnerListNameFilter):
		return OwnerVM{}, false
	}
	c.OwnerNamespace, c.OwnerName = vm.GetOwnerNamespace(), vm.GetOwnerName()
	return c, true
}
