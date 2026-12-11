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
	"encoding/json"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/cmd/internal/cliout"
)

// rebootPatch is the merge patch that sets spec.rebootRequestedAt to at.
func rebootPatch(at metav1.Time) ([]byte, error) {
	patch, err := json.Marshal(map[string]any{
		"spec": map[string]any{"rebootRequestedAt": at},
	})
	if err != nil {
		return nil, fmt.Errorf("encode the reboot request: %w", err)
	}
	return patch, nil
}

// rebootWarning is the warning rebootVM prints when the request at will not
// reboot vm: at is not later than the request the operator last acted on, or
// not later than the VM's creation (both compared at whole seconds, as the
// operator does). "" when neither holds.
func rebootWarning(vm *infrav1beta1.VirtualMachine, at metav1.Time) string {
	if last := vm.Status.LastRebootRequestedAt; last != nil && !at.After(last.Time) {
		return fmt.Sprintf("Warning: %s is not later than status.lastRebootRequestedAt (%s), so the operator will not "+
			"act on it; try again in a second", at.Format(time.RFC3339), last.UTC().Format(time.RFC3339))
	}
	if !at.After(vm.CreationTimestamp.Time) {
		return fmt.Sprintf("Warning: %s is not later than the VM's creation (%s), so the operator records it as not "+
			"applied; try again in a second", at.Format(time.RFC3339), vm.CreationTimestamp.UTC().Format(time.RFC3339))
	}
	return ""
}

// rebootVM requests a reboot of a virtual machine: it sets its
// spec.rebootRequestedAt to the current time with a merge patch. The operator
// reboots the VM once for that value (or records why it did not); the result
// is shown by `vrtg vm describe` and `vrtg vm events`. It reads the VM first
// and warns when the value will not reboot it (rebootWarning).
func (o *options) rebootVM(cmd *cobra.Command, args []string) error {
	c, err := o.getClient()
	if err != nil {
		return err
	}

	ctx, cancel := o.newContext(cmd)
	defer cancel()

	at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	patch, err := rebootPatch(at)
	if err != nil {
		return err
	}
	vm := &infrav1beta1.VirtualMachine{}
	key := types.NamespacedName{Namespace: o.namespace, Name: args[0]}
	if err := c.Get(ctx, key, vm); err != nil {
		return fmt.Errorf("get VM %s: %w", key, err)
	}
	if msg := rebootWarning(vm, at); msg != "" {
		cliout.Printf(cmd.ErrOrStderr(), "%s\n", msg)
	}
	if err := c.Patch(ctx, vm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("request a reboot of VM %s: %w", key, err)
	}

	cliout.Printf(cmd.OutOrStdout(), "Reboot requested for VM %s at %s\n", key, at.Format(time.RFC3339))
	return nil
}
