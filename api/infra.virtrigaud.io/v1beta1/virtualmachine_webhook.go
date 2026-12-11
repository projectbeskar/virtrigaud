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

package v1beta1

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The VirtualMachine validating webhook (vvirtualmachine.kb.io) holds every
// VirtualMachine admission check that cannot be a CRD validation rule
// (x-kubernetes-validations); each needs something CEL in a CRD cannot read:
//
//   - spec.rebootRequestedAt future skew (ValidateRebootRequest), always
//     applied: a value set, or changed, to more than
//     RebootRequestMaxFutureSkew in the future is refused. It needs the
//     current time.
//   - The disk-size limit (diskSizeErrors), applied only when the
//     administrator set one (--max-disk-size, Helm manager.maxDiskSize): a
//     spec.disks entry created above it, or grown beyond it, is refused. It
//     needs the manager's configuration.
//   - The unattached-disks warning (unattachedDisksWarnings), never a
//     refusal: it needs the VM's Provider.
//
// The chart renders the webhook's configuration whenever webhooks are on,
// whether or not a disk-size limit is set. Every check in it is also applied
// by the operator (it does not act on a reboot request too far in the future,
// and checks the disk-size limit before the provider call that would create
// or grow a disk), so the webhook gives early, explicit feedback and is not
// the only enforcement. That is why the marker below (the chart's default)
// has failurePolicy Ignore and a 5s timeout: VirtualMachine writes, including
// the finalizer removal that completes a deletion, do not depend on the
// manager being reachable. With a disk-size limit set, the chart uses
// webhooks.validating.failurePolicy instead, as before.
//
// Upgrade safety: an update is checked only on what it changes. A stored
// value a check would now refuse (a reboot request stored while no webhook
// was installed, a disk above a limit set later) is kept through any update
// that keeps it, and an update of a VirtualMachine that is being deleted is
// always admitted. Deletion is never intercepted (the webhook is registered
// for create and update only), and status writes go to the status
// subresource, which the webhook's rules do not match.

// +kubebuilder:webhook:path=/validate-infra-virtrigaud-io-v1beta1-virtualmachine,mutating=false,failurePolicy=ignore,timeoutSeconds=5,sideEffects=None,groups=infra.virtrigaud.io,resources=virtualmachines,verbs=create;update,versions=v1beta1,name=vvirtualmachine.kb.io,admissionReviewVersions=v1

// VirtualMachineValidator is the VirtualMachine validating webhook. It refuses
// a VirtualMachine whose spec.rebootRequestedAt is set, or changed, to a time
// more than RebootRequestMaxFutureSkew in the future (ValidateRebootRequest)
// and, when MaxDiskSize is set, one whose spec.disks asks for a disk above it
// or grows one beyond it. It returns an admission warning (never a refusal)
// when spec.disks is set and the VM's Provider is of a type that does not
// attach additional disks (unattachedDisksWarnings). It never mutates.
// +kubebuilder:object:generate=false
type VirtualMachineValidator struct {
	// MaxDiskSize is the manager-wide disk-size ceiling (--max-disk-size);
	// nil applies no disk-size limit.
	MaxDiskSize *resource.Quantity
	// Reader reads the VM's Provider for the spec.disks warning; nil gives no
	// warning.
	Reader client.Reader
	// Now is the clock spec.rebootRequestedAt is checked against; nil is
	// time.Now.
	Now func() time.Time
}

// VirtualMachineDiskSizeValidator is the former name of
// VirtualMachineValidator.
//
// Deprecated: use VirtualMachineValidator; the webhook checks more than the
// disk size.
type VirtualMachineDiskSizeValidator = VirtualMachineValidator

var _ webhook.CustomValidator = &VirtualMachineValidator{}

// SetupVirtualMachineWebhooksWithManager registers the VirtualMachine
// validating webhook and the VMClass disk-size webhook with the disk-size
// ceiling maxDiskSize (nil: no disk-size limit; the VirtualMachine webhook
// still applies its other checks and the VMClass one admits everything).
// Callers register them whenever webhook serving is configured (see
// cmd/manager/main.go). The chart renders the VirtualMachine webhook's
// configuration whenever webhooks are on, and the VMClass one only when a
// ceiling is set.
func SetupVirtualMachineWebhooksWithManager(mgr ctrl.Manager, maxDiskSize *resource.Quantity) error {
	if err := setupVirtualMachineWebhook(mgr, &VirtualMachineValidator{MaxDiskSize: maxDiskSize, Reader: mgr.GetClient()}); err != nil {
		return err
	}
	return setupVMClassWebhook(mgr, &VMClassDiskSizeValidator{MaxDiskSize: maxDiskSize})
}

