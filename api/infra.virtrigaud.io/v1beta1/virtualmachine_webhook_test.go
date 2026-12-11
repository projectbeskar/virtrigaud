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
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// webhookTestValidators returns the VirtualMachine validator without a
// disk-size limit (the default configuration) and with a 100Gi one, both on
// the reboot tests' clock.
func webhookTestValidators() map[string]*VirtualMachineValidator {
	limit := resource.MustParse("100Gi")
	now := func() time.Time { return rebootTestNow }
	return map[string]*VirtualMachineValidator{
		"no maxDiskSize":    {Now: now},
		"maxDiskSize 100Gi": {MaxDiskSize: &limit, Now: now},
	}
}

// vmWith returns a VM with one disk of sizeGiB (none when 0) and a reboot
// request at (none when nil).
func vmWith(sizeGiB int32, at *time.Time) *VirtualMachine {
	vm := vmRebootAt(at)
	if sizeGiB > 0 {
		vm.Spec.Disks = []DiskSpec{{Name: "data", SizeGiB: sizeGiB}}
	}
	return vm
}

// TestVirtualMachineValidator_ChecksByConfiguration checks each check of the
// VirtualMachine webhook with and without a disk-size limit: the reboot
// request skew always applies, the disk-size limit only when it is set.
func TestVirtualMachineValidator_ChecksByConfiguration(t *testing.T) {
	ctx := context.Background()
	future := ptrTime(rebootTestNow.AddDate(1, 0, 0))
	for name, v := range webhookTestValidators() {
		limited := v.MaxDiskSize != nil
		for _, tc := range []struct {
			name    string
			old     *VirtualMachine // nil = create
			new     *VirtualMachine
			refused bool
			field   string
		}{
			{name: "create, plain", new: vmWith(10, nil)},
			{name: "create, reboot request a year ahead", new: vmWith(0, future), refused: true, field: "spec.rebootRequestedAt"},
			{name: "create, disk above 100Gi", new: vmWith(500, nil), refused: limited, field: "spec.disks[0].sizeGiB"},
			{name: "update, reboot request set a year ahead", old: vmWith(0, nil), new: vmWith(0, future),
				refused: true, field: "spec.rebootRequestedAt"},
			{name: "update, disk grown above 100Gi", old: vmWith(50, nil), new: vmWith(500, nil),
				refused: limited, field: "spec.disks[0].sizeGiB"},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				var err error
				if tc.old == nil {
					_, err = v.ValidateCreate(ctx, tc.new)
				} else {
					_, err = v.ValidateUpdate(ctx, tc.old, tc.new)
				}
				if !tc.refused {
					if err != nil {
						t.Fatalf("want admitted, got %v", err)
					}
					return
				}
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.field) {
					t.Fatalf("want an Invalid error on %s, got %v", tc.field, err)
				}
			})
		}
	}
}

// TestVirtualMachineValidator_UpgradeSafety: an object stored with values a
// check would now refuse (a far-future reboot request stored while no webhook
// was installed, a disk above a limit set later) keeps admitting updates that
// do not change those values: finalizer and label edits, other spec edits, and
// every update once the VM is being deleted. Deletion is always admitted.
func TestVirtualMachineValidator_UpgradeSafety(t *testing.T) {
	ctx := context.Background()
	future := ptrTime(rebootTestNow.AddDate(1, 0, 0))
	stored := func() *VirtualMachine {
		vm := vmWith(500, future)
		vm.Finalizers = []string{"virtualmachine.infra.virtrigaud.io/finalizer"}
		return vm
	}
	for name, v := range webhookTestValidators() {
		t.Run(name, func(t *testing.T) {
			// Finalizer removal.
			next := stored()
			next.Finalizers = nil
			if _, err := v.ValidateUpdate(ctx, stored(), next); err != nil {
				t.Fatalf("finalizer removal refused: %v", err)
			}
			// Label change.
			next = stored()
			next.Labels = map[string]string{"team": "a"}
			if _, err := v.ValidateUpdate(ctx, stored(), next); err != nil {
				t.Fatalf("label change refused: %v", err)
			}
			// An unrelated spec change.
			next = stored()
			next.Spec.Tags = []string{"updated"}
			if _, err := v.ValidateUpdate(ctx, stored(), next); err != nil {
				t.Fatalf("unrelated spec change refused: %v", err)
			}
			// Clearing the reboot request and shrinking nothing.
			next = stored()
			next.Spec.RebootRequestedAt = nil
			if _, err := v.ValidateUpdate(ctx, stored(), next); err != nil {
				t.Fatalf("clearing the reboot request refused: %v", err)
			}
			// Once the VM is being deleted, every update is admitted, even
			// one that would otherwise be refused.
			deleting := stored()
			deleting.DeletionTimestamp = &metav1.Time{Time: rebootTestNow}
			next = deleting.DeepCopy()
			next.Finalizers = nil
			next.Spec.Disks[0].SizeGiB = 1000
			later := metav1.NewTime(rebootTestNow.AddDate(2, 0, 0))
			next.Spec.RebootRequestedAt = &later
			if _, err := v.ValidateUpdate(ctx, deleting, next); err != nil {
				t.Fatalf("update of a VM being deleted refused: %v", err)
			}
			if _, err := v.ValidateDelete(ctx, stored()); err != nil {
				t.Fatalf("delete refused: %v", err)
			}
		})
	}
}

// TestVirtualMachineValidator_PowerStateOnlyUpdate: an update that changes
// only spec.powerState on a VM whose stored spec.rebootRequestedAt is in the
// future (beyond the skew) is admitted, with and without a disk-size limit.
func TestVirtualMachineValidator_PowerStateOnlyUpdate(t *testing.T) {
	ctx := context.Background()
	future := ptrTime(rebootTestNow.Add(24 * time.Hour))
	for name, v := range webhookTestValidators() {
		t.Run(name, func(t *testing.T) {
			old := vmWith(10, future)
			old.Spec.PowerState = PowerStateOn
			next := old.DeepCopy()
			next.Spec.PowerState = PowerStateOff
			if _, err := v.ValidateUpdate(ctx, old, next); err != nil {
				t.Fatalf("powerState-only update refused: %v", err)
			}
		})
	}
}

// TestVirtualMachineValidator_WrongType: a non-VirtualMachine object is an
// error, not a panic.
func TestVirtualMachineValidator_WrongType(t *testing.T) {
	v := &VirtualMachineValidator{}
	ctx := context.Background()
	if _, err := v.ValidateCreate(ctx, &VMClass{}); err == nil {
		t.Fatal("want an error for a VMClass on create")
	}
	if _, err := v.ValidateUpdate(ctx, &VMClass{}, &VirtualMachine{}); err == nil {
		t.Fatal("want an error for a VMClass old object")
	}
	if _, err := v.ValidateUpdate(ctx, &VirtualMachine{}, &VMClass{}); err == nil {
		t.Fatal("want an error for a VMClass new object")
	}
}
