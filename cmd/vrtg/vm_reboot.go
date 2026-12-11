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

// rebootVM requests a reboot of a virtual machine: it sets its
// spec.rebootRequestedAt to the current time with a merge patch. The operator
// reboots the VM once for that value (or records why it did not); the result
// is shown by `vrtg vm describe` and `vrtg vm events`.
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
	vm.Namespace, vm.Name = o.namespace, args[0]
	key := types.NamespacedName{Namespace: o.namespace, Name: args[0]}
	if err := c.Patch(ctx, vm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("request a reboot of VM %s: %w", key, err)
	}

	cliout.Printf(cmd.OutOrStdout(), "Reboot requested for VM %s at %s\n", key, at.Format(time.RFC3339))
	return nil
}