// SetupDiskSizeWebhooksWithManager is the former name of
// SetupVirtualMachineWebhooksWithManager.
//
// Deprecated: use SetupVirtualMachineWebhooksWithManager.
func SetupDiskSizeWebhooksWithManager(mgr ctrl.Manager, maxDiskSize *resource.Quantity) error {
	return SetupVirtualMachineWebhooksWithManager(mgr, maxDiskSize)
}

// setupVirtualMachineWebhook registers v as the VirtualMachine validating
// webhook.
func setupVirtualMachineWebhook(mgr ctrl.Manager, v *VirtualMachineValidator) error {
	if err := ctrl.NewWebhookManagedBy(mgr).
		For(&VirtualMachine{}).
		WithValidator(v).
		Complete(); err != nil {
		return fmt.Errorf("register the VirtualMachine validating webhook: %w", err)
	}
	return nil
}

// ValidateCreate refuses a VirtualMachine with a reboot request too far in
// the future or (with a ceiling) a spec.disks entry above the ceiling, and
// warns when its Provider does not attach spec.disks.
func (v *VirtualMachineValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	vm, ok := obj.(*VirtualMachine)
	if !ok {
		return nil, fmt.Errorf("expected a VirtualMachine object but got %T", obj)
	}
	return v.unattachedDisksWarnings(ctx, vm), v.validate(nil, vm)
}

// ValidateUpdate refuses a VirtualMachine update that sets or changes
// spec.rebootRequestedAt to a time too far in the future or (with a ceiling)
// adds a spec.disks entry above the ceiling or grows one to a size above it.
// Values it keeps are admitted whatever they are, and an update of a
// VirtualMachine that is being deleted is always admitted. It warns when the
// VM's Provider does not attach spec.disks.
func (v *VirtualMachineValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	vm, ok := newObj.(*VirtualMachine)
	if !ok {
		return nil, fmt.Errorf("expected a VirtualMachine object but got %T", newObj)
	}
	old, ok := oldObj.(*VirtualMachine)
	if !ok {
		return nil, fmt.Errorf("expected a VirtualMachine object but got %T", oldObj)
	}
	// Nothing an update of a VM being deleted sets is acted on (the operator
	// neither reboots it nor grows its disks), and refusing one could hold
	// up the finalizer removal that completes the deletion.
	if !old.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return v.unattachedDisksWarnings(ctx, vm), v.validate(old, vm)
}

// ValidateDelete always admits.
func (v *VirtualMachineValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// validate checks vm's spec.rebootRequestedAt against the clock and its
// spec.disks against the ceiling (if any); old (nil on create) supplies the
// reboot request and the disk sizes it already had.
func (v *VirtualMachineValidator) validate(old, vm *VirtualMachine) error {
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	errs := v.diskSizeErrors(old, vm)
	if ferr := ValidateRebootRequest(old, vm, now()); ferr != nil {
		errs = append(errs, ferr)
	}
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(GroupVersion.WithKind("VirtualMachine").GroupKind(), vm.Name, errs)
}

// diskOccurrence identifies a spec.disks entry by its name and the
// occurrence of that name (0 for the first).
// +kubebuilder:object:generate=false
type diskOccurrence struct {
	name string
	n    int
}

// diskSizeErrors checks vm's spec.disks against the ceiling (nothing without
// one); old (nil on create) supplies the sizes a disk of the same name
// already had.
func (v *VirtualMachineValidator) diskSizeErrors(old, vm *VirtualMachine) field.ErrorList {
	if v.MaxDiskSize == nil {
		return nil
	}
	// A disk is matched with the old one of the same name and the same
	// occurrence of that name (the schema does not make names unique), so a
	// repeated name can neither borrow another entry's larger size nor be
	// refused for keeping its own.
	previous := map[diskOccurrence]int32{}
	if old != nil {
		seen := map[string]int{}
		for _, d := range old.Spec.Disks {
			previous[diskOccurrence{d.Name, seen[d.Name]}] = d.SizeGiB
			seen[d.Name]++
		}
	}
	seen := map[string]int{}
	var errs field.ErrorList
	for i, d := range vm.Spec.Disks {
		key := diskOccurrence{d.Name, seen[d.Name]}
		seen[d.Name]++
		size := DiskSizeGiBQuantity(d.SizeGiB)
		if size.Cmp(*v.MaxDiskSize) <= 0 {
			continue
		}
		if had, ok := previous[key]; ok && had >= d.SizeGiB {
			continue
		}
		errs = append(errs, field.Invalid(
			field.NewPath("spec", "disks").Index(i).Child("sizeGiB"), d.SizeGiB, diskSizeLimitDetail(*v.MaxDiskSize)))
	}
	return errs
}
