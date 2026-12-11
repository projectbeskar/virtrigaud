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

package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

func TestRebootWarning(t *testing.T) {
	base := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)
	at := func(d time.Duration) metav1.Time { return metav1.NewTime(base.Add(d)) }
	vm := func(created time.Duration, last *time.Duration) *infrav1beta1.VirtualMachine {
		v := &infrav1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: at(created)}}
		if last != nil {
			l := at(*last)
			v.Status.LastRebootRequestedAt = &l
		}
		return v
	}
	zero, later := time.Duration(0), time.Minute

	assert.Empty(t, rebootWarning(vm(-time.Hour, nil), at(0)), "a fresh request")
	assert.Empty(t, rebootWarning(vm(-time.Hour, &later), at(2*time.Minute)), "later than the last one")
	assert.Contains(t, rebootWarning(vm(-time.Hour, &zero), at(0)), "status.lastRebootRequestedAt", "the same second as the last one")
	assert.Contains(t, rebootWarning(vm(-time.Hour, &later), at(0)), "not later than status.lastRebootRequestedAt")
	assert.Contains(t, rebootWarning(vm(0, nil), at(0)), "not later than the VM's creation", "the second the VM was created")
}
