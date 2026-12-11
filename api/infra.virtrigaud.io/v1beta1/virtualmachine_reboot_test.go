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

// rebootTestNow is the webhook clock of these tests.
var rebootTestNow = time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)

func vmRebootAt(at *time.Time) *VirtualMachine {
	vm := &VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"}}
	if at != nil {
		t := metav1.NewTime(*at)
		vm.Spec.RebootRequestedAt = &t
	}
	return vm
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestValidateRebootRequest_Webhook(t *testing.T) {
	ctx := context.Background()
	limit := resource.MustParse("100Gi")
	for _, v := range []*VirtualMachineDiskSizeValidator{
		{Now: func() time.Time { return rebootTestNow }},
		{MaxDiskSize: &limit, Now: func() time.Time { return rebootTestNow }},
	} {
		for _, tc := range []struct {
			name    string
			old     *VirtualMachine // nil = create
			new     *VirtualMachine
			refused bool
		}{
			{name: "create without a request", new: vmRebootAt(nil)},
			{name: "create with now", new: vmRebootAt(ptrTime(rebootTestNow))},
			{name: "create within the skew", new: vmRebootAt(ptrTime(rebootTestNow.Add(RebootRequestMaxFutureSkew)))},
			{name: "create beyond the skew", new: vmRebootAt(ptrTime(rebootTestNow.Add(RebootRequestMaxFutureSkew + time.Second))),
				refused: true},
			{name: "set to now", old: vmRebootAt(nil), new: vmRebootAt(ptrTime(rebootTestNow))},
			{name: "set to a year ahead", old: vmRebootAt(nil), new: vmRebootAt(ptrTime(rebootTestNow.AddDate(1, 0, 0))), refused: true},
			{name: "move forward to now", old: vmRebootAt(ptrTime(rebootTestNow.Add(-time.Hour))), new: vmRebootAt(ptrTime(rebootTestNow))},
			{name: "move backwards (accepted, ignored by the operator)", old: vmRebootAt(ptrTime(rebootTestNow)),
				new: vmRebootAt(ptrTime(rebootTestNow.Add(-24 * time.Hour)))},
			{name: "clear", old: vmRebootAt(ptrTime(rebootTestNow)), new: vmRebootAt(nil)},
			// A value stored before the webhook (or with a clock that moved)
			// stays editable: only a set or changed value is checked.
			{name: "unchanged future value", old: vmRebootAt(ptrTime(rebootTestNow.Add(time.Hour))),
				new: vmRebootAt(ptrTime(rebootTestNow.Add(time.Hour)))},
			{name: "change to another future value", old: vmRebootAt(ptrTime(rebootTestNow.Add(time.Hour))),
				new: vmRebootAt(ptrTime(rebootTestNow.Add(2 * time.Hour))), refused: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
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
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.rebootRequestedAt") ||
					!strings.Contains(err.Error(), "in the future") {
					t.Fatalf("want an Invalid error naming spec.rebootRequestedAt, got %v", err)
				}
			})
		}
	}
}

// TestValidateRebootRequest_WithDiskErrors: a refused reboot request and a
// refused disk size are reported together.
func TestValidateRebootRequest_WithDiskErrors(t *testing.T) {
	limit := resource.MustParse("100Gi")
	v := &VirtualMachineDiskSizeValidator{MaxDiskSize: &limit, Now: func() time.Time { return rebootTestNow }}
	vm := vmWithDisks(map[string]int32{"a": 200}, "a")
	at := metav1.NewTime(rebootTestNow.Add(time.Hour))
	vm.Spec.RebootRequestedAt = &at
	_, err := v.ValidateCreate(context.Background(), vm)
	if err == nil || !strings.Contains(err.Error(), "spec.rebootRequestedAt") || !strings.Contains(err.Error(), "spec.disks[0].sizeGiB") {
		t.Fatalf("want both field errors, got %v", err)
	}
}

func TestRebootRequestPending(t *testing.T) {
	at := func(d time.Duration) *metav1.Time { v := metav1.NewTime(rebootTestNow.Add(d)); return &v }
	for _, tc := range []struct {
		name      string
		want      *metav1.Time
		done      *metav1.Time
		isPending bool
	}{
		{name: "no request"},
		{name: "no request, one acted on", done: at(0)},
		{name: "first request", want: at(0), isPending: true},
		{name: "same value", want: at(0), done: at(0)},
		{name: "a later value", want: at(time.Minute), done: at(0), isPending: true},
		{name: "an earlier value (time moved backwards)", want: at(-time.Minute), done: at(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := &VirtualMachine{}
			vm.Spec.RebootRequestedAt, vm.Status.LastRebootRequestedAt = tc.want, tc.done
			if got := RebootRequestPending(vm); got != tc.isPending {
				t.Fatalf("RebootRequestPending = %t, want %t", got, tc.isPending)
			}
		})
	}
	if RebootRequestInFuture(nil, rebootTestNow) {
		t.Fatal("a nil request is not in the future")
	}
	if !RebootRequestInFuture(at(RebootRequestMaxFutureSkew+time.Second), rebootTestNow) {
		t.Fatal("beyond the skew is in the future")
	}
}
